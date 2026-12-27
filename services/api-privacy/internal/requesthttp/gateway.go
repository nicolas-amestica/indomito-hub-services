package requesthttp

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/aws/aws-lambda-go/events"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

// GatewayHandlers contains the HTTP handlers for the five privacy operations.
type GatewayHandlers struct {
	Intake, Read, Transition, GrantConsent, RevokeConsent http.Handler
}

// GatewayIdentity contains credentials attested by trusted ingress.
type GatewayIdentity struct {
	Session               domain.ReadSession
	Operator, OperationID privacy.Ref
}

// GatewayResolver verifies trusted ingress for the given route key and resource.
// It must reject unverified credentials and reuse the operation ID on write retries.
type GatewayResolver func(ctx context.Context, authorizer *events.APIGatewayV2HTTPRequestContextAuthorizerDescription, routeKey string, id privacy.Ref) (GatewayIdentity, error)

type gatewayAccess uint8

const (
	gatewayPublic gatewayAccess = iota
	gatewayRead
	gatewayTransition
	gatewayConsent
)

type gatewayRoute struct {
	method, prefix, suffix string
	hasID                  bool
	access                 gatewayAccess
	handler                http.Handler
}

// NewGatewayHandler adapts HTTP API v2 events to the privacy HTTP handlers.
func NewGatewayHandler(handlers GatewayHandlers, resolve GatewayResolver) func(context.Context, events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	const requests = "/privacidad/solicitudes"
	const consents = "/privacidad/consentimientos"
	routes := []gatewayRoute{
		{http.MethodPost, requests, "", false, gatewayPublic, handlers.Intake},
		{http.MethodGet, requests, "", true, gatewayRead, handlers.Read},
		{http.MethodPost, requests, "/transiciones", true, gatewayTransition, handlers.Transition},
		{http.MethodPost, consents, "", false, gatewayConsent, handlers.GrantConsent},
		{http.MethodPost, consents, "/revocaciones", true, gatewayConsent, handlers.RevokeConsent},
	}
	return func(ctx context.Context, event events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
		res := httptest.NewRecorder()
		res.Header().Set("Cache-Control", "no-store")
		serveGateway(ctx, event, routes, resolve, res)
		result := res.Result()
		headers := make(map[string]string, len(result.Header))
		for name, values := range result.Header {
			headers[name] = strings.Join(values, ",")
		}
		return events.APIGatewayV2HTTPResponse{StatusCode: result.StatusCode, Headers: headers, Body: res.Body.String()}, nil
	}
}

