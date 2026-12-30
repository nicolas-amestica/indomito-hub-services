package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/dynamolocal"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/persistence"
)

type ackRuntimeTestClient struct {
	*dynamodb.Client
	mode                       string
	now                        time.Time
	revoke                     func(context.Context) error
	permitWrites, permitProofs int
	permitHeaders              map[string]bool
}

func (c *ackRuntimeTestClient) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	var permit, accept bool
	for _, action := range in.TransactItems {
		if action.Put == nil {
			continue
		}
		sk, _ := action.Put.Item["SK"].(*types.AttributeValueMemberS)
		if sk != nil {
			permit = permit || strings.HasPrefix(sk.Value, "DELIVERY_ACK_PERMIT#")
			accept = accept || strings.HasPrefix(sk.Value, "DELIVERY_ACK_ACCEPT#")
		}
	}
	if permit {
		c.permitWrites++
		if c.permitWrites > 1 {
			for _, reread := range c.permitHeaders {
				if !reread {
					panic("permit retried before rereading both headers")
				}
			}
		}
		if c.permitWrites == 1 && strings.HasPrefix(c.mode, "permit-conflict") {
			if c.mode == "permit-conflict-revoked" && c.revoke(ctx) != nil {
				panic("synthetic revocation failed")
			}
			c.permitHeaders = make(map[string]bool)
			for _, action := range in.TransactItems {
				if action.Update != nil && aws.ToString(action.Update.UpdateExpression) == "SET ackSendSlot = :slot" {
					c.permitHeaders[ackTestKey(action.Update.Key)] = false
				}
			}
			return nil, &types.TransactionCanceledException{CancellationReasons: []types.CancellationReason{{Code: aws.String("TransactionConflict")}}}
		}
	}
	if accept && (c.mode == "cas-error" || c.mode == "cas-absent") {
		return nil, errors.New("synthetic rejected acceptance")
	}
	out, err := c.Client.TransactWriteItems(ctx, in, options...)
	if err == nil {
		if permit && c.mode == "revocation-pending" {
			if err := c.revoke(ctx); err != nil {
				panic("synthetic revocation failed")
			}
		}
		if permit && c.mode == "expiry" {
			c.now = c.now.Add(2 * time.Hour)
		}
		if permit && strings.HasPrefix(c.mode, "permit-lost") {
			return nil, errors.New("synthetic lost permit response")
		}
		if accept && (c.mode == "cas-lost" || c.mode == "cas-inconsistent" || c.mode == "cas-inaccessible") {
			return nil, errors.New("synthetic lost acceptance")
		}
	}
	return out, err
}

func ackTestKey(key map[string]types.AttributeValue) string {
	return key["PK"].(*types.AttributeValueMemberS).Value + "\x00" + key["SK"].(*types.AttributeValueMemberS).Value
}

func (c *ackRuntimeTestClient) TransactGetItems(ctx context.Context, in *dynamodb.TransactGetItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
	out, err := c.Client.TransactGetItems(ctx, in, options...)
	if err != nil || c.permitWrites == 0 || !strings.HasPrefix(c.mode, "permit-lost") || len(in.TransactItems) != 4 {
		return out, err
	}
	c.permitProofs++
	switch c.mode {
	case "permit-lost-control":
		delete(out.Responses[0].Item, "payload")
	case "permit-lost-receipt":
		delete(out.Responses[1].Item, "payload")
	case "permit-lost-session":
		delete(out.Responses[2].Item, "ackSendSlot")
	case "permit-lost-authority":
		out.Responses[3].Item["ackSendSlot"] = &types.AttributeValueMemberS{Value: "synthetic mismatched slot"}
	}
	return out, nil
}

func (c *ackRuntimeTestClient) GetItem(ctx context.Context, in *dynamodb.GetItemInput, options ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	sk, _ := in.Key["SK"].(*types.AttributeValueMemberS)
	if sk != nil && strings.HasPrefix(sk.Value, "DELIVERY_ACK_ACCEPT#") {
		switch c.mode {
		case "cas-inaccessible":
			return nil, errors.New("synthetic unavailable acceptance")
		case "cas-inconsistent":
			return &dynamodb.GetItemOutput{Item: map[string]types.AttributeValue{
				"payload": &types.AttributeValueMemberS{Value: "synthetic mismatched acceptance"},
			}}, nil
		}
	}
	out, err := c.Client.GetItem(ctx, in, options...)
	if err == nil && aws.ToBool(in.ConsistentRead) && c.permitHeaders != nil {
		name := ackTestKey(in.Key)
		if _, tracksHeader := c.permitHeaders[name]; tracksHeader {
			c.permitHeaders[name] = true
		}
	}
	return out, err
}

