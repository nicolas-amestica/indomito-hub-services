package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"time"

	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/persistence"
)

const (
	runtimePath     = "/2018-06-01/runtime"
	requestIDHeader = "Lambda-Runtime-Aws-Request-Id"
	deadlineHeader  = "Lambda-Runtime-Deadline-Ms"
	traceHeader     = "Lambda-Runtime-Trace-Id"
	traceEnv        = "_X_AMZN_TRACE_ID"
	maxPayload      = 6 << 20

	errorTimeout    = 2 * time.Second
	initError       = `{"errorType":"BootstrapInitializationError","errorMessage":"Initialization failed"}`
	invocationError = `{"errorType":"BootstrapInvocationError","errorMessage":"Invocation failed"}`
)

var (
	errRuntime           = errors.New("runtime exchange failed")
	errAckOutputOccupied = errors.New("acknowledgement output remains occupied")
)

type invocation struct {
	id, trace string
	event     []byte
	runtime   ackruntime.Invocation
}

type preparedResponse struct {
	envelope  []byte
	authorize func(context.Context, ackruntime.Invocation, [sha256.Size]byte) (authorizedResponse, error)
}

// authorizedResponse contiene el sobre exacto autorizado, incluida una posible
// sustitución cercada. El finalizador debe demostrar su commit durable.
type authorizedResponse = persistence.AckAuthorizedOutput

type acceptance = ackruntime.Acceptance

type prepareResponse func(context.Context, invocation) (preparedResponse, error)

type runtimeAPI struct{ *ackruntime.Runtime }

func main() {
	// El ingreso requiere un proveedor de identidad y límites acreditados antes de habilitarse.
	os.Exit(run(os.Getenv("AWS_LAMBDA_RUNTIME_API"), nil))
}

func newRuntimeAPI(authority string) (*runtimeAPI, error) {
	api, err := ackruntime.New(authority)
	if err != nil {
		return nil, err
	}
	return &runtimeAPI{api}, nil
}

func run(authority string, prepare prepareResponse) (status int) {
	// Una caída de una dependencia privada también termina el proceso sin exponer sus datos.
	defer func() {
		if recover() != nil {
			status = 1
		}
	}()
	api, err := newRuntimeAPI(authority)
	if err != nil {
		return 1
	}
	if prepare == nil {
		ctx, cancel := context.WithTimeout(context.Background(), errorTimeout)
		defer cancel()
		api.report(ctx, "/init/error", initError)
		return 1
	}
	for {
		if api.invoke(prepare) != nil {
			return 1
		}
	}
}

func (api *runtimeAPI) invoke(prepare prepareResponse) error {
	poll, stopPoll := context.WithCancel(context.Background())
	defer stopPoll()
	resp, runtimeInvocation, err := api.Next(poll)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errRuntime
	}

	id := runtimeInvocation.ID()
	if id == "" {
		return errRuntime
	}
	path := "/invocation/" + id
	millis, err := strconv.ParseInt(resp.Header.Get(deadlineHeader), 10, 64)
	if err != nil || millis <= 0 || len(resp.Header.Values(deadlineHeader)) != 1 {
		ctx, cancel := context.WithTimeout(context.Background(), errorTimeout)
		defer cancel()
		api.report(ctx, path+"/error", invocationError)
		return errRuntime
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.UnixMilli(millis))
	defer cancel()
	if ctx.Err() != nil {
		return errRuntime
	}
	stopRead := context.AfterFunc(ctx, stopPoll)
	event, err := ackruntime.ReadBounded(resp.Body, maxPayload)
	stopRead()
	_ = resp.Body.Close()
	if err != nil || ctx.Err() != nil {
		api.report(ctx, path+"/error", invocationError)
		return errRuntime
	}

	trace := resp.Header.Get(traceHeader)
	if err := setTrace(trace); err != nil {
		api.report(ctx, path+"/error", invocationError)
		return errRuntime
	}
	defer func() { _ = os.Unsetenv(traceEnv) }()
	result, err := callPrepare(ctx, prepare, invocation{id: id, trace: trace, event: event, runtime: runtimeInvocation})
	if errors.Is(err, errAckOutputOccupied) {
		return errRuntime
	}
	if err != nil || result.authorize == nil || !validEnvelope(result.envelope) {
		api.report(ctx, path+"/error", invocationError)
		return errRuntime
	}
	if ctx.Err() != nil {
		return errRuntime
	}
	authorized, err := result.authorize(ctx, runtimeInvocation, sha256.Sum256(result.envelope))
	if err != nil || authorized.Finalize == nil || ctx.Err() != nil {
		return errRuntime
	}
	envelope := bytes.Clone(authorized.Envelope)
	if !validEnvelope(envelope) {
		return errRuntime
	}
	proof, err := api.Respond(ctx, authorized.Output, runtimeInvocation, envelope)
	if authorized.Output.Rejection(err) != nil && authorized.Substitute != nil && ctx.Err() == nil {
		authorized, err = authorized.Substitute(ctx, err)
		if err != nil || authorized.Finalize == nil || !validEnvelope(authorized.Envelope) {
			return errRuntime
		}
		proof, err = api.Respond(ctx, authorized.Output, runtimeInvocation, authorized.Envelope)
	}
	if err != nil || ctx.Err() != nil {
		return errRuntime
	}
	if err := authorized.Finalize(ctx, proof); err != nil || ctx.Err() != nil {
		return errRuntime
	}
	return nil
}

func setTrace(trace string) error {
	if trace == "" {
		return os.Unsetenv(traceEnv)
	}
	return os.Setenv(traceEnv, trace)
}

func callPrepare(ctx context.Context, prepare prepareResponse, event invocation) (result preparedResponse, err error) {
	defer func() {
		if recover() != nil {
			err = errRuntime
		}
	}()
	return prepare(ctx, event)
}

func validEnvelope(envelope []byte) bool {
	if len(envelope) > maxPayload {
		return false
	}
	var fields struct {
		StatusCode      int     `json:"statusCode"`
		Body            *string `json:"body"`
		IsBase64Encoded bool    `json:"isBase64Encoded"`
	}
	return json.Unmarshal(envelope, &fields) == nil && fields.StatusCode >= 100 &&
		fields.StatusCode <= 599 && fields.Body != nil
}

func (api *runtimeAPI) report(ctx context.Context, path, payload string) {
	ctx, cancel := context.WithTimeout(ctx, errorTimeout)
	defer cancel()
	if ctx.Err() == nil {
		api.Report(ctx, path, payload)
	}
}
