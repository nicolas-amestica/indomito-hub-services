package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"time"
)

const (
	runtimePath     = "/2018-06-01/runtime"
	requestIDHeader = "Lambda-Runtime-Aws-Request-Id"
	deadlineHeader  = "Lambda-Runtime-Deadline-Ms"
	traceHeader     = "Lambda-Runtime-Trace-Id"
	traceEnv        = "_X_AMZN_TRACE_ID"
	maxPayload      = 6 << 20
	maxConfirmation = 4 << 10
	errorTimeout    = 2 * time.Second
	initError       = `{"errorType":"BootstrapInitializationError","errorMessage":"Initialization failed"}`
	invocationError = `{"errorType":"BootstrapInvocationError","errorMessage":"Invocation failed"}`
)

var (
	validRequestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	errRuntime     = errors.New("runtime exchange failed")
)

type invocation struct {
	id, trace string
	event     []byte
}

// preparedResponse solo procede de la frontera privada. El finalizador devuelve nil
// únicamente si puede demostrar el commit durable para el permiso y el sobre exactos.
type preparedResponse struct {
	envelope []byte
	finalize func(context.Context, acceptance) error
}

type acceptance struct {
	requestID    string
	envelopeHash [sha256.Size]byte
}

type prepareResponse func(context.Context, invocation) (preparedResponse, error)

type runtimeAPI struct {
	base   string
	client *http.Client
}

func main() {
	// La integración productiva se incorporará cuando exista un finalizador durable.
	os.Exit(run(os.Getenv("AWS_LAMBDA_RUNTIME_API"), nil))
}

func newRuntimeAPI(authority string) (*runtimeAPI, error) {
	host, port, err := net.SplitHostPort(authority)
	number, portErr := strconv.ParseUint(port, 10, 16)
	base := "http://" + authority
	parsed, parseErr := url.Parse(base)
	if err != nil || host == "" || portErr != nil || number == 0 ||
		parseErr != nil || parsed.Host != authority || parsed.User != nil {
		return nil, errRuntime
	}
	// Cada intercambio usa una conexión nueva. El POST tampoco permite reconstruir su cuerpo.
	transport := &http.Transport{
		DialContext:            (&net.Dialer{Timeout: errorTimeout}).DialContext,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 16 << 10,
	}
	return &runtimeAPI{base: base + runtimePath, client: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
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
	resp, err := api.exchange(poll, http.MethodGet, "/invocation/next", nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errRuntime
	}

	id := resp.Header.Get(requestIDHeader)
	if len(resp.Header.Values(requestIDHeader)) != 1 || !validRequestID.MatchString(id) {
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
	event, err := readBounded(resp.Body, maxPayload)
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
	result, err := callPrepare(ctx, prepare, invocation{id: id, trace: trace, event: event})
	if err != nil || result.finalize == nil || !validEnvelope(result.envelope) {
		api.report(ctx, path+"/error", invocationError)
		return errRuntime
	}
	if ctx.Err() != nil {
		return errRuntime
	}

	envelope := bytes.Clone(result.envelope)
	proof := acceptance{requestID: id, envelopeHash: sha256.Sum256(envelope)}
	if err := api.post(ctx, path+"/response", envelope); err != nil || ctx.Err() != nil {
		return errRuntime
	}
	if err := result.finalize(ctx, proof); err != nil || ctx.Err() != nil {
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
		_ = api.post(ctx, path, []byte(payload))
	}
}

func (api *runtimeAPI) post(ctx context.Context, path string, payload []byte) error {
	resp, err := api.exchange(ctx, http.MethodPost, path, payload)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// Un cierre sin framing no permite distinguir un cuerpo íntegro de una desconexión.
	if resp.StatusCode != http.StatusAccepted ||
		(resp.ContentLength < 0 && len(resp.TransferEncoding) == 0) {
		return errRuntime
	}
	_, err = readBounded(resp.Body, maxConfirmation)
	return err
}

func (api *runtimeAPI) exchange(ctx context.Context, method, path string, payload []byte) (*http.Response, error) {
	var body io.Reader
	if payload != nil {
		body = io.NopCloser(bytes.NewReader(payload))
	}
	req, err := http.NewRequestWithContext(ctx, method, api.base+path, body)
	if err != nil {
		return nil, errRuntime
	}
	if payload != nil {
		req.ContentLength = int64(len(payload))
		req.Header.Set("Content-Type", "application/json")
	}
	return api.client.Do(req)
}

func readBounded(body io.Reader, limit int64) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || int64(len(payload)) > limit {
		return nil, errRuntime
	}
	return payload, nil
}