func TestDynamoAckBootstrapChild(t *testing.T) {
	mode := os.Getenv("IH_ACK_TEST_SCENARIO")
	if mode == "" {
		return
	}
	raw, err := dynamolocal.NewClient(os.Getenv("DYNAMODB_LOCAL_ENDPOINT"))
	if err != nil {
		t.Fatal(err)
	}
	at, err := time.Parse(time.RFC3339Nano, os.Getenv("IH_ACK_TEST_TIME"))
	if err != nil {
		t.Fatal(err)
	}
	var ingress requesthttp.AckIngress
	if err := json.Unmarshal([]byte(os.Getenv("IH_ACK_TEST_INGRESS")), &ingress); err != nil {
		t.Fatal(err)
	}
	client := &ackRuntimeTestClient{Client: raw, mode: mode, now: at}
	table := os.Getenv("IH_ACK_TEST_TABLE")
	var beforeTransport func(context.Context) error
	// Resolver, reserva, adquisición, relectura bajo el control y planificación
	// preceden la muestra del commit. El salto cae justo en el vencimiento.
	expirySample := map[string]int{
		"gateway-expiry-resolution":           1,
		"gateway-authority-expiry-resolution": 1,
		"gateway-authority-expiry-reserve":    2,
		"gateway-authority-expiry-acquire":    3,
		"gateway-authority-expiry-reread":     4,
		"gateway-authority-expiry-commit":     6,
		"gateway-expiry-acquire":              3,
		"gateway-expiry-commit":               6,
	}[mode]
	var samples int
	store, err := persistence.NewDynamoDBWithTransitionTime(client, table, func(ctx context.Context) (time.Time, time.Time, error) {
		if beforeTransport != nil {
			hook := beforeTransport
			beforeTransport = nil
			if err := hook(ctx); err != nil {
				return time.Time{}, time.Time{}, err
			}
		}
		samples++
		if expirySample != 0 && samples == expirySample {
			client.now = at.Add(time.Minute)
		}
		return client.now, client.now, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var revocation struct {
		Request, Delivery, ID privacy.Ref
		Version               uint64
	}
	if err := json.Unmarshal([]byte(os.Getenv("IH_ACK_TEST_REVOCATION")), &revocation); err != nil {
		t.Fatal(err)
	}
	client.revoke = func(ctx context.Context) error {
		return store.RevokeAckDeliveryAuthority(ctx, revocation.Request, revocation.Delivery, revocation.Version, revocation.ID)
	}
	var futureAuthority map[string]types.AttributeValue
	if mode == "future-authority" {
		var values map[string]string
		if err := json.Unmarshal([]byte(os.Getenv("IH_ACK_TEST_FUTURE_AUTHORITY")), &values); err != nil {
			t.Fatal(err)
		}
		futureAuthority = make(map[string]types.AttributeValue, len(values))
		for name, value := range values {
			futureAuthority[name] = &types.AttributeValueMemberS{Value: value}
		}
	}
	prepare := newAckPreparation(store, func(context.Context, string, events.APIGatewayV2HTTPRequest) (requesthttp.AckIngress, error) {
		return ingress, nil
	}, 3*time.Second)
	if strings.HasPrefix(mode, "gateway-") {
		prepare = newPrivateAckPreparation(store, 3*time.Second)
	}
	status := run(os.Getenv("AWS_LAMBDA_RUNTIME_API"), func(ctx context.Context, inv invocation) (preparedResponse, error) {
		response, err := prepare(ctx, inv)
		if err == nil && mode == "revoked" {
			for range 2 {
				if client.revoke(ctx) != nil {
					return preparedResponse{}, errAckOutputOccupied
				}
			}
		}
		if err == nil && futureAuthority != nil {
			if _, err := raw.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: futureAuthority}); err != nil {
				return preparedResponse{}, errAckOutputOccupied
			}
		}
		if err == nil && strings.HasSuffix(mode, "-before-permit") {
			if mode == "gateway-revoked-before-permit" {
				if err := store.RevokeAckGatewayGrant(ctx, ingress.Grant); err != nil {
					return preparedResponse{}, errAckOutputOccupied
				}
			} else {
				client.now = ackTestShift(client.now, mode)
			}
		}
		if err == nil && (strings.HasSuffix(mode, "-after-permit") || mode == "gateway-revoke-last-window") {
			authorize := response.authorize
			response.authorize = func(ctx context.Context, inv ackruntime.Invocation, hash [sha256.Size]byte) (authorizedResponse, error) {
				output, err := authorize(ctx, inv, hash)
				if err == nil && output.Substitute != nil {
					switch mode {
					case "gateway-revoke-last-window":
						// The final clock sample is after the old grant reread and before POST.
						beforeTransport = func(ctx context.Context) error {
							if !errors.Is(store.RevokeAckGatewayGrant(ctx, ingress.Grant), privacy.Conflict) {
								return errAckOutputOccupied
							}
							return nil
						}
						return output, nil
					case "gateway-expiry-after-permit", "gateway-authority-expiry-after-permit":
						client.now = at.Add(time.Minute)
						return output, nil
					}
					client.now = ackTestShift(client.now, mode)
				}
				return output, err
			}
		}
		return response, err
	})
	if client.permitWrites > 0 {
		switch {
		case strings.HasPrefix(mode, "permit-lost"):
			if client.permitWrites != 1 || client.permitProofs != 1 {
				os.Exit(2)
			}
		case strings.HasPrefix(mode, "permit-conflict"):
			wantWrites := 2
			if mode == "permit-conflict-revoked" {
				wantWrites = 1
			}
			if client.permitWrites != wantWrites || len(client.permitHeaders) != 2 {
				os.Exit(2)
			}
			for _, reread := range client.permitHeaders {
				if !reread {
					os.Exit(2)
				}
			}
		}
	}
	os.Exit(status)
}

