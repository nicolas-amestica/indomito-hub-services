package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

type testTransport func(*http.Request) (*http.Response, error)

func (transport testTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

type incompleteConfirmation struct{}

func (incompleteConfirmation) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func TestInvocationContract(t *testing.T) {
	const payload = testEnvelope
	for _, tc := range []struct {
		name    string
		status  int
		body    io.Reader
		length  int64
		casErr  error
		wantCAS bool
	}{
		{"accepted", 202, strings.NewReader("ok"), 2, nil, true},
		{"cas-uncertain", 202, strings.NewReader(""), 0, errors.New("uncertain"), true},
		{"truncated", 202, incompleteConfirmation{}, 2, nil, false},
		{"unframed", 202, strings.NewReader(""), -1, nil, false},
		{"oversized", 202, strings.NewReader(strings.Repeat("x", maxConfirmation+1)), maxConfirmation + 1, nil, false},
		{"status", 200, strings.NewReader(""), 0, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var order []string
			api, err := newRuntimeAPI("localhost:9001")
			if err != nil {
				t.Fatal(err)
			}
			api.client.Transport = testTransport(func(req *http.Request) (*http.Response, error) {
				order = append(order, req.URL.Path)
				switch req.URL.Path {
				case next:
					h := make(http.Header)
					h.Set(requestIDHeader, testID)
					h.Set(deadlineHeader, "4102444800000")
					h.Set(traceHeader, testTrace)
					return &http.Response{StatusCode: http.StatusOK, Header: h, Body: io.NopCloser(strings.NewReader(testEvent))}, nil
				case response:
					checkPost(t, req, payload)
					_ = req.Body.Close()
					if req.GetBody != nil || req.URL.Host != "localhost:9001" {
						t.Error("POST reproducible o dirigido a otro host")
					}
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(tc.body), ContentLength: tc.length}, nil
				default:
					t.Fatalf("ruta inesperada: %s", req.URL.Path)
					return nil, errRuntime
				}
			})
			err = api.invoke(func(ctx context.Context, invocation invocation) (preparedResponse, error) {
				deadline, ok := ctx.Deadline()
				if !ok || deadline.UnixMilli() != 4102444800000 || invocation.id != testID ||
					invocation.trace != testTrace || string(invocation.event) != testEvent {
					t.Fatal("metadatos de invocación inesperados")
				}
				return preparedResponse{envelope: []byte(payload), finalize: func(_ context.Context, proof acceptance) error {
					order = append(order, "cas")
					if proof.requestID != testID || proof.envelopeHash != sha256.Sum256([]byte(payload)) {
						t.Error("finalización vinculada a otro POST")
					}
					return tc.casErr
				}}, nil
			})
			want := []string{next, response}
			if tc.wantCAS {
				want = append(want, "cas")
			}
			if !reflect.DeepEqual(order, want) || (err == nil) != (tc.name == "accepted") {
				t.Fatalf("orden %v, error %v, orden esperado %v", order, err, want)
			}
		})
	}
}
