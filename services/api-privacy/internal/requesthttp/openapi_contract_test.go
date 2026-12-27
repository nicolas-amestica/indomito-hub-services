package requesthttp

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-lambda-go/events"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

const (
	intakePath     = "/privacidad/solicitudes"
	readPath       = intakePath + "/{id}"
	transitionPath = readPath + "/transiciones"
	grantPath      = "/privacidad/consentimientos"
	revokePath     = grantPath + "/{id}/revocaciones"
)

type contractObject map[string]any

var loadContract = sync.OnceValues(func() (contractObject, error) {
	data, err := os.ReadFile("../../openapi.fragment.json")
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.UseNumber()
	var doc contractObject
	err = decoder.Decode(&doc)
	return doc, err
})

func (object contractObject) child(key string) contractObject {
	child, _ := object[key].(map[string]any)
	return child
}

func privacyContract(t *testing.T) contractObject {
	t.Helper()
	doc, err := loadContract()
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func TestOpenAPIPrivacyOperations(t *testing.T) {
	doc := privacyContract(t)
	paths := doc.child("paths")
	_, hasServers := doc["servers"]
	if doc["openapi"] != "3.1.0" || hasServers || len(paths) != 5 {
		t.Fatal("unexpected OpenAPI version, server or path count")
	}
	for path, method := range map[string]string{
		intakePath: "post", readPath: "get", transitionPath: "post", grantPath: "post", revokePath: "post",
	} {
		t.Run(method+path, func(t *testing.T) {
			item := paths.child(path)
			op := item.child(method)
			security, ok := op["security"].([]any)
			if len(item) != 1 || !ok {
				t.Fatal("missing operation or explicit security")
			}
			if path == intakePath {
				if len(security) != 0 {
					t.Fatal("intake should accept requests without attestation")
				}
				return
			}
			if len(security) != 1 {
				t.Fatal("expected trusted ingress as the sole security requirement")
			}
			req, _ := security[0].(map[string]any)
			scopes, ok := req["trustedIngress"].([]any)
			if !ok || len(scopes) != 0 || len(req) != 1 ||
				doc.child("components").child("securitySchemes").child("trustedIngress")["scheme"] != "bearer" {
				t.Fatal("unexpected ingress security requirement")
			}
		})
	}
}

func TestReadOpenAPIResponses(t *testing.T) {
	now := time.Unix(0, 0).UTC()
	session := domain.ReadSession{Actor: privacy.NewCorrelation().ID(), ID: privacy.NewCorrelation().ID(), Version: 1, Kind: domain.ReadIndividual}
	id := privacy.NewCorrelation().ID()

	for _, code := range []privacy.Code{"", privacy.Invalid, privacy.Forbidden, privacy.NotFound, privacy.Unavailable, privacy.Unauthorized} {
		t.Run(string(code), func(t *testing.T) {
			called := false
			handler := NewReadHandler(func(_ context.Context, gotID privacy.Ref, gotSession domain.ReadSession) (domain.RequestView, error) {
				called = true
				if gotID != id || gotSession != session {
					t.Fatal("handler changed the target or attested session")
				}
				if code != "" {
					return domain.RequestView{}, code
				}
				return domain.RequestView{ID: id, Right: privacy.Access, State: privacy.Responded, Version: 4,
					ReceivedAt: now, UpdatedAt: now, Decision: domain.Partial}, nil
			})
			ctx := context.Background()
			if code != privacy.Unauthorized {
				ctx = WithReadSession(ctx, session)
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/privacidad/solicitudes/"+string(id), nil)
			req.SetPathValue("id", string(id))
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			assertOpenAPIResponse(t, readPath, http.MethodGet, res)
			want := http.StatusOK
			if code != "" {
				want = code.HTTPStatus()
			}
			if res.Code != want || called != (code != privacy.Unauthorized) {
				t.Fatalf("status = %d, want %d; reader called = %t", res.Code, want, called)
			}
		})
	}
}

func (object contractObject) resolve(doc contractObject) contractObject {
	if ref, ok := object["$ref"].(string); ok {
		object = doc
		for _, segment := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			object = object.child(segment)
		}
	}
	return object
}

func assertOpenAPIRequest(t *testing.T, path, body string) {
	t.Helper()
	doc := privacyContract(t)
	request := doc.child("paths").child(path).child("post").child("requestBody")
	if request["required"] != true {
		t.Fatal("expected a required JSON request body")
	}
	assertContractJSON(t, doc, request.child("content").child("application/json").child("schema"), body)
}

func assertContractJSON(t *testing.T, doc, schema contractObject, body string) any {
	t.Helper()
	var value any
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("invalid JSON fixture: %v", err)
	}
	assertContractValue(t, doc, schema, value)
	return value
}

