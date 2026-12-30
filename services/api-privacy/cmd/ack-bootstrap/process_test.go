package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
)

const (
	testID       = "synthetic-01"
	testTrace    = "Root=1-00000000-000000000000000000000001"
	testEvent    = `{"version":"2.0"}`
	testEnvelope = `{"statusCode":200,"isBase64Encoded":true,"headers":{"content-type":"application/octet-stream"},"body":"AAEC/w=="}`
	next         = runtimePath + "/invocation/next"
	response     = runtimePath + "/invocation/" + testID + "/response"
	failure      = runtimePath + "/invocation/" + testID + "/error"
)

// Este archivo modela un control sintético para verificar orden y persistencia entre
// procesos. El CAS real, la autorización y la reconciliación corresponden a otra etapa.
type testControl struct {
	Occupied bool
	Fence    int
	Receipt  *testReceipt
}

func loadControl(path string) (testControl, error) {
	var state testControl
	raw, err := os.ReadFile(path)
	if err != nil {
		return state, err
	}
	err = json.Unmarshal(raw, &state)
	return state, err
}

func saveControl(path string, state testControl) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	pending := path + ".new"
	if err := os.WriteFile(pending, raw, 0600); err != nil {
		return err
	}
	return os.Rename(pending, path)
}

func TestBootstrapChild(t *testing.T) {
	mode := os.Getenv("ACK_TEST_MODE")
	if mode == "" {
		return
	}
	if mode == "init" {
		main()
	}
	path := os.Getenv("ACK_TEST_CONTROL")
	os.Exit(run(os.Getenv("AWS_LAMBDA_RUNTIME_API"), func(ctx context.Context, event invocation) (preparedResponse, error) {
		if mode == "prepare-error" {
			return preparedResponse{}, errors.New("synthetic-private-error")
		}
		if mode == "prepare-panic" {
			panic("synthetic-private-error")
		}
		if mode == "invalid-envelope" {
			return preparedResponse{envelope: []byte(`{"body":"invalid"}`)}, nil
		}
		if mode == "permission-uncertain" {
			return preparedResponse{
				envelope: []byte(testEnvelope),
				authorize: func(context.Context, ackruntime.Invocation, [sha256.Size]byte) (authorizedResponse, error) {
					return authorizedResponse{}, errors.New("synthetic-private-error")
				},
			}, nil
		}
		if _, ok := ctx.Deadline(); !ok || event.id != testID || event.trace != testTrace ||
			os.Getenv(traceEnv) != testTrace || string(event.event) != testEvent {
			return preparedResponse{}, errRuntime
		}
		if mode == "probe" {
			status := probeAcquisition(path, os.Getenv("ACK_TEST_RECEIPT_MODE"))
			return testAuthorizedResponse(probeEnvelope(status), func(context.Context, acceptance) error { return nil }), nil
		}
		if mode != "missing-finalizer" {
			return testAuthorizedResponse([]byte(testEnvelope), testFinalizer(path, mode)), nil
		}
		return preparedResponse{envelope: []byte(testEnvelope)}, nil
	}))
}

func testAuthorizedResponse(envelope []byte, finalize func(context.Context, acceptance) error) preparedResponse {
	return preparedResponse{
		envelope: envelope,
		authorize: func(_ context.Context, inv ackruntime.Invocation, hash [sha256.Size]byte) (authorizedResponse, error) {
			if inv.ID() != testID || hash != sha256.Sum256(envelope) {
				return authorizedResponse{}, errRuntime
			}
			return authorizedResponse{Envelope: envelope, Output: inv.Output(hash, nil), Finalize: finalize}, nil
		},
	}
}

func testFinalizer(path, mode string) func(context.Context, acceptance) error {
	// acceptance contiene campos privados. El doble serializa por separado el
	// comprobante con campos exportados para poder verificarlo tras otro proceso.
	return func(ctx context.Context, proof acceptance) error {
		if err := os.WriteFile(path+".attempt", []byte("cas"), 0600); err != nil {
			return err
		}
		if mode == "cas-deadline" {
			<-ctx.Done()
		}
		want := expectedReceipt()
		id, hash := want.RequestID, want.Hash
		switch mode {
		case "wrong-request-id":
			id = "synthetic-02"
		case "wrong-envelope-hash":
			hash[0] ^= 1
		}
		state, err := loadControl(path)
		if err != nil || ctx.Err() != nil || !proof.Describes(id, hash) ||
			!state.Occupied || state.Fence != want.Fence || mode == "cas-rejected" {
			return errRuntime
		}
		// Un resultado ambiguo puede corresponder a una transacción sin commit.
		if mode != "cas-absent" {
			state.Occupied = false
			receipt := want
			if mode == "cas-inconsistent" {
				receipt.RequestID = "other"
			}
			state.Receipt = &receipt
			if err := saveControl(path, state); err != nil {
				return err
			}
		}
		switch mode {
		case "crash-after-cas":
			os.Exit(9)
		case "cas-confirmed", "cas-absent", "cas-inconsistent", "cas-inaccessible":
			if err := reconcileTestCAS(path, mode, want); err != nil {
				return err
			}
		}
		return nil
	}
}

