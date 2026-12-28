package persistence

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	lambdaevents "github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

func TestDynamoDBLocalIntakeHTTP(t *testing.T) {
	testDynamoDBLocalIntakeTransport(t, func(t *testing.T, ctx context.Context, handler http.Handler, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	})
}

func TestDynamoDBLocalIntakeGateway(t *testing.T) {
	testDynamoDBLocalIntakeTransport(t, func(t *testing.T, ctx context.Context, handler http.Handler, key, body string) *httptest.ResponseRecorder {
		const path = "/privacidad/solicitudes"
		handle := requesthttp.NewGatewayHandler(requesthttp.GatewayHandlers{Intake: handler}, nil)
		event := lambdaevents.APIGatewayV2HTTPRequest{
			Version: "2.0", RouteKey: "POST " + path, RawPath: path, Body: body,
			Headers: map[string]string{"content-type": "application/json"},
		}
		if key != "" {
			event.Headers["idempotency-key"] = key
		}
		event.RequestContext.HTTP.Method = http.MethodPost
		event.RequestContext.HTTP.Path = path
		result, err := handle(ctx, event)
		if err != nil || result.IsBase64Encoded {
			t.Error("expected a plain Gateway response")
		}
		response := httptest.NewRecorder()
		for name, value := range result.Headers {
			response.Header().Add(name, value)
		}
		for _, cookie := range result.Cookies {
			response.Header().Add("Set-Cookie", cookie)
		}
		response.WriteHeader(result.StatusCode)
		response.Body.WriteString(result.Body)
		return response
	})
}

func testDynamoDBLocalIntakeTransport(t *testing.T, send intakeTransport) {
	t.Helper()
	t.Run("OpenAPI", func(t *testing.T) { checkIntakeOpenAPI(t, send) })
	t.Run("T3", func(t *testing.T) { checkIntakeMatrix(t, send) })
	t.Run("original-commit", func(t *testing.T) { checkIntakeCommit(t, send) })
}

func checkIntakeCommit(t *testing.T, send intakeTransport) {
	ctx, client, table := localDynamoTable(t)
	store, err := NewDynamoDB(client, table)
	if err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(1800000000000).UTC()
	intake, err := domain.NewIntake(store, func() (time.Time, error) { return now, nil },
		func(privacy.Right, time.Time) domain.DeadlinePolicy {
			return domain.DeadlinePolicy{Version: 1, DueAfter: 48 * time.Hour, AlertAfter: 24 * time.Hour}
		}, make([]byte, 32), func(_ privacy.Ref, code privacy.Code) {
			t.Errorf("unexpected intake incident: %v", code)
		})
	if err != nil {
		t.Fatal(err)
	}
	handler := requesthttp.NewIntakeHandler(intake)
	keyID := ulid.MustNew(ulid.Timestamp(now), nil)
	rawKey := "v1_" + keyID.String()
	keyID[15]++
	rejectedKey := "v1_" + keyID.String()

	post := func(key, body string) *httptest.ResponseRecorder {
		return send(t, ctx, handler, key, body)
	}
	const original = `{"right":"ACCESS","contactChannel":"EMAIL","contactValue":"synthetic@example.test"}`
	first := post(rawKey, original)
	for _, response := range []*httptest.ResponseRecorder{
		first,
		post(rawKey, original),
		post(rawKey, strings.Replace(original, "synthetic", "different", 1)),
		post("legacy-attempt-key", original),
	} {
		if response.Code != http.StatusAccepted || response.Body.String() != `{"status":"RECEIVED"}` ||
			response.Header().Get("Content-Type") != "application/json" ||
			response.Header().Get("Cache-Control") != "no-store" ||
			response.Header().Get("Location") != "" || response.Header().Get("Retry-After") != "" {
			t.Fatal("intake outcomes did not share the same acknowledgment")
		}
	}

	malformed := post(rejectedKey, original+`{}`)
	if malformed.Code != http.StatusBadRequest || strings.Contains(malformed.Body.String(), "example.test") {
		t.Fatal("expected private validation error")
	}
	attempt, err := store.Read(ctx, domain.KeyID(sha256.Sum256([]byte(rejectedKey))), true)
	if err != nil || attempt != nil {
		t.Fatal("invalid HTTP input left an intake attempt")
	}

	row, err := store.get(ctx, attemptKey(domain.KeyID(sha256.Sum256([]byte(rawKey))), "V1"))
	ref := text(row, "requestRef")
	if err != nil || text(row, "status") != "COMMITTED" || ref == "" {
		t.Fatal("valid HTTP submission failed to commit")
	}
	request, err := store.get(ctx, key("REQUEST#"+ref, "CASE"))
	version, _ := request["version"].(*types.AttributeValueMemberN)
	if err != nil || text(request, "state") != "RECEIVED" || version == nil || version.Value != "1" {
		t.Fatal("expected the original case at version one")
	}
	contact, err := store.get(ctx, key("CONTACT#"+ref, "DECLARED"))
	if err != nil || text(contact, "value") != "synthetic@example.test" {
		t.Fatal("missing or overwritten declared contact")
	}
	eventRef, err := store.ReadRequestAuditRef(ctx, privacy.Ref(ref), 1)
	if err != nil {
		t.Fatal("missing audit reference")
	}
	events, err := client.Query(ctx, &dynamodb.QueryInput{
		TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
		ExpressionAttributeValues: item{":pk": stringValue(privacyOutboxPK)},
	})
	if err != nil || len(events.Items) != 1 || text(events.Items[0], "SK") != string(eventRef) {
		t.Fatal("expected exactly one intake event with its audit reference")
	}
	event := text(events.Items[0], "event")
	if strings.Contains(event, "example.test") || !strings.Contains(event, first.Header().Get("X-Correlation-Id")) {
		t.Fatal("expected private contact isolation and original HTTP correlation")
	}
}
