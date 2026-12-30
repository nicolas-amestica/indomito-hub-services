package persistence

import (
	"context"
	"crypto/sha256"
	"net/http"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

// AckRoute is the exact private API Gateway route key.
const AckRoute = "POST /v1/privacidad/solicitudes/{id}/entrega/acuses"

// The trusted writer stores this JSON as payload in
// ACK_GATEWAY_GRANT#<privacyGrantRef>/CURRENT.
type ackGatewayGrant struct {
	RouteKey, Status                  string
	Resource, Session, Actor, Channel privacy.Ref
	SessionVersion, Generation        uint64
	ExpiresAt                         time.Time
}

// AckInvocationRef derives the canonical attestation key from the Runtime API ID.
func AckInvocationRef(runtimeID string) privacy.Ref {
	if !ackruntime.ValidInvocationID(runtimeID) {
		return ""
	}
	hash := sha256.Sum256([]byte("privacy/ack/runtime/v1:" + runtimeID))
	return privacy.Ref(ulid.ULID(hash[:16]).String())
}

func ackGrantKey(ref privacy.Ref) item {
	return key("ACK_GATEWAY_GRANT#"+string(ref), "CURRENT")
}

func readAckGrant(ctx context.Context, reader *deliveryGuardReader, ref, resource privacy.Ref, runtimeID string) (ackGatewayGrant, error) {
	var grant ackGatewayGrant
	if !validOpaqueRef(ref) || !validOpaqueRef(resource) || AckInvocationRef(runtimeID) == "" {
		return grant, privacy.Unauthorized
	}
	if err := reader.read(ctx, ackGrantKey(ref), &grant); err != nil {
		return grant, ackPostDenial(err, privacy.Unauthorized)
	}
	if grant.RouteKey != AckRoute || grant.Status != "ACTIVE" ||
		grant.Resource != resource || !validOpaqueRef(grant.Session) || !validOpaqueRef(grant.Actor) ||
		grant.Channel == "" || grant.SessionVersion == 0 || grant.Generation == 0 || grant.ExpiresAt.IsZero() {
		return grant, privacy.Unauthorized
	}
	return grant, nil
}

// ResolveAckGateway accepts only the reference supplied by the trusted Lambda
// authorizer. Trusted writers provision canonical grant payloads. The runtime
// invocation attestation is written with the acquisition transaction.
// The reservation and send transactions fence the resolved grant and session.
func (d *DynamoDB) ResolveAckGateway(ctx context.Context, runtimeID string, event events.APIGatewayV2HTTPRequest) (requesthttp.AckIngress, error) {
	var ingress requesthttp.AckIngress
	auth := event.RequestContext.Authorizer
	if event.Version != "2.0" || event.RouteKey != AckRoute || event.RequestContext.RouteKey != AckRoute ||
		event.RequestContext.HTTP.Method != http.MethodPost || auth == nil || auth.JWT != nil || auth.IAM != nil || len(auth.Lambda) != 1 {
		return ingress, privacy.Unauthorized
	}
	ref, ok := auth.Lambda["privacyGrantRef"].(string)
	if !ok {
		return ingress, privacy.Unauthorized
	}
	reader := deliveryGuardReader{store: d}
	grant, err := readAckGrant(ctx, &reader, privacy.Ref(ref), privacy.Ref(event.PathParameters["id"]), runtimeID)
	if err != nil {
		return ingress, err
	}
	var session ackPostSession
	if err := reader.read(ctx, key("DELIVERY_SESSION", string(grant.Session)), &session); err != nil {
		return ingress, ackPostDenial(err, privacy.Unauthorized)
	}
	if !session.validIngress(grant.Session, grant.Actor, grant.Channel) || session.Version != grant.SessionVersion {
		return ingress, privacy.Unauthorized
	}
	sample, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return ingress, err
	}
	if _, err := sample.validUntil(grant.ExpiresAt, privacy.Unauthorized); err != nil {
		if err != privacy.Unauthorized {
			return ingress, err
		}
		return ingress, reader.expiredAckGrant(ctx, grant, session, sample)
	}
	if _, err := sample.validUntil(session.ExpiresAt, privacy.TokenExpired); err != nil {
		return ingress, err
	}
	if sample.earliest.Before(session.ValidFrom) {
		return ingress, privacy.Unauthorized
	}
	if session.Permission != "ACK_DELIVERY" {
		return ingress, privacy.Forbidden
	}
	return requesthttp.AckIngress{
		Grant: privacy.Ref(ref), GrantSnapshot: ackGrantSnapshot(reader.guards[0].ConditionCheck), Session: grant.Session, Actor: grant.Actor, Channel: grant.Channel,
		Invocation: AckInvocationRef(runtimeID), Generation: grant.Generation,
	}, nil
}

func ackGrantSnapshot(guard *types.ConditionCheck) string {
	return ackPostHash([]byte(text(guard.ExpressionAttributeValues, ":read")))
}

// expiredAckGrant solo clasifica como 404 una autoridad vencida cuyo enlace
// con el grant y la sesión todavía puede verificarse.
func (reader *deliveryGuardReader) expiredAckGrant(ctx context.Context, grant ackGatewayGrant, session ackPostSession, sample transitionTimeSample) error {
	if _, err := sample.validUntil(session.ExpiresAt, privacy.TokenExpired); err != nil ||
		sample.earliest.Before(session.ValidFrom) || session.Permission != "ACK_DELIVERY" {
		return privacy.Unauthorized
	}
	pk := "REQUEST#" + string(grant.Resource)
	identity, _, delivery, err := reader.readAckDelivery(ctx, pk, grant.Resource, session, grant.Generation)
	if err != nil {
		return privacy.Unauthorized
	}
	from, until, err := reader.authority(ctx, pk, delivery, identity)
	if err == nil && !from.IsZero() && !sample.earliest.Before(from) && until.After(from) {
		if _, err := sample.validUntil(until, privacy.NotFound); err == privacy.NotFound {
			return err
		}
	}
	return privacy.Unauthorized
}