func assertOpenAPIResponse(t *testing.T, path, method string, res *httptest.ResponseRecorder) {
	t.Helper()
	doc := privacyContract(t)
	op := doc.child("paths").child(path).child(strings.ToLower(method))
	response := op.child("responses").child(strconv.Itoa(res.Code)).resolve(doc)
	if response == nil {
		t.Fatalf("undocumented response: %s %s returned %d", method, path, res.Code)
	}
	for name := range response.child("headers") {
		header := response.child("headers").child(name)
		value := res.Header().Get(name)
		if header["required"] == true && value == "" {
			t.Errorf("missing response header %s", name)
		}
		if value != "" {
			assertContractValue(t, doc, header.child("schema"), value)
		}
	}
	content := response.child("content")
	if content == nil {
		if res.Body.Len() != 0 || res.Header().Get("X-Correlation-Id") != "" {
			t.Fatal("expected empty response without correlation")
		}
		return
	}
	schema := content.child(res.Header().Get("Content-Type")).child("schema")
	body := assertContractJSON(t, doc, schema, res.Body.String())
	if res.Code >= 400 {
		envelope, _ := body.(map[string]any)
		if envelope["traceId"] != res.Header().Get("X-Correlation-Id") || envelope["message"] == "" {
			t.Fatal("invalid error correlation or empty message")
		}
	}
}

func assertContractValue(t *testing.T, doc, schema contractObject, value any) {
	t.Helper()
	if err := validateContractValue(doc, schema, value); err != nil {
		t.Fatal(err)
	}
}

// validateContractValue checks the schema keywords used by the HTTP fixtures.
func validateContractValue(doc, schema contractObject, value any) error {
	schema = schema.resolve(doc)
	if schema == nil {
		return fmt.Errorf("missing schema or unresolved reference")
	}
	if !matchesContractLiteral(schema, value) {
		return fmt.Errorf("value is outside schema enum or differs from its constant")
	}
	if forbidden := schema.child("not"); forbidden != nil && matchesContractLiteral(forbidden, value) {
		return fmt.Errorf("value satisfies a forbidden schema")
	}
	if parts, ok := schema["allOf"].([]any); ok {
		for _, part := range parts {
			if err := validateContractValue(doc, part.(map[string]any), value); err != nil {
				return err
			}
		}
	}
	switch schema["type"] {
	case "object":
		if _, ok := value.(map[string]any); !ok {
			return fmt.Errorf("expected an object")
		}
	case "string":
		str, ok := value.(string)
		if !ok {
			return fmt.Errorf("expected a string")
		}
		length := int64(utf8.RuneCountInString(str))
		for _, bound := range []string{"minLength", "maxLength"} {
			if number, ok := schema[bound].(json.Number); ok {
				limit, err := number.Int64()
				if err != nil || (bound == "minLength" && length < limit) || (bound == "maxLength" && length > limit) {
					return fmt.Errorf("string violates %s", bound)
				}
			}
		}
		if schema["format"] == "email" {
			address, err := mail.ParseAddress(str)
			if err != nil || address.Name != "" || address.Address != str {
				return fmt.Errorf("expected a simple email address")
			}
		}
		if pattern, ok := schema["pattern"].(string); ok {
			if valid, err := regexp.MatchString(pattern, str); err != nil || !valid {
				return fmt.Errorf("string does not match schema pattern %q: %v", pattern, err)
			}
		}
		if schema["format"] == "date-time" {
			if _, err := time.Parse(time.RFC3339Nano, str); err != nil {
				return fmt.Errorf("invalid date-time")
			}
		}
	case "integer":
		number, ok := value.(json.Number)
		if !ok {
			return fmt.Errorf("expected an integer")
		}
		actual, ok := new(big.Rat).SetString(string(number))
		if !ok || !actual.IsInt() {
			return fmt.Errorf("expected an integer")
		}
		minimum, _ := new(big.Int).SetString(string(schema["minimum"].(json.Number)), 10)
		maximum, _ := new(big.Int).SetString(string(schema["maximum"].(json.Number)), 10)
		if actual.Num().Cmp(minimum) < 0 || actual.Num().Cmp(maximum) > 0 {
			return fmt.Errorf("integer outside schema bounds")
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("expected a boolean")
		}
	}
	if fields, ok := value.(map[string]any); ok {
		if condition := schema.child("if"); condition != nil {
			branch := "then"
			for key := range condition.child("properties") {
				if !matchesContractLiteral(condition.child("properties").child(key), fields[key]) {
					branch = "else"
				}
			}
			if err := validateContractValue(doc, schema.child(branch), value); err != nil {
				return err
			}
		}
		properties := schema.child("properties")
		if required, ok := schema["required"].([]any); ok {
			for _, key := range required {
				if _, found := fields[key.(string)]; !found {
					return fmt.Errorf("missing required field %s", key)
				}
			}
		}
		for key, actual := range fields {
			if property := properties.child(key); property != nil {
				if err := validateContractValue(doc, property, actual); err != nil {
					return fmt.Errorf("field %s: %w", key, err)
				}
			} else if schema["additionalProperties"] == false {
				return fmt.Errorf("unexpected field %s", key)
			}
		}
	}
	return nil
}