type testReceipt struct {
	Fence     int
	RequestID string
	Hash      [sha256.Size]byte
}

func expectedReceipt() testReceipt {
	return testReceipt{Fence: 7, RequestID: testID, Hash: sha256.Sum256([]byte(testEnvelope))}
}

func readTestReceipt(path, mode string) (testControl, error) {
	if mode == "cas-inaccessible" {
		// La ruta atraviesa un archivo regular y el sistema rechaza la lectura.
		path = filepath.Join(path, "receipt")
	}
	return loadControl(path)
}

func reconcileTestCAS(path, mode string, want testReceipt) error {
	state, err := readTestReceipt(path, mode)
	result := "exact"
	switch {
	case err != nil:
		result = "inaccessible"
	case state.Receipt == nil:
		result = "absent"
	case state.Occupied || state.Fence != want.Fence || *state.Receipt != want:
		result = "inconsistent"
	}
	if err := os.WriteFile(path+".read", []byte(result), 0600); err != nil {
		return err
	}
	if result != "exact" {
		return errRuntime
	}
	return nil
}

func probeAcquisition(path, mode string) int {
	state, err := readTestReceipt(path, mode)
	want := expectedReceipt()
	if err != nil || state.Occupied || state.Fence != want.Fence || state.Receipt == nil || *state.Receipt != want {
		return http.StatusConflict
	}
	// Adquiere en el almacén compartido y conserva el comprobante anterior.
	state.Occupied = true
	state.Fence++
	if err := saveControl(path, state); err != nil {
		return http.StatusInternalServerError
	}
	return http.StatusOK
}

func probeEnvelope(status int) []byte {
	return []byte(fmt.Sprintf(`{"statusCode":%d,"body":""}`, status))
}

func checkProbe(t *testing.T, path, mode string, want int) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Error(err)
		return
	}
	var mu sync.Mutex
	var routes []string
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		routes = append(routes, r.URL.RequestURI())
		first := len(routes) == 1
		mu.Unlock()
		switch {
		case first && r.URL.Path == next && r.Method == http.MethodGet:
			serveEvent(t, w, "probe")
		case r.URL.Path == response:
			checkPost(t, r, string(probeEnvelope(want)))
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})}}
	server.Start()
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBootstrapChild$")
	cmd.Env = append(os.Environ(), "ACK_TEST_MODE=probe", "ACK_TEST_CONTROL="+path,
		"ACK_TEST_RECEIPT_MODE="+mode, "AWS_LAMBDA_RUNTIME_API="+listener.Addr().String())
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Error(err)
		return
	}
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 1 || output.Len() != 0 {
		t.Errorf("salida de la segunda operación: %v, bytes de log %d", err, output.Len())
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(routes, []string{next, response, next}) {
		t.Errorf("rutas de la segunda operación: %v", routes)
	}
}

func launch(t *testing.T, mode, authority, path string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBootstrapChild$")
	cmd.Env = append(os.Environ(), "ACK_TEST_MODE="+mode, "ACK_TEST_CONTROL="+path,
		"AWS_LAMBDA_RUNTIME_API="+authority, "HTTP_PROXY=http://127.0.0.1:1", "NO_PROXY=")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, &output
}

func waitExit(t *testing.T, cmd *exec.Cmd, output *bytes.Buffer, status int) {
	t.Helper()
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != status || output.Len() != 0 {
		t.Fatalf("salida esperada %d, obtenida %v, bytes de log %d", status, err, output.Len())
	}
}

