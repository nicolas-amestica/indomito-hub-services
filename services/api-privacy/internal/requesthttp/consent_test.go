package requesthttp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

func TestConsentHTTPContract(t *testing.T) {
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	session := domain.ReadSession{Actor: ref(), ID: ref(), Version: 1, Kind: domain.ReadIndividual}
	op, id := ref(), ref()
	grantInput := domain.GrantConsentInput{SubjectRef: ref(), Purpose: privacy.OptionalPhoto, PolicyVersion: 1}
	revokeInput := domain.RevokeConsentInput{ExpectedVersion: 1}
	for _, grant := range []bool{true, false} {
		name := "revoke"
		body := `{"expectedVersion":1}`
		version := uint64(2)
		if grant {
			name, version = "grant", 1
			body = fmt.Sprintf(`{"subjectRef":%q,"purpose":%q,"policyVersion":1,"expectedVersion":0}`, grantInput.SubjectRef, grantInput.Purpose)
		}
		t.Run(name, func(t *testing.T) {
			ctx := WithConsentAttempt(context.Background(), session, op)
			type testCase struct {
				name, method, media, body string
				ctx                       context.Context
				applyErr                  error
				status                    int
				code                      privacy.Code
				calls                     int
			}
			cases := []testCase{
				{"success", "POST", "application/json; charset=UTF-8", body, ctx, nil, 200, "", 1},
				{"method", "GET", "application/json", body, ctx, nil, 405, "", 0},
				{"missing attempt", "POST", "application/json", body, context.Background(), nil, 401, privacy.Unauthorized, 0},
				{"missing operation", "POST", "application/json", body, WithConsentAttempt(context.Background(), session, ""), nil, 401, privacy.Unauthorized, 0},
				{"missing session", "POST", "application/json", body, WithConsentAttempt(context.Background(), domain.ReadSession{}, op), nil, 401, privacy.Unauthorized, 0},
				{"media", "POST", "text/plain", body, ctx, nil, 415, privacy.UnsupportedMedia, 0},
				{"size", "POST", "application/json", body + strings.Repeat(" ", maxJSONBodyBytes), ctx, nil, 413, privacy.TooLarge, 0},
				{"malformed", "POST", "application/json", "{", ctx, nil, 400, privacy.Malformed, 0},
				{"body operation", "POST", "application/json", strings.TrimSuffix(body, "}") + `,"operationID":"untrusted"}`, ctx, nil, 400, privacy.Invalid, 0},
				{"wrapped conflict", "POST", "application/json", body, ctx, fmt.Errorf("private-value: %w", privacy.Conflict), 409, privacy.Conflict, 1},
				{"untyped failure", "POST", "application/json", body, ctx, errors.New("private-value"), 500, privacy.Internal, 1},
			}
			for _, suffix := range []string{".0", "e0"} {
				expectedVersion := `"expectedVersion":1`
				if grant {
					expectedVersion = `"expectedVersion":0`
					cases = append(cases, testCase{
						name: "policy version with " + suffix, method: "POST", media: "application/json",
						body: strings.Replace(body, `"policyVersion":1`, `"policyVersion":1`+suffix, 1),
						ctx:  ctx, status: 400, code: privacy.Invalid,
					})
				}
				cases = append(cases, testCase{
					name: "expected version with " + suffix, method: "POST", media: "application/json",
					body: strings.Replace(body, expectedVersion, expectedVersion+suffix, 1),
					ctx:  ctx, status: 400, code: privacy.Invalid,
				})
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					calls := 0
					var correlation privacy.Correlation
					apply := func(gotSession domain.ReadSession, gotOp privacy.Ref, trace privacy.Correlation) (domain.ConsentView, error) {
						t.Helper()
						calls++
						correlation = trace
						if gotSession != session || gotOp != op || trace.ID() == "" {
							t.Fatal("handler did not pass the attested attempt")
						}
						return domain.ConsentView{ID: id, Active: grant, Version: version, Purpose: grantInput.Purpose,
							PolicyVersion: 1, UpdatedAt: time.Unix(0, 0).UTC()}, tc.applyErr
					}
					var handler http.Handler
					if grant {
						handler = NewGrantConsentHandler(func(_ context.Context, s domain.ReadSession, op privacy.Ref, input domain.GrantConsentInput, trace privacy.Correlation) (domain.ConsentView, error) {
							if input != grantInput {
								t.Fatal("unexpected grant input")
							}
							return apply(s, op, trace)
						})
					} else {
						handler = NewRevokeConsentHandler(func(_ context.Context, s domain.ReadSession, op, target privacy.Ref, input domain.RevokeConsentInput, trace privacy.Correlation) (domain.ConsentView, error) {
							if target != id || input != revokeInput {
								t.Fatal("unexpected revocation target or input")
							}
							return apply(s, op, trace)
						})
					}
					req := httptest.NewRequestWithContext(tc.ctx, tc.method, "/?operationID=untrusted", strings.NewReader(tc.body))
					req.SetPathValue("id", string(id))
					req.Header.Set("Content-Type", tc.media)
					req.Header.Set("Idempotency-Key", "untrusted")
					req.Header.Set("X-Correlation-Id", "untrusted")
					res := httptest.NewRecorder()
					handler.ServeHTTP(res, req)
					path := revokePath
					if grant {
						path = grantPath
					}
					assertOpenAPIResponse(t, path, http.MethodPost, res)
					if calls != tc.calls || res.Code != tc.status || res.Header().Get("Cache-Control") != "no-store" {
						t.Fatalf("response status %d, apply calls %d", res.Code, calls)
					}
					if tc.status == http.StatusMethodNotAllowed {
						if res.Header().Get("Allow") != http.MethodPost || res.Body.Len() != 0 {
							t.Fatal("unexpected method testCase")
						}
						return
					}
					trace := res.Header().Get("X-Correlation-Id")
					if res.Header().Get("Content-Type") != "application/json" || trace == "" || trace == "untrusted" ||
						(calls > 0 && trace != string(correlation.ID())) {
						t.Fatal("unexpected response headers")
					}
					if tc.code != "" {
						if !strings.Contains(res.Body.String(), fmt.Sprintf(`"code":%q`, tc.code)) ||
							!strings.Contains(res.Body.String(), fmt.Sprintf(`"traceId":%q`, trace)) ||
							strings.Contains(res.Body.String(), "private-value") {
							t.Fatal("unexpected error envelope")
						}
						return
					}
					assertOpenAPIRequest(t, path, tc.body)
					want := fmt.Sprintf(`{"id":%q,"purpose":%q,"policyVersion":1,"version":%d,"active":%t,"updatedAt":"1970-01-01T00:00:00Z"}`, id, grantInput.Purpose, version, grant)
					if res.Body.String() != want {
						t.Fatal("unexpected consent projection")
					}
				})
			}
		})
	}
}