// matchesContractLiteral evaluates the predicates used by the fragment's conditional schemas.
func matchesContractLiteral(schema contractObject, value any) bool {
	if constant, ok := schema["const"]; ok {
		literal, ok := value.(string)
		return ok && literal == constant
	}
	if values, ok := schema["enum"].([]any); ok {
		literal, ok := value.(string)
		return ok && slices.Contains(values, any(literal))
	}
	if required, ok := schema["required"].([]any); ok {
		fields, _ := value.(map[string]any)
		for _, key := range required {
			if _, present := fields[key.(string)]; !present {
				return false
			}
		}
	}
	return true
}

func TestOpenAPIPrivacyFragmentReferences(t *testing.T) {
	doc := privacyContract(t)
	components := doc.child("components")
	combined := contractObject{
		"paths": doc["paths"],
		"components": map[string]any{
			"schemas": components["schemas"], "securitySchemes": components["securitySchemes"],
		},
	}
	var visit func(any)
	visit = func(value any) {
		switch node := value.(type) {
		case map[string]any:
			for key, child := range node {
				if key == "$ref" {
					ref, ok := child.(string)
					kept := strings.HasPrefix(ref, "#/components/schemas/") || strings.HasPrefix(ref, "#/components/securitySchemes/")
					if !ok || !kept ||
						contractObject(node).resolve(combined) == nil {
						t.Errorf("reference does not survive combination: %v", child)
					}
				}
				visit(child)
			}
		case []any:
			for _, child := range node {
				visit(child)
			}
		}
	}
	visit(map[string]any(doc))
}

func assertOpenAPIRequestRejected(t *testing.T, path, body string) {
	t.Helper()
	doc := privacyContract(t)
	schema := doc.child("paths").child(path).child("post").child("requestBody").
		child("content").child("application/json").child("schema")
	var value any
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		t.Fatal(err)
	}
	if schema.resolve(doc) == nil {
		t.Fatal("missing request schema")
	}
	if err := validateContractValue(doc, schema, value); err == nil {
		t.Fatal("contract accepted rejected request body")
	}
}

func assertOpenAPIParameterRejected(t *testing.T, path, method, name, value string) {
	t.Helper()
	doc := privacyContract(t)
	parameters, _ := doc.child("paths").child(path).child(method)["parameters"].([]any)
	for _, parameter := range parameters {
		item := contractObject(parameter.(map[string]any))
		if item["name"] == name {
			schema := item.child("schema")
			if schema.resolve(doc) == nil {
				t.Fatal("missing parameter schema")
			}
			if err := validateContractValue(doc, schema, value); err == nil {
				t.Fatalf("contract accepted rejected parameter %s", name)
			}
			return
		}
	}
	t.Fatalf("undocumented parameter %s", name)
}