func ackTestShift(now time.Time, mode string) time.Time {
	switch {
	case strings.HasPrefix(mode, "before-start"), strings.HasPrefix(mode, "before-authority"):
		return now.Add(-2 * time.Hour)
	case strings.HasPrefix(mode, "rollback"):
		return now.Add(-time.Second)
	default:
		return now.Add(2 * time.Hour)
	}
}

func TestAckBootstrapCanonicalErrors(t *testing.T) {
	for _, code := range []privacy.Code{privacy.Unauthorized, privacy.TokenExpired, privacy.NotFound, privacy.Conflict, privacy.Unavailable} {
		t.Run(string(code), func(t *testing.T) {
			prepared, err := ackHTTPError(code)
			if err != nil {
				t.Fatal(err)
			}
			var envelope struct {
				StatusCode int
				Headers    map[string]string
				Body       string
			}
			if err := json.Unmarshal(prepared.envelope, &envelope); err != nil {
				t.Fatal(err)
			}
			var body struct {
				Code    privacy.Code
				TraceID privacy.Ref
				Details map[string]any
			}
			if err := json.Unmarshal([]byte(envelope.Body), &body); err != nil {
				t.Fatal(err)
			}
			if envelope.StatusCode != code.HTTPStatus() || body.Code != code ||
				!requesthttp.ValidAckRef(body.TraceID) || string(body.TraceID) != envelope.Headers["X-Correlation-Id"] ||
				envelope.Headers["Cache-Control"] != "no-store" || envelope.Headers["Content-Type"] != "application/json" ||
				len(envelope.Headers) != 3 || body.Details == nil || len(body.Details) != 0 {
				t.Fatal("el sobre del error difiere del contrato HTTP")
			}
		})
	}
}

func TestPrivateAckPreparationRejectsUntrustedIdentity(t *testing.T) {
	prepare := newPrivateAckPreparation(&persistence.DynamoDB{}, time.Second)
	event := []byte(`{"version":"2.0","routeKey":"POST /v1/privacidad/solicitudes/{id}/entrega/acuses","requestContext":{"routeKey":"POST /v1/privacidad/solicitudes/{id}/entrega/acuses","http":{"method":"POST"}},"headers":{"privacyGrantRef":"synthetic","Authorization":"Bearer synthetic"},"body":"synthetic"}`)
	result, err := prepare(context.Background(), invocation{id: "synthetic", event: event})
	if err != nil {
		t.Fatal(err)
	}
	var response events.APIGatewayV2HTTPResponse
	var body struct {
		Code    privacy.Code
		TraceID privacy.Ref
		Details map[string]any
	}
	if json.Unmarshal(result.envelope, &response) != nil || json.Unmarshal([]byte(response.Body), &body) != nil ||
		response.StatusCode != http.StatusUnauthorized || body.Code != privacy.Unauthorized ||
		response.Headers["Cache-Control"] != "no-store" || response.Headers["Content-Type"] != "application/json" ||
		!requesthttp.ValidAckRef(body.TraceID) || response.Headers["X-Correlation-Id"] != string(body.TraceID) ||
		body.Details == nil || len(body.Details) != 0 || strings.Contains(response.Body, "synthetic") {
		t.Fatal("untrusted identity did not produce the canonical authorization error")
	}
}
