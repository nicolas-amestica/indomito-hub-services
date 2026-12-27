package requesthttp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

func TestGatewayOpenAPI(t *testing.T) {
	ctx := context.Background()
	id, actor, operation := privacy.NewCorrelation().ID(), privacy.NewCorrelation().ID(), privacy.NewCorrelation().ID()
	session := domain.ReadSession{Actor: actor, ID: id, Version: 1, Kind: domain.ReadIndividual}
	authorizer := &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{
		Lambda: map[string]any{"fixture": "synthetic verified ingress"},
	}
	now := time.Unix(0, 0).UTC()
	view := domain.RequestView{ID: id, Right: privacy.Access, State: privacy.Received, Version: 1, ReceivedAt: now, UpdatedAt: now}
	consent := domain.ConsentView{ID: id, Active: true, Version: 1, Purpose: privacy.OptionalPhoto, PolicyVersion: 1, UpdatedAt: now}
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
	handlers := GatewayHandlers{
		Intake: NewIntakeHandler(intake),
		Read: NewReadHandler(func(_ context.Context, target privacy.Ref, got domain.ReadSession) (domain.RequestView, error) {
			calls++
			if target != id || got != session {
				t.Fatal("incorrect read credentials or target")
			}
			return view, nil
		}),
		Transition: NewTransitionHandler(func(_ context.Context, target, operator, op privacy.Ref, _ domain.TransitionInput, _ privacy.Correlation) (domain.RequestView, error) {
			calls++
			if target != id || operator != actor || op != operation {
				t.Fatal("incorrect transition credentials or target")
			}
			return view, nil
		}),
		GrantConsent: NewGrantConsentHandler(func(_ context.Context, got domain.ReadSession, op privacy.Ref, input domain.GrantConsentInput, _ privacy.Correlation) (domain.ConsentView, error) {
			calls++
			if got != session || op != operation || input.SubjectRef != id {
				t.Fatal("incorrect grant credentials or subject")
			}
			return consent, nil
		}),
		RevokeConsent: NewRevokeConsentHandler(func(_ context.Context, got domain.ReadSession, op, target privacy.Ref, _ domain.RevokeConsentInput, _ privacy.Correlation) (domain.ConsentView, error) {
			calls++
			if got != session || op != operation || target != id {
				t.Fatal("incorrect revocation credentials or target")
			}
			revoked := consent
			revoked.Active, revoked.Version = false, 2
			return revoked, nil
		}),
	}
	for _, tc := range []struct {
		path, method, body string
		status             int
	}{
		{intakePath, http.MethodPost, validIntakeBody, 202},
		{readPath, http.MethodGet, "", 200},
		{transitionPath, http.MethodPost, fmt.Sprintf(`{"type":"BEGIN_VERIFICATION","expectedVersion":1,"evidenceRef":%q}`, id), 200},
		{grantPath, http.MethodPost, fmt.Sprintf(`{"subjectRef":%q,"purpose":"OPTIONAL_PHOTO","policyVersion":1,"expectedVersion":0}`, id), 200},
		{revokePath, http.MethodPost, `{"expectedVersion":1}`, 200},
	} {
		t.Run(tc.path, func(t *testing.T) {
			event := gatewayTestEvent(tc.method, tc.path, id, tc.body)
			event.RequestContext.Authorizer = authorizer
			if tc.body != "" {
				assertOpenAPIRequest(t, tc.path, tc.body)
				body := tc.body
				if tc.path == intakePath {
					body += strings.Repeat(" ", maxJSONBodyBytes-len(body))
				}
				event.Body = base64.StdEncoding.EncodeToString([]byte(body))
				event.IsBase64Encoded = true
			}
			resolved := 0
			resolver := func(_ context.Context, got *events.APIGatewayV2HTTPRequestContextAuthorizerDescription, key string, target privacy.Ref) (GatewayIdentity, error) {
				resolved++
				if got != authorizer || key != event.RouteKey || string(target) != event.PathParameters["id"] {
					t.Fatal("incorrect resolver inputs")
				}
				return GatewayIdentity{Session: session, Operator: actor, OperationID: operation}, nil
			}
			before := calls
			checkGatewayResponse(t, NewGatewayHandler(handlers, resolver), ctx, event, tc.path, tc.method, tc.status)
			wantResolved := 1
			if tc.path == intakePath {
				wantResolved = 0
			}
			if calls != before+1 || resolved != wantResolved {
				t.Fatal("unexpected handler or resolver call count")
			}

			if tc.path != intakePath {
				event.Headers["Authorization"] = "Bearer synthetic"
				event.Headers["X-Operation-Id"] = string(operation)
				event.RawQueryString = "actor=" + string(actor)
				// Even preexisting HTTP context attestations must not bypass the resolver.
				spoofed := WithConsentAttempt(WithTransitionAttempt(WithReadSession(ctx, session), actor, operation), session, operation)
				for _, denied := range []struct {
					name       string
					authorizer *events.APIGatewayV2HTTPRequestContextAuthorizerDescription
				}{
					{"missing authorizer", nil},
					{"JWT only", &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{
						JWT: &events.APIGatewayV2HTTPRequestContextAuthorizerJWTDescription{Claims: map[string]string{"sub": "synthetic"}},
					}},
					{"empty Lambda", &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{}}},
					{"administrative username", &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{
						Lambda: map[string]any{"userId": "synthetic-username"},
					}},
					{"administrative context with extra fields", &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{
						Lambda: map[string]any{
							"userId": actor, "email": "synthetic@example.invalid", "rut": "synthetic",
							"profileCode": "synthetic-admin", "operationId": operation,
						},
					}},
				} {
					t.Run(denied.name, func(t *testing.T) {
						event := event
						event.RequestContext.Authorizer = denied.authorizer
						permissive := func(context.Context, *events.APIGatewayV2HTTPRequestContextAuthorizerDescription, string, privacy.Ref) (GatewayIdentity, error) {
							resolved++
							return GatewayIdentity{Session: session, Operator: actor, OperationID: operation}, nil
						}
						checkGatewayResponse(t, NewGatewayHandler(handlers, permissive), spoofed, event, tc.path, tc.method, 401)
					})
				}
				if resolved != wantResolved {
					t.Fatal("denied ingress reached the resolver")
				}
				event.RequestContext.Authorizer = &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{
					Lambda: map[string]any{"actor": actor, "operationId": operation},
				}
				checkGatewayResponse(t, NewGatewayHandler(handlers, nil), spoofed, event, tc.path, tc.method, 401)
				reject := func(context.Context, *events.APIGatewayV2HTTPRequestContextAuthorizerDescription, string, privacy.Ref) (GatewayIdentity, error) {
					return GatewayIdentity{Session: session, Operator: actor, OperationID: operation}, errors.New("synthetic denied credential")
				}
				checkGatewayResponse(t, NewGatewayHandler(handlers, reject), spoofed, event, tc.path, tc.method, 401)
				empty := func(context.Context, *events.APIGatewayV2HTTPRequestContextAuthorizerDescription, string, privacy.Ref) (GatewayIdentity, error) {
					return GatewayIdentity{}, nil
				}
				checkGatewayResponse(t, NewGatewayHandler(handlers, empty), spoofed, event, tc.path, tc.method, 401)
				if calls != before+1 {
					t.Fatal("denied event reached a handler")
				}
			}
		})
	}
}

