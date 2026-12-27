package persistence

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

type gatewaySnapshotClient struct {
	readSnapshotClient
	locate func(item) item
}

func (c *gatewaySnapshotClient) GetItem(_ context.Context, input *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{Item: c.locate(input.Key)}, nil
}

func TestGatewayGrantHTTP(t *testing.T) {
	rows := make(map[[2]string]item)
	index := func(row item) [2]string { return [2]string{text(row, "PK"), text(row, "SK")} }
	client := &gatewaySnapshotClient{
		locate: func(primary item) item { return rows[index(primary)] },
	}
	client.read = func(_ context.Context, input *dynamodb.TransactGetItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
		output := &dynamodb.TransactGetItemsOutput{}
		for _, get := range input.TransactItems {
			output.Responses = append(output.Responses, types.ItemResponse{Item: rows[index(get.Get.Key)]})
		}
		return output, nil
	}
	checkGatewayGrantHTTP(t, context.Background(), client, "synthetic", func(row item) {
		rows[index(row)] = maps.Clone(row)
	})
}

func TestDynamoDBLocalGatewayGrantHTTP(t *testing.T) {
	ctx, client, table := localDynamoTable(t)
	checkGatewayGrantHTTP(t, ctx, client, table, func(row item) {
		t.Helper()
		if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: row}); err != nil {
			t.Fatal(err)
		}
	})
}

func gatewayGrantRow(ref, session, actor, resource privacy.Ref, kind, route string, expires time.Time) item {
	row := key("PRIVATE_GATEWAY_GRANT#"+string(ref), "CURRENT")
	row["actor"], row["sessionRef"], row["resource"] = stringValue(string(actor)), stringValue(string(session)), stringValue(string(resource))
	row["kind"], row["routeKey"], row["status"] = stringValue(kind), stringValue(route), stringValue("ACTIVE")
	row["sessionVersion"], row["expiresAt"] = number(1), timestamp(expires)
	return row
}

func gatewayGrantEvent(method, path, route string, ref privacy.Ref) events.APIGatewayV2HTTPRequest {
	return events.APIGatewayV2HTTPRequest{
		Version: "2.0", RawPath: path, RouteKey: route,
		RequestContext: events.APIGatewayV2HTTPRequestContext{
			RouteKey: route,
			HTTP:     events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: method, Path: path},
			Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{
				Lambda: map[string]any{"privacyGrantRef": string(ref)},
			},
		},
	}
}