func TestRuntimeAPIProcess(t *testing.T) {
	for _, tc := range []struct {
		mode                 string
		routes               []string
		attempted, committed bool
	}{
		{"success", []string{next, response, next}, true, true},
		{"chunked", []string{next, response, next}, true, true},
		{"cas-confirmed", []string{next, response, next}, true, true},
		{"cas-inconsistent", []string{next, response}, true, true},
		{"cas-inaccessible", []string{next, response}, true, true},
		{"cas-absent", []string{next, response}, true, false},
		{"cas-rejected", []string{next, response}, true, false},
		{"cas-deadline", []string{next, response}, true, false},
		{"wrong-fence", []string{next, response}, true, false},
		{"wrong-request-id", []string{next, response}, true, false},
		{"wrong-envelope-hash", []string{next, response}, true, false},
		{"crash-after-cas", []string{next, response}, true, true},
		{"disconnect", []string{next, response}, false, false},
		{"truncated", []string{next, response}, false, false},
		{"unframed", []string{next, response}, false, false},
		{"oversized", []string{next, response}, false, false},
		{"status", []string{next, response}, false, false},
		{"redirect", []string{next, response}, false, false},
		{"deadline", []string{next, response}, false, false},
		{"expired", []string{next}, false, false},
		{"bad-id", []string{next}, false, false},
		{"bad-deadline", []string{next, failure}, false, false},
		{"prepare-error", []string{next, failure}, false, false},
		{"prepare-panic", []string{next, failure}, false, false},
		{"invalid-envelope", []string{next, failure}, false, false},
		{"permission-uncertain", []string{next}, false, false},
		{"missing-finalizer", []string{next, failure}, false, false},
		{"init", []string{runtimePath + "/init/error"}, false, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "control.json")
			fence := 7
			if tc.mode == "wrong-fence" {
				fence++
			}
			if err := saveControl(path, testControl{Occupied: true, Fence: fence}); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			var routes []string
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("no se pudo abrir el Runtime API loopback: %v", err)
			}
			server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				routes = append(routes, r.URL.RequestURI())
				first := len(routes) == 1
				mu.Unlock()
				switch r.URL.Path {
				case next:
					if r.Method != http.MethodGet {
						t.Error("método de /next inesperado")
					}
					if !first {
						state, err := loadControl(path)
						if err != nil || state.Occupied || state.Receipt == nil || *state.Receipt != expectedReceipt() {
							t.Error("/next posterior sin comprobante del CAS")
						}
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					serveEvent(t, w, tc.mode)
				case response:
					checkPost(t, r, testEnvelope)
					if tc.mode == "chunked" {
						w.WriteHeader(http.StatusAccepted)
						if _, err := io.WriteString(w, "abc"); err != nil {
							t.Error(err)
						}
						if err := http.NewResponseController(w).Flush(); err != nil {
							t.Error(err)
						}
						// El servidor retiene el último fragmento mientras otro
						// proceso intenta adquirir el control.
						checkProbe(t, path, "", http.StatusConflict)
						checkAttempt(t, path, false)
						if _, err := io.WriteString(w, "def"); err != nil {
							t.Error(err)
						}
						return
					}
					checkAttempt(t, path, false)
					serveConfirmation(t, w, r, tc.mode)
				case failure:
					checkPost(t, r, invocationError)
					w.WriteHeader(http.StatusAccepted)
				case runtimePath + "/init/error":
					checkPost(t, r, initError)
					w.WriteHeader(http.StatusAccepted)
				default:
					t.Error("ruta inesperada")
					w.WriteHeader(http.StatusNotFound)
				}
			})}}
			server.Start()
			defer server.Close()
			authority := server.Listener.Addr().String()
			cmd, output := launch(t, tc.mode, authority, path)
			status := 1
			if tc.mode == "crash-after-cas" {
				status = 9
			}
			waitExit(t, cmd, output, status)
			mu.Lock()
			actual := append([]string(nil), routes...)
			mu.Unlock()
			if !reflect.DeepEqual(actual, tc.routes) {
				t.Fatalf("rutas %v, esperadas %v", actual, tc.routes)
			}
			checkAttempt(t, path, tc.attempted)
			checkControl(t, path, fence, tc.committed, tc.mode)
			switch tc.mode {
			case "cas-confirmed", "cas-absent", "cas-inconsistent", "cas-inaccessible":
				want := map[string]string{
					"cas-confirmed": "exact", "cas-absent": "absent",
					"cas-inconsistent": "inconsistent", "cas-inaccessible": "inaccessible",
				}[tc.mode]
				got, err := os.ReadFile(path + ".read")
				if err != nil || string(got) != want {
					t.Fatalf("lectura del comprobante: esperado %s, obtenido %q, error %v", want, got, err)
				}
			}
			switch tc.mode {
			case "disconnect", "truncated", "unframed", "oversized", "status", "redirect", "deadline",
				"cas-absent", "cas-inconsistent", "cas-inaccessible", "cas-rejected", "cas-deadline",
				"wrong-fence", "wrong-request-id", "wrong-envelope-hash":
				original, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				// Cada ejecución arranca un proceso con el mismo control durable
				// y vuelve a consultar las dependencias sintéticas.
				checkProbe(t, path, tc.mode, http.StatusConflict)
				checkProbe(t, path, tc.mode, http.StatusConflict)
				current, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(original, current) {
					t.Fatal("la operación denegada o el reinicio alteró el control")
				}
			case "cas-confirmed", "crash-after-cas":
				checkProbe(t, path, tc.mode, http.StatusOK)
				state, err := loadControl(path)
				if err != nil || !state.Occupied || state.Fence != fence+1 ||
					state.Receipt == nil || *state.Receipt != expectedReceipt() {
					t.Fatal("nueva adquisición sin conservar el comprobante exacto")
				}
			}
		})
	}
}

