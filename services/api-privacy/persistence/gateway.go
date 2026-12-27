package persistence

import (
	"context"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

// NewGatewayHandler wires the privacy handlers to DynamoDB for internal HTTP API
// v2 invocation. The caller must restrict invocation to trusted ingress.
func (d *DynamoDB) NewGatewayHandler(intake *domain.Intake) func(context.Context, events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	handlers := requesthttp.GatewayHandlers{
		Read:          requesthttp.NewReadHandler(d.ReadRequest),
		Transition:    requesthttp.NewTransitionHandler(d.ApplyTransition),
		GrantConsent:  requesthttp.NewGrantConsentHandler(d.GrantConsent),
		RevokeConsent: requesthttp.NewRevokeConsentHandler(d.RevokeConsent),
	}
	if intake != nil {
		handlers.Intake = requesthttp.NewIntakeHandler(intake)
	}
	return requesthttp.NewGatewayHandler(handlers, d.ResolveGateway)
}

// ResolveGateway accepts only the Lambda authorizer's privacyGrantRef.
// Trusted writers maintain PRIVATE_GATEWAY_GRANT#<ref>/CURRENT with status
// ACTIVE, routeKey, resource (empty for consent creation), sessionRef, actor,
// kind, sessionVersion, expiresAt and, for writes, an immutable operationId.
// Writers revoke by removing the row or changing its status. Authorization is
// linearized at the transaction that reads the grant and its READ_SESSION.
func (d *DynamoDB) ResolveGateway(ctx context.Context, authorizer *events.APIGatewayV2HTTPRequestContextAuthorizerDescription, routeKey string, resource privacy.Ref) (requesthttp.GatewayIdentity, error) {
	var identity requesthttp.GatewayIdentity
	if authorizer == nil || authorizer.JWT != nil || authorizer.IAM != nil || len(authorizer.Lambda) != 1 {
		return identity, privacy.Unauthorized
	}
	ref, ok := authorizer.Lambda["privacyGrantRef"].(string)
	if !ok || !validOpaqueRef(privacy.Ref(ref)) {
		return identity, privacy.Unauthorized
	}
	switch routeKey {
	case "GET /privacidad/solicitudes/{id}", "POST /privacidad/solicitudes/{id}/transiciones",
		"POST /privacidad/consentimientos/{id}/revocaciones":
		if !validOpaqueRef(resource) {
			return identity, privacy.Unauthorized
		}
	case "POST /privacidad/consentimientos":
		if resource != "" {
			return identity, privacy.Unauthorized
		}
	default:
		return identity, privacy.Unauthorized
	}

	grantKey := key("PRIVATE_GATEWAY_GRANT#"+ref, "CURRENT")
	// The first read discovers the session key. Only the transaction below can
	// authorize access, and it must confirm the same session binding.
	locator, err := d.get(ctx, grantKey)
	if err != nil {
		return identity, err
	}
	sessionRef := privacy.Ref(text(locator, "sessionRef"))
	if !validOpaqueRef(sessionRef) {
		return identity, privacy.Unauthorized
	}
	rows, sample, err := d.timedSnapshot(ctx, grantKey, key("READ_SESSION#"+string(sessionRef), "CURRENT"))
	if err != nil {
		return identity, err
	}
	grant, credential := rows[0], rows[1]
	target, ok := grant["resource"].(*types.AttributeValueMemberS)
	if !ok || target.Value != string(resource) || text(grant, "status") != "ACTIVE" ||
		text(grant, "routeKey") != routeKey || text(grant, "sessionRef") != string(sessionRef) {
		return identity, privacy.Unauthorized
	}
	session := domain.ReadSession{
		ID: sessionRef, Actor: privacy.Ref(text(grant, "actor")),
		Kind: domain.ReadSessionKind(text(grant, "kind")), Version: unsigned(grant, "sessionVersion"),
	}
	if session.CheckIdentity() != nil || text(credential, "actor") != string(session.Actor) ||
		text(credential, "kind") != string(session.Kind) || unsigned(credential, "version") != session.Version {
		return identity, privacy.Unauthorized
	}
	for _, row := range rows {
		if _, err := sample.validUntil(readTime(row, "expiresAt"), privacy.Unauthorized); err != nil {
			return identity, err
		}
	}

	operation := privacy.Ref(text(grant, "operationId"))
	switch routeKey {
	case "GET /privacidad/solicitudes/{id}":
		if session.Kind != domain.ReadOperator && session.Kind != domain.ReadIndividual {
			return identity, privacy.Unauthorized
		}
		return requesthttp.GatewayIdentity{Session: session}, nil
	case "POST /privacidad/solicitudes/{id}/transiciones":
		if session.Kind != domain.ReadOperator || !validOpaqueRef(operation) {
			return identity, privacy.Unauthorized
		}
		return requesthttp.GatewayIdentity{Session: session, Operator: session.Actor, OperationID: operation}, nil
	default:
		if session.Kind != domain.ReadIndividual || !validOpaqueRef(operation) {
			return identity, privacy.Unauthorized
		}
		return requesthttp.GatewayIdentity{Session: session, OperationID: operation}, nil
	}
}
