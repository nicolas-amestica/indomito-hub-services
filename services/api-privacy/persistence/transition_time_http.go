package persistence

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

const (
	transitionTimeHTTPTimeout = 750 * time.Millisecond
	maxTransitionTimeBody     = 1024
)

// OpenDynamoDBWithTransitionTime builds a DynamoDB adapter from explicit server
// configuration. The caller supplies the AWS region, credentials provider, table,
// and approved time endpoint. Construction performs no connectivity check.
func OpenDynamoDBWithTransitionTime(cfg aws.Config, table, endpoint string, roots *x509.CertPool) (*DynamoDB, error) {
	if strings.TrimSpace(cfg.Region) == "" || cfg.Credentials == nil {
		return nil, privacy.Invalid
	}
	source, err := NewHTTPTransitionTimeSource(endpoint, roots)
	if err != nil {
		return nil, err
	}
	return NewDynamoDBWithTransitionTime(dynamodb.NewFromConfig(cfg), table, source)
}

// NewHTTPTransitionTimeSource binds one HTTPS endpoint from trusted server configuration.
// A nil roots pool uses system roots. A supplied pool is copied and replaces system roots.
// The provider must observe UTC after receiving each POST and before sending its reply.
// The POST contains only a random hex nonce. The provider must return HTTP 200 with
// application/json and exactly three string fields: nonce (echoed), earliest and latest
// (inclusive UTC bounds in RFC3339 with a Z suffix). TLS authenticates the configured
// provider. The provider is responsible for accurate bounds and cache-free observations.
// The client uses monotonic elapsed time to bound freshness. Standard TLS certificate
// validation still uses the system clock. This adapter supplies no default provider.
func NewHTTPTransitionTimeSource(endpoint string, roots *x509.CertPool) (TransitionTimeSource, error) {
	return newHTTPTransitionTimeSource(endpoint, roots, nil)
}

func newHTTPTransitionTimeSource(endpoint string, roots *x509.CertPool, dial func(context.Context, string, string) (net.Conn, error)) (TransitionTimeSource, error) {
	target, err := url.Parse(endpoint)
	if err != nil || target.Scheme != "https" || target.Hostname() == "" ||
		target.User != nil || target.RawQuery != "" || target.ForceQuery || strings.Contains(endpoint, "#") {
		return nil, privacy.Invalid
	}
	if roots != nil {
		roots = roots.Clone()
	}
	transport := &http.Transport{
		DialContext:            dial,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		DisableCompression:     true,
		MaxIdleConns:           2,
		IdleConnTimeout:        30 * time.Second,
		MaxResponseHeaderBytes: 8 * 1024,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   transitionTimeHTTPTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return func(ctx context.Context) (time.Time, time.Time, error) {
		started := time.Now()
		var random [32]byte
		if _, err := rand.Read(random[:]); err != nil {
			return time.Time{}, time.Time{}, privacy.Unavailable
		}
		nonce := hex.EncodeToString(random[:])
		body := strings.NewReader(`{"nonce":"` + nonce + `"}`)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), body)
		if err != nil {
			return time.Time{}, time.Time{}, privacy.Unavailable
		}
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Cache-Control", "no-store, no-cache")
		response, err := client.Do(request)
		if err != nil {
			return time.Time{}, time.Time{}, privacy.Unavailable
		}
		data, err := readTransitionTimeResponse(response)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		earliest, latest, ok := decodeTransitionTime(data, nonce)
		elapsed := time.Since(started)
		if !ok || ctx.Err() != nil || elapsed >= transitionTimeHTTPTimeout ||
			latest.Sub(earliest) > maxTransitionTimeUncertainty-elapsed {
			return time.Time{}, time.Time{}, privacy.Unavailable
		}
		return earliest, latest, nil
	}, nil
}

func readTransitionTimeResponse(response *http.Response) (data []byte, resultErr error) {
	defer func() {
		if err := response.Body.Close(); err != nil {
			data, resultErr = nil, privacy.Unavailable
		}
	}()
	contentType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || err != nil || contentType != "application/json" {
		return nil, privacy.Unavailable
	}
	data, err = io.ReadAll(io.LimitReader(response.Body, maxTransitionTimeBody+1))
	if err != nil || len(data) > maxTransitionTimeBody {
		return nil, privacy.Unavailable
	}
	return data, nil
}

func decodeTransitionTime(data []byte, nonce string) (time.Time, time.Time, bool) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	open, err := decoder.Token()
	if err != nil || open != json.Delim('{') {
		return time.Time{}, time.Time{}, false
	}
	fields := make(map[string]string, 3)
	for decoder.More() {
		key, err := decoder.Token()
		name, _ := key.(string)
		if err != nil || (name != "nonce" && name != "earliest" && name != "latest") {
			return time.Time{}, time.Time{}, false
		}
		value, err := decoder.Token()
		text, isString := value.(string)
		if _, exists := fields[name]; exists || err != nil || !isString {
			return time.Time{}, time.Time{}, false
		}
		fields[name] = text
	}
	closeToken, err := decoder.Token()
	if err != nil || closeToken != json.Delim('}') || fields["nonce"] != nonce ||
		!strings.HasSuffix(fields["earliest"], "Z") || !strings.HasSuffix(fields["latest"], "Z") {
		return time.Time{}, time.Time{}, false
	}
	if _, err := decoder.Token(); err != io.EOF {
		return time.Time{}, time.Time{}, false
	}
	earliest, firstErr := time.Parse(time.RFC3339Nano, fields["earliest"])
	latest, lastErr := time.Parse(time.RFC3339Nano, fields["latest"])
	ok := firstErr == nil && lastErr == nil && !earliest.IsZero() && !latest.Before(earliest)
	return earliest, latest, ok
}