func checkAttempt(t *testing.T, path string, attempted bool) {
	t.Helper()
	_, err := os.Stat(path + ".attempt")
	if (attempted && err != nil) || (!attempted && !errors.Is(err, os.ErrNotExist)) {
		t.Errorf("intento de CAS esperado %v, stat %v", attempted, err)
	}
}

func checkControl(t *testing.T, path string, fence int, committed bool, mode string) {
	t.Helper()
	state, err := loadControl(path)
	if err != nil || state.Fence != fence || state.Occupied == committed || (state.Receipt != nil) != committed {
		t.Fatalf("estado durable inesperado para %s", mode)
	}
	if committed && mode != "cas-inconsistent" {
		want := expectedReceipt()
		if *state.Receipt != want {
			t.Fatal("comprobante de CAS inesperado")
		}
	}
}

func checkPost(t *testing.T, r *http.Request, want string) {
	t.Helper()
	body, err := ackruntime.ReadBounded(r.Body, maxPayload)
	if err != nil || string(body) != want || r.Method != http.MethodPost ||
		r.ContentLength != int64(len(want)) || r.Header.Get("Content-Type") != "application/json" {
		t.Error("POST difiere del contrato")
	}
}

func serveEvent(t *testing.T, w http.ResponseWriter, mode string) {
	t.Helper()
	id := testID
	budget := 10 * time.Second
	switch mode {
	case "deadline", "cas-deadline":
		budget = time.Second
	case "expired":
		budget = -time.Second
	case "bad-id":
		id = "../response"
	}
	deadline := strconv.FormatInt(time.Now().Add(budget).UnixMilli(), 10)
	if mode == "bad-deadline" {
		deadline = "invalid"
	}
	w.Header().Set(requestIDHeader, id)
	w.Header().Set(deadlineHeader, deadline)
	w.Header().Set(traceHeader, testTrace)
	if _, err := io.WriteString(w, testEvent); err != nil {
		t.Error(err)
	}
}

func serveConfirmation(t *testing.T, w http.ResponseWriter, r *http.Request, mode string) {
	t.Helper()
	switch mode {
	case "disconnect", "truncated", "unframed":
		conn, buffer, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		if mode == "disconnect" {
			return
		}
		raw := "HTTP/1.1 202 Accepted\r\nContent-Length: 5\r\n\r\nabc"
		if mode == "unframed" {
			raw = "HTTP/1.1 202 Accepted\r\nConnection: close\r\n\r\nabc"
		}
		if _, err := buffer.WriteString(raw); err != nil {
			t.Error(err)
		}
		if err := buffer.Flush(); err != nil {
			t.Error(err)
		}
	case "redirect":
		http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
	case "status":
		w.WriteHeader(http.StatusOK)
	case "deadline", "oversized":
		w.WriteHeader(http.StatusAccepted)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		if mode == "deadline" {
			<-r.Context().Done()
			return
		}
		size := 4
		if mode == "oversized" {
			size = (4 << 10) + 1
		}
		if _, err := w.Write(bytes.Repeat([]byte{'x'}, size)); err != nil {
			t.Error(err)
		}
	default:
		w.WriteHeader(http.StatusAccepted)
	}
}