func serveGateway(ctx context.Context, event events.APIGatewayV2HTTPRequest, routes []gatewayRoute, resolve GatewayResolver, w http.ResponseWriter) {
	fail := func(code privacy.Code) {
		_ = privacy.WriteError(w, privacy.NewCorrelation(), code, 0)
	}
	if event.Version != "2.0" || event.RequestContext.HTTP.Path == "" || event.RequestContext.HTTP.Path != event.RawPath {
		if event.RequestContext.HTTP.Method == http.MethodGet {
			fail(privacy.Invalid)
			return
		}
		fail(privacy.Malformed)
		return
	}

	for _, route := range routes {
		id, matches := route.match(event.RawPath)
		if !matches {
			continue
		}
		if event.RequestContext.HTTP.Method != route.method {
			w.Header().Set("Allow", route.method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		key := route.method + " " + route.prefix
		if route.hasID {
			key += "/{id}" + route.suffix
		}
		if (event.RouteKey != "" && event.RouteKey != key) ||
			(event.RequestContext.RouteKey != "" && event.RequestContext.RouteKey != key) {
			fail(privacy.NotFound)
			return
		}
		if route.method == http.MethodGet && event.Body != "" {
			fail(privacy.Invalid)
			return
		}

		if route.access != gatewayPublic && resolve == nil {
			fail(privacy.Unauthorized)
			return
		}
		if route.hasID && !validGatewayRef(id) {
			if route.method == http.MethodGet {
				fail(privacy.Invalid)
			} else {
				fail(privacy.NotFound)
			}
			return
		}
		if (route.hasID && event.PathParameters != nil && event.PathParameters["id"] != string(id)) ||
			(!route.hasID && len(event.PathParameters) != 0) {
			fail(privacy.NotFound)
			return
		}
		if route.access != gatewayPublic {
			authorizer := event.RequestContext.Authorizer
			if !hasPrivacyIngress(authorizer) {
				fail(privacy.Unauthorized)
				return
			}
			identity, err := resolve(ctx, authorizer, key, id)
			switch {
			case err != nil:
				fail(privacy.Unauthorized)
				return
			case route.access == gatewayTransition && validGatewayRef(identity.Operator) && validGatewayRef(identity.OperationID):
				ctx = WithTransitionAttempt(ctx, identity.Operator, identity.OperationID)
			case route.access == gatewayRead && identity.Session.CheckIdentity() == nil:
				ctx = WithReadSession(ctx, identity.Session)
			case route.access == gatewayConsent && identity.Session.CheckIdentity() == nil && validGatewayRef(identity.OperationID):
				ctx = WithConsentAttempt(ctx, identity.Session, identity.OperationID)
			default:
				fail(privacy.Unauthorized)
				return
			}
		}

		if route.handler == nil {
			fail(privacy.Internal)
			return
		}
		body, code := gatewayBody(event)
		if code != "" {
			fail(code)
			return
		}
		req, err := http.NewRequestWithContext(ctx, route.method, event.RawPath, strings.NewReader(body))
		if err != nil {
			fail(privacy.Malformed)
			return
		}
		if route.hasID {
			req.SetPathValue("id", string(id))
		}
		for name, value := range event.Headers {
			switch strings.ToLower(name) {
			case "content-type", "idempotency-key":
				req.Header.Add(name, value)
			}
		}
		route.handler.ServeHTTP(w, req)
		return
	}
	fail(privacy.NotFound)
}

func hasPrivacyIngress(authorizer *events.APIGatewayV2HTTPRequestContextAuthorizerDescription) bool {
	if authorizer == nil || len(authorizer.Lambda) == 0 {
		return false
	}
	// Los campos administrativos de IAM no acreditan una sesión de privacidad.
	// El resolvedor valida el contexto restante según su propio contrato.
	for _, field := range [...]string{"userId", "email", "rut", "profileCode"} {
		if _, present := authorizer.Lambda[field]; present {
			return false
		}
	}
	return true
}

func (route gatewayRoute) match(path string) (privacy.Ref, bool) {
	if !route.hasID {
		return "", path == route.prefix
	}
	id, ok := strings.CutPrefix(path, route.prefix+"/")
	if !ok {
		return "", false
	}
	id, ok = strings.CutSuffix(id, route.suffix)
	return privacy.Ref(id), ok && id != "" && !strings.Contains(id, "/")
}

func validGatewayRef(ref privacy.Ref) bool {
	id, err := ulid.ParseStrict(string(ref))
	return err == nil && id != (ulid.ULID{}) && id.String() == string(ref)
}

func gatewayBody(event events.APIGatewayV2HTTPRequest) (string, privacy.Code) {
	if !event.IsBase64Encoded {
		if len(event.Body) > maxJSONBodyBytes {
			return "", privacy.TooLarge
		}
		return event.Body, ""
	}
	if len(event.Body) > base64.StdEncoding.EncodedLen(maxJSONBodyBytes) {
		return "", privacy.TooLarge
	}
	if strings.ContainsAny(event.Body, "\r\n") {
		return "", privacy.Malformed
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(event.Body)
	if err != nil {
		return "", privacy.Malformed
	}
	if len(decoded) > maxJSONBodyBytes {
		return "", privacy.TooLarge
	}
	return string(decoded), ""
}
