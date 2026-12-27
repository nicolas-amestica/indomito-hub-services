package requesthttp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

const validIntakeBody = `{"right":"ACCESS","contactChannel":"EMAIL","contactValue":"synthetic@example.test"}`

func TestIntakeHandler(t *testing.T) {
	calls := 0
	intake, err := domain.NewIntake(unusedIntakeStore{}, func() (time.Time, error) {
		calls++
		return time.Time{}, privacy.Unavailable
	}, func(privacy.Right, time.Time) domain.DeadlinePolicy {
		return domain.DeadlinePolicy{}
	}, make([]byte, 32), func(privacy.Ref, privacy.Code) {})
	if err != nil {
		t.Fatal(err)
	}
	handler := NewIntakeHandler(intake)
	key := "legacy-attempt-key"
	atLimit := validIntakeBody + strings.Repeat(" ", maxJSONBodyBytes-len(validIntakeBody))
	seen := map[string]bool{}
	for _, tc := range []struct {
		name, body string
		keys       []string
		media      string
		chunked    bool
		status     int
		code       privacy.Code
	}{
		{"accepted despite dependency failure", validIntakeBody, []string{key}, "application/json", false, 202, ""},
		{"exact streaming limit", atLimit, []string{key}, "application/json; charset=UTF-8", true, 202, ""},
		{"known oversize", atLimit + " ", []string{key}, "application/json", false, 413, privacy.TooLarge},
		{"chunked oversize", atLimit + " ", []string{key}, "application/json", true, 413, privacy.TooLarge},
		{"missing media type", validIntakeBody, []string{key}, "", false, 415, privacy.UnsupportedMedia},
		{"wrong media type", validIntakeBody, []string{key}, "text/plain", false, 415, privacy.UnsupportedMedia},
		{"missing key", validIntakeBody, nil, "application/json", false, 400, privacy.Invalid},
		{"multiple keys", validIntakeBody, []string{key, key}, "application/json", false, 400, privacy.Invalid},
		{"combined keys", validIntakeBody, []string{key + "," + key}, "application/json", false, 400, privacy.Invalid},
		{"short key", validIntakeBody, []string{strings.Repeat("a", 15)}, "application/json", false, 400, privacy.Invalid},
		{"long key", validIntakeBody, []string{strings.Repeat("a", 129)}, "application/json", false, 400, privacy.Invalid},
		{"invalid email", strings.Replace(validIntakeBody, "synthetic@example.test", "invalid", 1), []string{key}, "application/json", false, 400, privacy.Invalid},
		{"long email", strings.Replace(validIntakeBody, "synthetic", strings.Repeat("a", 242), 1), []string{key}, "application/json", false, 400, privacy.Invalid},
		{"email at UTF-8 byte limit", strings.Replace(validIntakeBody, "synthetic@example.test", privacyEmailAtByteLimit, 1), []string{key}, "application/json", false, 202, ""},
		{"email over UTF-8 byte limit", strings.Replace(validIntakeBody, "synthetic@example.test", privacyEmailOverByteLimit, 1), []string{key}, "application/json", false, 400, privacy.Invalid},
		{"malformed JSON", `{"right":`, []string{key}, "application/json", false, 400, privacy.Invalid},
		{"non-object JSON", `[]`, []string{key}, "application/json", false, 400, privacy.Malformed},
		{"invalid UTF-8", validIntakeBody + "\xff", []string{key}, "application/json", false, 400, privacy.Malformed},
		{"trailing JSON", validIntakeBody + `{}`, []string{key}, "application/json", false, 400, privacy.Malformed},
		{"duplicate field", `{"right":"ACCESS","right":"ACCESS"}`, []string{key}, "application/json", false, 400, privacy.Invalid},
		{"unknown field", `{"contact":"synthetic@example.test"}`, []string{key}, "application/json", false, 400, privacy.Invalid},
		{"null field", `{"right":null}`, []string{key}, "application/json", false, 400, privacy.Invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			if tc.chunked {
				req.ContentLength = -1
				req.TransferEncoding = []string{"chunked"}
			}
			req.Header.Set("Content-Type", tc.media)
			req.Header.Set("X-Correlation-Id", "client-supplied")
			for _, value := range tc.keys {
				req.Header.Add("Idempotency-Key", value)
			}
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			assertOpenAPIResponse(t, intakePath, http.MethodPost, res)

			header := res.Header()
			trace := header.Get("X-Correlation-Id")
			if _, err := ulid.ParseStrict(trace); err != nil || seen[trace] {
				t.Fatal("expected a fresh server-generated correlation ID")
			}
			seen[trace] = true
			if res.Code != tc.status || header.Get("Cache-Control") != "no-store" ||
				header.Get("Content-Type") != "application/json" || header.Get("Location") != "" ||
				header.Get("Retry-After") != "" {
				t.Fatalf("unexpected response status or headers: %d", res.Code)
			}
			if tc.status == http.StatusAccepted {
				assertOpenAPIRequest(t, intakePath, tc.body)
				if res.Body.String() != `{"status":"RECEIVED"}` || calls != before+1 {
					t.Fatal("expected submission and uniform acknowledgment")
				}
				return
			}
			switch tc.name {
			case "short key", "long key", "combined keys":
				assertOpenAPIParameterRejected(t, intakePath, "post", "Idempotency-Key", tc.keys[0])
			case "invalid email", "long email":
				assertOpenAPIRequestRejected(t, intakePath, tc.body)
			}

			var envelope struct {
				Code    privacy.Code
				Message string
				Details json.RawMessage
				TraceID string
			}
			if err := json.Unmarshal(res.Body.Bytes(), &envelope); err != nil ||
				envelope.Code != tc.code || envelope.Message == "" || envelope.TraceID != trace ||
				string(envelope.Details) != "{}" || calls != before ||
				strings.Contains(res.Body.String(), "example.test") || strings.Contains(res.Body.String(), key) {
				t.Fatal("expected a safe canonical error before submission")
			}
		})
	}

	for _, tc := range []struct {
		name  string
		media []string
		body  io.Reader
		code  privacy.Code
	}{
		{"duplicate media", []string{"application/json", "application/json"}, strings.NewReader(validIntakeBody), privacy.UnsupportedMedia},
		{"non UTF-8 charset", []string{"application/json; charset=iso-8859-1"}, strings.NewReader(validIntakeBody), privacy.UnsupportedMedia},
		{"body read failure", []string{"application/json"}, io.MultiReader(strings.NewReader(validIntakeBody), failedBodyReader{}), privacy.Malformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls
			req := httptest.NewRequest(http.MethodPost, "/", tc.body)
			req.Header["Content-Type"] = tc.media
			req.Header.Set("Idempotency-Key", key)
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			assertOpenAPIResponse(t, intakePath, http.MethodPost, res)
			var envelope struct{ Code privacy.Code }
			if res.Code != tc.code.HTTPStatus() || res.Header().Get("Cache-Control") != "no-store" ||
				json.Unmarshal(res.Body.Bytes(), &envelope) != nil || envelope.Code != tc.code ||
				strings.Contains(res.Body.String(), "private reader error") || calls != before {
				t.Fatal("expected private rejection before intake submission")
			}
		})
	}

	before := calls
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/", nil))
	assertOpenAPIResponse(t, intakePath, http.MethodPost, res)
	if res.Code != http.StatusMethodNotAllowed || res.Header().Get("Allow") != http.MethodPost ||
		res.Header().Get("Cache-Control") != "no-store" || calls != before {
		t.Fatal("expected method rejection before submission")
	}
}

type unusedIntakeStore struct{ domain.Store }
