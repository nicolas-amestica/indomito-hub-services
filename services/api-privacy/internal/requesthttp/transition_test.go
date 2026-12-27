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
	"time"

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
		{name: "CLOSE with evidence", body: `{"type":"CLOSE","expectedVersion":1,"evidenceRef":"` + evidence + `"}`, want: privacy.Invalid},
		{name: "short evidence id", body: strings.Replace(valid, evidence, evidence[1:], 1), want: privacy.Invalid},
		{name: "version overflow", body: strings.Replace(valid, `"expectedVersion":1`, `"expectedVersion":18446744073709551616`, 1), want: privacy.Invalid},
		{name: "version with fraction", body: strings.Replace(valid, `"expectedVersion":1`, `"expectedVersion":1.0`, 1), want: privacy.Invalid},
		{name: "version with exponent", body: strings.Replace(valid, `"expectedVersion":1`, `"expectedVersion":1e0`, 1), want: privacy.Invalid},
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
				now := time.Unix(0, 0).UTC()
				return domain.RequestView{ID: gotID, Right: privacy.Access, State: privacy.Verifying, Version: 2, ReceivedAt: now, UpdatedAt: now}, tc.applyError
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
			assertOpenAPIResponse(t, transitionPath, http.MethodPost, res)
			trace := res.Header().Get("X-Correlation-Id")
			if _, err := ulid.ParseStrict(trace); err != nil ||
				res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("Content-Type") != "application/json" {
				t.Fatal("unexpected transition response headers")
			}
			if tc.want == "" {
				assertOpenAPIRequest(t, transitionPath, tc.body)
				var view domain.RequestView
				if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &view) != nil ||
					string(view.ID) != id || view.State != privacy.Verifying || view.Version != 2 || calls != 1 {
					t.Fatal("expected safe transition projection")
				}
				return
			}

			switch tc.name {
			case "CLOSE with evidence", "short evidence id", "version overflow":
				assertOpenAPIRequestRejected(t, transitionPath, tc.body)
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
	assertOpenAPIResponse(t, transitionPath, http.MethodPost, res)
	if res.Code != http.StatusUnauthorized || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("expected rejection without trusted context")
	}

	res = httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/", nil))
	assertOpenAPIResponse(t, transitionPath, http.MethodPost, res)
	if res.Code != http.StatusMethodNotAllowed || res.Header().Get("Allow") != http.MethodPost || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("expected method rejection")
	}
}