func TestGatewayRejectsInvalidTransport(t *testing.T) {
	id := privacy.NewCorrelation().ID()
	for _, tc := range []struct {
		name, path, method string
		edit               func(*events.APIGatewayV2HTTPRequest)
		want               int
	}{
		{"wrong method", intakePath, http.MethodPost, func(e *events.APIGatewayV2HTTPRequest) { e.RequestContext.HTTP.Method = http.MethodPut }, 405},
		{"unknown path", "", http.MethodPost, func(e *events.APIGatewayV2HTTPRequest) {
			e.RawPath = "/privacidad/otro"
			e.RequestContext.HTTP.Path = e.RawPath
		}, 404},
		{"wrong context route key", readPath, http.MethodGet, func(e *events.APIGatewayV2HTTPRequest) {
			e.RequestContext.RouteKey = "POST " + grantPath
		}, 404},
		{"wrong top-level route key", readPath, http.MethodGet, func(e *events.APIGatewayV2HTTPRequest) {
			e.RouteKey = "POST " + grantPath
		}, 404},
		{"conflicting path id", readPath, http.MethodGet, func(e *events.APIGatewayV2HTTPRequest) { e.PathParameters["id"] = "synthetic" }, 404},
		{"unsupported read event version", readPath, http.MethodGet, func(e *events.APIGatewayV2HTTPRequest) { e.Version = "1.0" }, 400},
		{"missing read event path", readPath, http.MethodGet, func(e *events.APIGatewayV2HTTPRequest) { e.RequestContext.HTTP.Path = "" }, 400},
		{"conflicting read event path", readPath, http.MethodGet, func(e *events.APIGatewayV2HTTPRequest) { e.RequestContext.HTTP.Path = intakePath }, 400},
		{"invalid read id", readPath, http.MethodGet, func(e *events.APIGatewayV2HTTPRequest) {
			e.RawPath = intakePath + "/synthetic"
			e.RequestContext.HTTP.Path = e.RawPath
		}, 400},
		{"invalid transition id", transitionPath, http.MethodPost, func(e *events.APIGatewayV2HTTPRequest) {
			e.RawPath = intakePath + "/synthetic/transiciones"
			e.RequestContext.HTTP.Path = e.RawPath
		}, 404},
		{"plain GET body", readPath, http.MethodGet, func(e *events.APIGatewayV2HTTPRequest) {
			e.Body = "{}"
			e.RequestContext.Authorizer = &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{
				Lambda: map[string]any{"fixture": "synthetic verified ingress"},
			}
		}, 400},
		{"base64 GET body", readPath, http.MethodGet, func(e *events.APIGatewayV2HTTPRequest) {
			e.Body, e.IsBase64Encoded = base64.StdEncoding.EncodeToString([]byte("{}")), true
		}, 400},
		{"invalid base64", intakePath, http.MethodPost, func(e *events.APIGatewayV2HTTPRequest) { e.Body, e.IsBase64Encoded = "synthetic!", true }, 400},
		{"oversized plain body", intakePath, http.MethodPost, func(e *events.APIGatewayV2HTTPRequest) { e.Body = strings.Repeat(" ", maxJSONBodyBytes+1) }, 413},
		{"oversized decoded body", intakePath, http.MethodPost, func(e *events.APIGatewayV2HTTPRequest) {
			e.Body, e.IsBase64Encoded = base64.StdEncoding.EncodeToString([]byte(strings.Repeat(" ", maxJSONBodyBytes+1))), true
		}, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			if path == "" {
				path = intakePath
			}
			event := gatewayTestEvent(tc.method, path, id, "")
			tc.edit(&event)
			unexpected := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("invalid event reached a handler")
			})
			resolver := func(context.Context, *events.APIGatewayV2HTTPRequestContextAuthorizerDescription, string, privacy.Ref) (GatewayIdentity, error) {
				t.Fatal("invalid event reached the resolver")
				return GatewayIdentity{}, nil
			}
			handle := NewGatewayHandler(GatewayHandlers{Intake: unexpected, Read: unexpected, Transition: unexpected}, resolver)
			checkGatewayResponse(t, handle, context.Background(), event, tc.path, tc.method, tc.want)
		})
	}
}

