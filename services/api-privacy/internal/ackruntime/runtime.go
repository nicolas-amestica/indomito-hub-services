package ackruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"
)

const runtimePath = "/2018-06-01/runtime"
const maxConfirmation = 4 << 10
const errorTimeout = 2 * time.Second

var errBeforeTransport = errors.New("runtime deadline elapsed before transport")
var errRuntime = errors.New("runtime exchange failed")
var requestID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// ValidInvocationID valida el identificador opaco de /next.
func ValidInvocationID(id string) bool { return requestID.MatchString(id) }

type Runtime struct {
	base   string
	client *http.Client
}

const requestIDHeader = "Lambda-Runtime-Aws-Request-Id"

// Invocation identifies the exact /next exchange and owns its single response POST.
type Invocation struct{ state *invocation }

type invocation struct {
	api  *Runtime
	id   string
	sent atomic.Bool
}

func (i Invocation) ID() string {
	if i.state == nil {
		return ""
	}
	return i.state.id
}

// Output vincula un único intento físico a su invocación y sobre.
type Output struct{ state *output }
type output struct {
	inv     *invocation
	guard   func(context.Context) (time.Time, error)
	hash    [sha256.Size]byte
	started atomic.Bool
}

// Acceptance solo se emite después de leer íntegramente el 202.
type Acceptance struct{ accepted *output }

func (i Invocation) Output(hash [sha256.Size]byte, guard func(context.Context) (time.Time, error)) Output {
	if i.state == nil {
		return Output{}
	}
	return Output{&output{inv: i.state, hash: hash, guard: guard}}
}

func (o Output) Matches(a Acceptance) bool {
	return o.state != nil && o.state == a.accepted
}

// Rejection returns the cause only for a guard that blocked this exact output before HTTP.
func (o Output) Rejection(err error) error {
	if rejection, ok := err.(*preflightRejection); ok && rejection.output == o.state {
		return rejection.cause
	}
	return nil
}

type preflightRejection struct {
	output *output
	cause  error
}

func (*preflightRejection) Error() string { return "runtime output rejected before transport" }

func (a Acceptance) Describes(id string, hash [sha256.Size]byte) bool {
	return a.accepted != nil && a.accepted.inv.id == id && a.accepted.hash == hash
}

func (api *Runtime) Respond(ctx context.Context, o Output, inv Invocation, payload []byte) (Acceptance, error) {
	payload = bytes.Clone(payload)
	if inv.state == nil || inv.state.api != api || o.state == nil || o.state.inv != inv.state ||
		o.state.hash != sha256.Sum256(payload) || ctx.Err() != nil || inv.state.sent.Load() ||
		!o.state.started.CompareAndSwap(false, true) {
		return Acceptance{}, errRuntime
	}
	sendCtx := ctx
	if o.state.guard != nil {
		deadline, err := o.state.guard(ctx)
		if err != nil {
			return Acceptance{}, &preflightRejection{output: o.state, cause: err}
		}
		var cancel context.CancelFunc
		sendCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	err := api.post(sendCtx, "/invocation/"+inv.ID()+"/response", payload, func() error {
		if deadline, ok := sendCtx.Deadline(); sendCtx.Err() != nil || (ok && !time.Now().Before(deadline)) {
			return errBeforeTransport
		}
		if !inv.state.sent.CompareAndSwap(false, true) {
			return errRuntime
		}
		return nil
	})
	if err == errBeforeTransport && o.state.guard != nil && ctx.Err() == nil {
		// No transport was attempted. Reclassify against the current clock for fencing.
		if _, guardErr := o.state.guard(ctx); guardErr != nil {
			return Acceptance{}, &preflightRejection{output: o.state, cause: guardErr}
		}
	}
	if err != nil || sendCtx.Err() != nil {
		return Acceptance{}, errRuntime
	}
	return Acceptance{o.state}, nil
}

func (api *Runtime) Next(ctx context.Context) (*http.Response, Invocation, error) {
	resp, err := api.exchange(ctx, http.MethodGet, "/invocation/next", nil, nil)
	if err != nil {
		return nil, Invocation{}, err
	}
	id := resp.Header.Get(requestIDHeader)
	if resp.StatusCode != http.StatusOK || len(resp.Header.Values(requestIDHeader)) != 1 || !ValidInvocationID(id) {
		return resp, Invocation{}, nil
	}
	return resp, Invocation{&invocation{api: api, id: id}}, nil
}

func (api *Runtime) Report(ctx context.Context, path, payload string) {
	_ = api.post(ctx, path, []byte(payload), nil)
}

func New(authority string) (*Runtime, error) {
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
	return &Runtime{base: base + runtimePath, client: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (api *Runtime) post(ctx context.Context, path string, payload []byte, before func() error) error {
	resp, err := api.exchange(ctx, http.MethodPost, path, payload, before)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// Un cierre sin framing no permite distinguir un cuerpo íntegro de una desconexión.
	if resp.StatusCode != http.StatusAccepted ||
		(resp.ContentLength < 0 && len(resp.TransferEncoding) == 0) {
		return errRuntime
	}
	_, err = ReadBounded(resp.Body, maxConfirmation)
	return err
}

func (api *Runtime) exchange(ctx context.Context, method, path string, payload []byte, before func() error) (*http.Response, error) {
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
	if before != nil {
		if err := before(); err != nil {
			return nil, err
		}
	}
	return api.client.Do(req)
}

func ReadBounded(body io.Reader, limit int64) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || int64(len(payload)) > limit {
		return nil, errRuntime
	}
	return payload, nil
}
