package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type incompleteConfirmation struct{}

func (incompleteConfirmation) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func TestInvocationContract(t *testing.T) {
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
		{"oversized", 202, strings.NewReader(strings.Repeat("x", (4<<10)+1)), (4 << 10) + 1, nil, false},
		{"status", 200, strings.NewReader(""), 0, nil, false},
		{"permission-uncertain", 0, nil, 0, nil, false},
		{"substituted", 202, strings.NewReader(""), 0, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := testEnvelope
			if tc.name == "substituted" {
				payload = string(probeEnvelope(http.StatusNotFound))
			}
			var mu sync.Mutex
			var order []string
			record := func(step string) {
				mu.Lock()
				defer mu.Unlock()
				order = append(order, step)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				record(req.URL.Path)
				switch req.URL.Path {
				case next:
					w.Header().Set(requestIDHeader, testID)
					w.Header().Set(deadlineHeader, "4102444800000")
					w.Header().Set(traceHeader, testTrace)
					_, _ = io.WriteString(w, testEvent)
				case response:
					checkPost(t, req, payload)
					if tc.length < 0 {
						conn, rw, err := http.NewResponseController(w).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_, _ = rw.WriteString("HTTP/1.1 202 Accepted\r\nConnection: close\r\n\r\n")
						_ = rw.Flush()
						_ = conn.Close()
						return
					}
					w.Header().Set("Content-Length", strconv.FormatInt(tc.length, 10))
					w.WriteHeader(tc.status)
					_, _ = io.Copy(w, tc.body)
				default:
					t.Error("ruta inesperada")
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			}))
			defer server.Close()
			api, err := newRuntimeAPI(server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			err = api.invoke(func(ctx context.Context, invocation invocation) (preparedResponse, error) {
				deadline, ok := ctx.Deadline()
				if !ok || deadline.UnixMilli() != 4102444800000 || invocation.id != testID ||
					invocation.trace != testTrace || string(invocation.event) != testEvent {
					t.Fatal("metadatos de invocación inesperados")
				}
				finalize := func(_ context.Context, proof acceptance) error {
					record("cas")
					if !proof.Describes(testID, sha256.Sum256([]byte(payload))) {
						t.Error("finalización vinculada a otro POST")
					}
					return tc.casErr
				}
				prepared := preparedResponse{envelope: []byte(testEnvelope), authorize: func(_ context.Context, inv ackruntime.Invocation, hash [sha256.Size]byte) (authorizedResponse, error) {
					record("permission")
					if inv.ID() != testID || hash != sha256.Sum256([]byte(testEnvelope)) {
						t.Fatal("permiso solicitado para otro sobre")
					}
					if tc.name == "permission-uncertain" {
						return authorizedResponse{}, errors.New("permiso incierto")
					}
					return authorizedResponse{Envelope: []byte(payload), Output: inv.Output(sha256.Sum256([]byte(payload)), nil), Finalize: finalize}, nil
				}}
				return prepared, nil
			})
			want := []string{next, "permission"}
			if tc.name != "permission-uncertain" {
				want = append(want, response)
			}
			if tc.wantCAS {
				want = append(want, "cas")
			}
			mu.Lock()
			defer mu.Unlock()
			if !reflect.DeepEqual(order, want) || (err == nil) != (tc.name == "accepted" || tc.name == "substituted") {
				t.Fatalf("orden %v, error %v, orden esperado %v", order, err, want)
			}
		})
	}
}