func gatewayTestEvent(method, path string, id privacy.Ref, body string) events.APIGatewayV2HTTPRequest {
	event := events.APIGatewayV2HTTPRequest{
		Version:  "2.0",
		RouteKey: method + " " + path,
		RawPath:  strings.Replace(path, "{id}", string(id), 1),
		Body:     body,
		Headers:  map[string]string{"content-type": "application/json", "idempotency-key": "legacy-attempt-key"},
	}
	event.RequestContext.HTTP.Method = method
	event.RequestContext.HTTP.Path = event.RawPath
	event.RequestContext.RouteKey = event.RouteKey
	if strings.Contains(path, "{id}") {
		event.PathParameters = map[string]string{"id": string(id)}
	}
	return event
}

func checkGatewayResponse(t *testing.T, handle func(context.Context, events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error), ctx context.Context, event events.APIGatewayV2HTTPRequest, path, method string, want int) {
	t.Helper()
	response, err := handle(ctx, event)
	if err != nil || response.StatusCode != want || response.IsBase64Encoded {
		t.Fatalf("Gateway status = %d, error = %v, want %d with a plain response", response.StatusCode, err, want)
	}
	rec := httptest.NewRecorder()
	for header, value := range response.Headers {
		rec.Header().Set(header, value)
	}
	rec.WriteHeader(response.StatusCode)
	rec.Body.WriteString(response.Body)
	if rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body, "synthetic") {
		t.Fatal("unsafe Gateway response")
	}
	if method == http.MethodGet && want == http.StatusBadRequest {
		var envelope struct {
			Code privacy.Code `json:"code"`
		}
		if err := json.Unmarshal([]byte(response.Body), &envelope); err != nil || envelope.Code != privacy.Invalid {
			t.Fatalf("expected %s, got code %q and decode error %v", privacy.Invalid, envelope.Code, err)
		}
	}
	if path != "" {
		assertOpenAPIResponse(t, path, method, rec)
	}
}
