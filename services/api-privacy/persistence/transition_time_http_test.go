package persistence

import (
	"context"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

type timeTestListener struct {
	connections chan net.Conn
	closed      chan struct{}
	closeOnce   sync.Once
}

func (l *timeTestListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *timeTestListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *timeTestListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}
}

func (l *timeTestListener) dial(ctx context.Context, _, address string) (net.Conn, error) {
	if address != l.Addr().String() {
		return nil, net.ErrClosed
	}
	client, server := net.Pipe()
	select {
	case l.connections <- server:
		return client, nil
	case <-ctx.Done():
	case <-l.closed:
	}
	_ = client.Close()
	_ = server.Close()
	return nil, net.ErrClosed
}

func inMemoryTimeServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *timeTestListener) {
	t.Helper()
	listener := &timeTestListener{connections: make(chan net.Conn), closed: make(chan struct{})}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, listener
}

func trustedTimeServer(t *testing.T, handler http.HandlerFunc) (string, *x509.CertPool) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return server.URL + "/utc", roots
}

func readTimeNonce(t *testing.T, r *http.Request) string {
	t.Helper()
	var body map[string]string
	err := json.NewDecoder(r.Body).Decode(&body)
	nonce := body["nonce"]
	raw, hexErr := hex.DecodeString(nonce)
	if err != nil || len(body) != 1 || hexErr != nil || len(raw) != 32 ||
		r.Method != http.MethodPost || r.URL.RequestURI() != "/utc" ||
		r.Header.Get("Content-Type") != "application/json" ||
		r.Header.Get("Accept") != "application/json" ||
		r.Header.Get("Cache-Control") != "no-store, no-cache" {
		t.Error("unexpected time request")
	}
	return nonce
}

func writeTimeReply(w http.ResponseWriter, nonce string, earliest, latest time.Time) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"nonce": nonce, "earliest": earliest.Format(time.RFC3339Nano), "latest": latest.Format(time.RFC3339Nano),
	})
}

func TestHTTPTransitionTimeContract(t *testing.T) {
	fixed := time.Date(2040, 1, 2, 3, 4, 5, 0, time.UTC)
	var mu sync.Mutex
	var firstNonce string
	server, listener := inMemoryTimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		nonce := readTimeNonce(t, r)
		mu.Lock()
		defer mu.Unlock()
		if firstNonce == "" {
			firstNonce = nonce
		} else if nonce == firstNonce {
			t.Error("reused nonce")
		}
		w.Header().Set("Date", "Sat, 01 Jan 2000 00:00:00 GMT")
		writeTimeReply(w, firstNonce, fixed, fixed.Add(time.Millisecond))
	})
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	source, err := newHTTPTransitionTimeSource(server.URL+"/utc", roots, listener.dial)
	if err != nil {
		t.Fatal(err)
	}
	earliest, latest, err := source(t.Context())
	if err != nil || earliest != fixed || latest != fixed.Add(time.Millisecond) {
		t.Fatalf("expected provider bounds: %v", err)
	}
	earliest, latest, err = source(t.Context())
	if err != privacy.Unavailable || !earliest.IsZero() || !latest.IsZero() {
		t.Fatalf("expected replay rejection: %v", err)
	}
	untrusted, err := newHTTPTransitionTimeSource(server.URL+"/utc", x509.NewCertPool(), listener.dial)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := untrusted(t.Context()); err != privacy.Unavailable {
		t.Fatalf("expected TLS verification failure: %v", err)
	}
	wrongHost, err := newHTTPTransitionTimeSource("https://wrong-host.invalid/utc", roots,
		func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "wrong-host.invalid:443" {
				return nil, net.ErrClosed
			}
			return listener.dial(ctx, network, listener.Addr().String())
		})
	if err != nil {
		t.Fatal(err)
	}
	if earliest, latest, err := wrongHost(t.Context()); err != privacy.Unavailable || !earliest.IsZero() || !latest.IsZero() {
		t.Fatalf("expected TLS hostname rejection: %v", err)
	}
}