func checkGatewayGrantHTTP(t *testing.T, ctx context.Context, client DynamoClient, table string, put func(item)) {
	t.Helper()
	now := time.Date(2040, 1, 2, 3, 4, 5, 0, time.UTC)
	store, err := NewDynamoDBWithTransitionTime(client, table, func(context.Context) (time.Time, time.Time, error) {
		return now, now.Add(10 * time.Millisecond), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	id, actor, session, grant, other := ref(), ref(), ref(), ref(), ref()
	const route = "GET /privacidad/solicitudes/{id}"
	path := "/privacidad/solicitudes/" + string(id)
	grantRow := gatewayGrantRow(grant, session, actor, id, "OPERATOR", route, now.Add(time.Hour))
	credential := key("READ_SESSION#"+string(session), "CURRENT")
	credential["actor"], credential["kind"], credential["version"] = stringValue(string(actor)), stringValue("OPERATOR"), number(1)
	credential["expiresAt"] = timestamp(now.Add(time.Hour))
	permission := key("ACTOR#"+string(actor), "READ_PERMISSION")
	permission["kind"], permission["version"], permission["expiresAt"] = credential["kind"], credential["version"], credential["expiresAt"]
	put(permission)
	row := key("REQUEST#"+string(id), "CASE")
	row["assignedTo"], row["right"], row["state"], row["version"] = stringValue(string(actor)), stringValue("ACCESS"), stringValue("RECEIVED"), number(1)
	row["receivedAt"], row["updatedAt"] = timestamp(now), timestamp(now)
	put(row)
	handle := store.NewGatewayHandler(nil)

	for _, tc := range []struct {
		name, field string
		value       types.AttributeValue
		session     bool
	}{
		{name: "valid"},
		{name: "expired grant", field: "expiresAt", value: timestamp(now.Add(10 * time.Millisecond))},
		{name: "revoked grant", field: "status", value: stringValue("REVOKED")},
		{name: "cross route", field: "routeKey", value: stringValue("POST /privacidad/solicitudes/{id}/transiciones")},
		{name: "cross resource", field: "resource", value: stringValue(string(other))},
		{name: "other actor", field: "actor", value: stringValue(string(other)), session: true},
		{name: "changed kind", field: "kind", value: stringValue("INDIVIDUAL"), session: true},
		{name: "changed version", field: "version", value: number(2), session: true},
		{name: "expired session", field: "expiresAt", value: timestamp(now), session: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, s := maps.Clone(grantRow), maps.Clone(credential)
			want := http.StatusOK
			if tc.field != "" {
				target := g
				if tc.session {
					target = s
				}
				target[tc.field] = tc.value
				want = http.StatusUnauthorized
			}
			put(g)
			put(s)
			event := gatewayGrantEvent(http.MethodGet, path, route, grant)
			response, err := handle(ctx, event)
			if err != nil || response.StatusCode != want || response.Headers["Cache-Control"] != "no-store" {
				t.Fatalf("status = %d, want %d, error = %v", response.StatusCode, want, err)
			}
			if want == http.StatusUnauthorized && (!strings.Contains(response.Body, "UNAUTHORIZED") ||
				strings.Contains(response.Body, string(grant)) || strings.Contains(response.Body, string(id))) {
				t.Fatal("unexpected authorization error envelope")
			}
		})
	}

	t.Run("stable write operation", func(t *testing.T) {
		const writeRoute = "POST /privacidad/solicitudes/{id}/transiciones"
		writeGrant, operation := ref(), ref()
		row := gatewayGrantRow(writeGrant, session, actor, id, "OPERATOR", writeRoute, now.Add(time.Hour))
		row["operationId"] = stringValue(string(operation))
		put(row)
		put(credential)
		calls := 0
		handler := requesthttp.NewTransitionHandler(func(_ context.Context, target, operator, op privacy.Ref, _ domain.TransitionInput, _ privacy.Correlation) (domain.RequestView, error) {
			t.Helper()
			calls++
			if target != id || operator != actor || op != operation {
				t.Fatal("write credentials differ from the persisted grant")
			}
			return domain.RequestView{ID: id, Right: privacy.Access, State: privacy.Verifying, Version: 2, ReceivedAt: now, UpdatedAt: now}, nil
		})
		write := requesthttp.NewGatewayHandler(requesthttp.GatewayHandlers{Transition: handler}, store.ResolveGateway)
		event := gatewayGrantEvent(http.MethodPost, path+"/transiciones", writeRoute, writeGrant)
		event.Headers = map[string]string{"Content-Type": "application/json", "operationId": string(other)}
		event.Body = `{"type":"BEGIN_VERIFICATION","expectedVersion":1,"evidenceRef":"` + string(other) + `"}`
		check := func(event events.APIGatewayV2HTTPRequest, want int) {
			t.Helper()
			response, err := write(ctx, event)
			if err != nil || response.StatusCode != want {
				t.Fatalf("status = %d, want %d, error = %v", response.StatusCode, want, err)
			}
		}
		check(event, http.StatusOK)
		check(event, http.StatusOK)
		check(gatewayGrantEvent(http.MethodGet, path, route, writeGrant), http.StatusUnauthorized)
		delete(row, "operationId")
		put(row)
		check(event, http.StatusUnauthorized)
		if calls != 2 {
			t.Fatalf("got %d calls, want 2", calls)
		}
	})

	put(grantRow)
	put(credential)
	for _, tc := range []struct {
		name   string
		change func(*events.APIGatewayV2HTTPRequest)
	}{
		{"header spoof", func(e *events.APIGatewayV2HTTPRequest) {
			e.Headers = map[string]string{"privacyGrantRef": string(grant)}
			e.RequestContext.Authorizer = nil
		}},
		{"extra claim", func(e *events.APIGatewayV2HTTPRequest) {
			e.RequestContext.Authorizer.Lambda["actor"] = string(actor)
		}},
		{"jwt alongside grant", func(e *events.APIGatewayV2HTTPRequest) {
			e.RequestContext.Authorizer.JWT = &events.APIGatewayV2HTTPRequestContextAuthorizerJWTDescription{}
		}},
		{"unknown grant", func(e *events.APIGatewayV2HTTPRequest) {
			e.RequestContext.Authorizer.Lambda["privacyGrantRef"] = string(other)
		}},
		{"invalid grant", func(e *events.APIGatewayV2HTTPRequest) {
			e.RequestContext.Authorizer.Lambda["privacyGrantRef"] = 123
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := gatewayGrantEvent(http.MethodGet, path, route, grant)
			tc.change(&event)
			response, err := handle(ctx, event)
			if err != nil || response.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, error = %v", response.StatusCode, err)
			}
		})
	}
}
