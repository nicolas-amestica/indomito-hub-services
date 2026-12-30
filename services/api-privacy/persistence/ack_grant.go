package persistence

import (
	"context"
	"errors"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// VerifiedAckDecision contiene el enlace aprobado por el autorizador confiable.
type VerifiedAckDecision struct {
	RouteKey                          string
	Resource, Session, Actor, Channel privacy.Ref
	Generation                        uint64
	ExpiresAt                         time.Time
}

// AuthorizeAckGateway compone el contexto Lambda a partir de una decisión ya verificada.
func (d *DynamoDB) AuthorizeAckGateway(ctx context.Context, decision VerifiedAckDecision) (*events.APIGatewayV2HTTPRequestContextAuthorizerDescription, error) {
	ref := privacy.NewCorrelation().ID()
	if err := d.issueAckGatewayGrant(ctx, ref, decision); err != nil {
		return nil, err
	}
	return &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{
		Lambda: map[string]any{"privacyGrantRef": string(ref)},
	}, nil
}

func (d *DynamoDB) issueAckGatewayGrant(ctx context.Context, ref privacy.Ref, decision VerifiedAckDecision) error {
	resource, sessionID, generation, expiresAt := decision.Resource, decision.Session, decision.Generation, decision.ExpiresAt
	if decision.RouteKey != AckRoute || !validOpaqueRef(ref) || !validOpaqueRef(resource) ||
		!validOpaqueRef(sessionID) || !validOpaqueRef(decision.Actor) || decision.Channel == "" || generation == 0 {
		return privacy.Invalid
	}
	reader := deliveryGuardReader{store: d}
	var session ackPostSession
	if err := reader.read(ctx, key("DELIVERY_SESSION", string(sessionID)), &session); err != nil {
		return ackPostDenial(err, privacy.Unauthorized)
	}
	if !session.validIngress(sessionID, decision.Actor, decision.Channel) {
		return privacy.Unauthorized
	}
	if session.Permission != "ACK_DELIVERY" {
		return privacy.Forbidden
	}
	if _, _, _, err := reader.readAckDelivery(ctx, "REQUEST#"+string(resource), resource, session, generation); err != nil {
		if errors.Is(err, privacy.NotFound) {
			return privacy.Unauthorized
		}
		return err
	}
	sample, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return err
	}
	if sample.earliest.Before(session.ValidFrom) || expiresAt.After(session.ExpiresAt) {
		return privacy.Unauthorized
	}
	if _, err := sample.validUntil(expiresAt, privacy.Unauthorized); err != nil {
		return err
	}
	row, err := d.ackPayloadAction(ackGrantKey(ref), ackGatewayGrant{
		RouteKey: AckRoute, Status: "ACTIVE", Resource: resource, Session: sessionID,
		Actor: session.Actor, Channel: session.Channel, SessionVersion: session.Version,
		Generation: generation, ExpiresAt: expiresAt.UTC(),
	})
	if err != nil {
		return err
	}
	return ackGrantWriteError(d.ackWrite(ctx, append(reader.guards, row)))
}

// RevokeAckGatewayGrant is for trusted callers. Conflict means the caller must
// retry. An occupied slot is retained until the Runtime acceptance is confirmed.
func (d *DynamoDB) RevokeAckGatewayGrant(ctx context.Context, ref privacy.Ref) error {
	if !validOpaqueRef(ref) {
		return privacy.Invalid
	}
	primary := ackGrantKey(ref)
	row, err := d.get(ctx, primary)
	if err != nil {
		return err
	}
	var grant ackGatewayGrant
	if !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &grant) || grant.RouteKey != AckRoute {
		return privacy.NotFound
	}
	if row["ackSendSlot"] != nil {
		return privacy.Conflict
	}
	if grant.Status == "REVOKED" {
		return nil
	}
	if grant.Status != "ACTIVE" {
		return privacy.NotFound
	}
	grant.Status = "REVOKED"
	return ackGrantWriteError(d.ackWrite(ctx, []types.TransactWriteItem{{Update: &types.Update{
		TableName: d.table, Key: primary,
		ConditionExpression:       aws.String("#payload = :previous AND attribute_not_exists(ackSendSlot)"),
		UpdateExpression:          aws.String("SET #payload = :revoked"),
		ExpressionAttributeNames:  map[string]string{"#payload": "payload"},
		ExpressionAttributeValues: item{":previous": row["payload"], ":revoked": stringValue(ackJSON(grant))},
	}}}))
}

func ackGrantWriteError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errAckPostCondition), errors.Is(err, errAckWriteConflict):
		return privacy.Conflict
	default:
		return privacy.Unavailable
	}
}