func TestHTTPTransitionTimeRejectsInvalidReplies(t *testing.T) {
	for _, name := range []string{"redirect", "status", "media type", "oversize", "uncertain", "reversed", "slow", "slow body", "duplicate", "trailing", "offset"} {
		t.Run(name, func(t *testing.T) {
			server, listener := inMemoryTimeServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					t.Error("followed redirect")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				nonce := readTimeNonce(t, r)
				now := time.Date(2040, 1, 2, 3, 4, 5, 0, time.UTC)
				switch name {
				case "redirect":
					http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
				case "status":
					w.WriteHeader(http.StatusServiceUnavailable)
				case "media type":
					w.WriteHeader(http.StatusOK)
				case "oversize":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(strings.Repeat(" ", maxTransitionTimeBody+1)))
				case "uncertain":
					writeTimeReply(w, nonce, now, now.Add(maxTransitionTimeUncertainty))
				case "reversed":
					writeTimeReply(w, nonce, now, now.Add(-time.Millisecond))
				case "slow":
					<-r.Context().Done()
				case "slow body":
					w.Header().Set("Content-Type", "application/json")
					writeTimeReply(w, nonce, now, now)
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error("could not flush response headers and body")
						return
					}
					<-r.Context().Done()
				default:
					w.Header().Set("Content-Type", "application/json")
					date := now.Format(time.RFC3339Nano)
					switch name {
					case "duplicate":
						_, _ = fmt.Fprintf(w, `{"nonce":%q,"nonce":%q,"earliest":%q,"latest":%q}`, nonce, nonce, date, date)
					case "trailing":
						_, _ = fmt.Fprintf(w, `{"nonce":%q,"earliest":%q,"latest":%q} {}`, nonce, date, date)
					case "offset":
						offset := strings.TrimSuffix(date, "Z") + "+00:00"
						_, _ = fmt.Fprintf(w, `{"nonce":%q,"earliest":%q,"latest":%q}`, nonce, offset, date)
					}
				}
			})
			roots := x509.NewCertPool()
			roots.AddCert(server.Certificate())
			source, err := newHTTPTransitionTimeSource(server.URL+"/utc", roots, listener.dial)
			if err != nil {
				t.Fatal(err)
			}
			if earliest, latest, err := source(t.Context()); err != privacy.Unavailable || !earliest.IsZero() || !latest.IsZero() {
				t.Fatalf("expected generic rejection: %v", err)
			}
		})
	}
}

func TestHTTPTransitionTimeRequiresExplicitConfiguration(t *testing.T) {
	for _, endpoint := range []string{"", "http://localhost", "https:///utc", "https://user@localhost", "https://localhost?query", "https://localhost/#"} {
		if _, err := NewHTTPTransitionTimeSource(endpoint, nil); err != privacy.Invalid {
			t.Fatal("accepted invalid provider configuration")
		}
	}
	cfg := aws.Config{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}}
	if _, err := OpenDynamoDBWithTransitionTime(cfg, "privacy", "", nil); err != privacy.Invalid {
		t.Fatal("accepted missing provider")
	}
	if _, err := OpenDynamoDBWithTransitionTime(aws.Config{Region: "us-east-1"}, "privacy", "https://localhost", nil); err != privacy.Invalid {
		t.Fatal("accepted implicit AWS credentials")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	source, err := NewHTTPTransitionTimeSource("https://localhost", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source(ctx); err != privacy.Unavailable {
		t.Fatal("accepted canceled request")
	}
}

type failingTimeBody struct {
	io.Reader
	closed bool
}

func (b *failingTimeBody) Close() error {
	b.closed = true
	return io.ErrClosedPipe
}

func TestTransitionTimeResponseRejectsCloseFailure(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadGateway} {
		body := &failingTimeBody{Reader: strings.NewReader("{}")}
		data, err := readTransitionTimeResponse(&http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       body,
		})
		if !body.closed || data != nil || err != privacy.Unavailable {
			t.Fatal("response close failure must reject the sample")
		}
	}
}
