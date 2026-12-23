package requesthttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

type failedBodyReader struct{}

func (failedBodyReader) Read([]byte) (int, error) {
	return 0, errors.New("private reader error")
}

func TestTransitionHandler(t *testing.T) {
	id, operator, operation, evidence := ulid.Make().String(), ulid.Make().String(), ulid.Make().String(), ulid.Make().String()
	valid := `{"type":"BEGIN_VERIFICATION","expectedVersion":1,"evidenceRef":"` + evidence + `"}`
	atLimit := valid + strings.Repeat(" ", maxJSONBodyBytes-len(valid))
	for _, tc := range []struct {
		name, body string
		media      []string
		edit       func(*http.Request)
		want       privacy.Code
		applyError error
	}{
		{name: "exact limit", body: atLimit, media: []string{"application/json; charset=UTF-8"}},
		{name: "duplicate media", body: valid, media: []string{"application/json", "application/json"}, want: privacy.UnsupportedMedia},
		{name: "non UTF-8 charset", body: valid, media: []string{"application/json; charset=iso-8859-1"}, want: privacy.UnsupportedMedia},
		{name: "invalid UTF-8", body: valid + "\xff", want: privacy.Malformed},
		{name: "known oversize", body: atLimit + " ", want: privacy.TooLarge},
		{name: "streaming oversize", body: atLimit + " ", edit: func(r *http.Request) { r.ContentLength = -1 }, want: privacy.TooLarge},
		{name: "read failure after valid JSON", body: valid, edit: func(r *http.Request) {
			r.Body = io.NopCloser(io.MultiReader(r.Body, failedBodyReader{}))
		}, want: privacy.Malformed},
		{name: "body impersonation", body: strings.TrimSuffix(valid, "}") + `,"operator":"client-supplied"}`, want: privacy.Invalid},
		{name: "body operation ID", body: strings.TrimSuffix(valid, "}") + `,"operationID":"client-supplied"}`, want: privacy.Invalid},
		{name: "unknown error is private", body: valid, want: privacy.Internal, applyError: errors.New("private storage error")},
		{name: "wrapped canonical error", body: valid, want: privacy.Forbidden, applyError: errors.Join(errors.New("private storage error"), privacy.Forbidden)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			handler := NewTransitionHandler(func(_ context.Context, gotID, gotOperator, gotOperation privacy.Ref, input domain.TransitionInput, correlation privacy.Correlation) (domain.RequestView, error) {
				calls++
				if string(gotID) != id || string(gotOperator) != operator || string(gotOperation) != operation ||
					input.Type != domain.BeginVerification || input.ExpectedVersion != 1 || string(input.EvidenceRef) != evidence ||
					correlation.ID() == "" {
					t.Fatal("unexpected transition arguments")
				}
				return domain.RequestView{ID: gotID, State: privacy.Verifying, Version: 2}, tc.applyError
			})
			req := httptest.NewRequest(http.MethodPost, "/?id=client-supplied", strings.NewReader(tc.body))
			req.SetPathValue("id", id)
			req.Header.Set("X-Operator", "client-supplied")
			req.Header.Set("Idempotency-Key", "client-supplied")
			req.Header.Set("X-Correlation-Id", "client-supplied")
			req.Header["Content-Type"] = tc.media
			if tc.media == nil {
				req.Header.Set("Content-Type", "application/json")
			}
			if tc.edit != nil {
				tc.edit(req)
			}
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req.WithContext(WithTransitionAttempt(req.Context(), privacy.Ref(operator), privacy.Ref(operation))))
			trace := res.Header().Get("X-Correlation-Id")
			if _, err := ulid.ParseStrict(trace); err != nil ||
				res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("Content-Type") != "application/json" {
				t.Fatal("unexpected transition response headers")
			}
			if tc.want == "" {
				var view domain.RequestView
				if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &view) != nil ||
					string(view.ID) != id || view.State != privacy.Verifying || view.Version != 2 || calls != 1 {
					t.Fatal("expected safe transition projection")
				}
				return
			}

			var envelope struct {
				Code    privacy.Code
				Message string
				Details json.RawMessage
				TraceID string
			}
			if res.Code != tc.want.HTTPStatus() || json.Unmarshal(res.Body.Bytes(), &envelope) != nil ||
				envelope.Code != tc.want || envelope.Message == "" || string(envelope.Details) != "{}" || envelope.TraceID != trace ||
				strings.Contains(res.Body.String(), "private") || strings.Contains(res.Body.String(), "client-supplied") ||
				(calls == 1) != (tc.applyError != nil) {
				t.Fatalf("unexpected transition error response: %d, calls=%d", res.Code, calls)
			}
		})
	}

	handler := NewTransitionHandler(nil)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(valid))
	req.Header.Set("X-Operator", operator)
	req.Header.Set("Idempotency-Key", operation)
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusUnauthorized || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("expected rejection without trusted context")
	}

	res = httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/", nil))
	if res.Code != http.StatusMethodNotAllowed || res.Header().Get("Allow") != http.MethodPost || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("expected method rejection")
	}
}