func TestOpenAPITransitionRejectsInvalidPathID(t *testing.T) {
	ref := privacy.NewCorrelation().ID()
	body := `{"type":"BEGIN_VERIFICATION","expectedVersion":1,"evidenceRef":"` + string(ref) + `"}`
	assertOpenAPIRequest(t, transitionPath, body)
	handler := NewGatewayHandler(GatewayHandlers{}, func(context.Context, *events.APIGatewayV2HTTPRequestContextAuthorizerDescription, string, privacy.Ref) (GatewayIdentity, error) {
		t.Fatal("invalid path reached the resolver")
		return GatewayIdentity{}, privacy.Internal
	})
	for _, id := range []string{"invalid", "00000000000000000000000000", "01arz3ndektsv4rrffq69g5fav"} {
		t.Run(id, func(t *testing.T) {
			assertOpenAPIParameterRejected(t, transitionPath, "post", "id", id)
			path := intakePath + "/" + id + "/transiciones"
			event := events.APIGatewayV2HTTPRequest{
				Version: "2.0", RawPath: path, Body: body,
				RequestContext: events.APIGatewayV2HTTPRequestContext{
					HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: http.MethodPost, Path: path},
				},
			}
			response, err := handler(context.Background(), event)
			if err != nil || response.StatusCode != http.StatusNotFound {
				t.Fatalf("invalid ID returned %d, want 404, error = %v", response.StatusCode, err)
			}
			res := httptest.NewRecorder()
			for name, value := range response.Headers {
				res.Header().Set(name, value)
			}
			res.WriteHeader(response.StatusCode)
			_, _ = res.WriteString(response.Body)
			assertOpenAPIResponse(t, transitionPath, http.MethodPost, res)
		})
	}
}

var (
	privacyEmailAtByteLimit   = strings.Repeat("é", 120) + "a@example.test"
	privacyEmailOverByteLimit = "b" + privacyEmailAtByteLimit
)

func TestOpenAPIPrivacyEmailTransportLimit(t *testing.T) {
	doc := privacyContract(t)
	schema := doc.child("components").child("schemas").child("IntakeInput").
		child("properties").child("contactValue")
	limit, ok := schema["x-max-utf8-bytes"].(json.Number)
	if !ok || string(limit) != "254" {
		t.Fatal("expected the documented UTF-8 byte limit of 254")
	}
	if len(privacyEmailAtByteLimit) != 254 || len(privacyEmailOverByteLimit) != 255 {
		t.Fatal("email fixtures must straddle the byte limit")
	}
	for _, address := range []string{privacyEmailAtByteLimit, privacyEmailOverByteLimit} {
		assertOpenAPIRequest(t, intakePath, strings.Replace(validIntakeBody, "synthetic@example.test", address, 1))
	}
}

func TestOpenAPIPrivacyVersionTransportSyntax(t *testing.T) {
	doc := privacyContract(t)
	schemas := doc.child("components").child("schemas")
	for _, tc := range []struct {
		component, field, integer string
	}{
		{"TransitionInput", "expectedVersion", "1"},
		{"GrantConsentInput", "policyVersion", "1"},
		{"GrantConsentInput", "expectedVersion", "0"},
		{"RevokeConsentInput", "expectedVersion", "1"},
	} {
		t.Run(tc.component+"/"+tc.field, func(t *testing.T) {
			schema := schemas.child(tc.component).child("properties").child(tc.field)
			pattern, ok := schema["x-json-number-lexeme-pattern"].(string)
			if !ok {
				t.Fatal("missing JSON number syntax extension")
			}
			lexeme, err := regexp.Compile(pattern)
			if err != nil {
				t.Fatal(err)
			}
			for _, suffix := range []string{"", ".0", "e0"} {
				number := tc.integer + suffix
				assertContractValue(t, doc, schema, json.Number(number))
				if lexeme.MatchString(number) != (suffix == "") {
					t.Errorf("unexpected transport syntax result for %q", number)
				}
			}
			if validateContractValue(doc, schema, json.Number("1.5")) == nil {
				t.Fatal("schema accepted a non-integral number")
			}
		})
	}
}
