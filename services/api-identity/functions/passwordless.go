package functions

import (
	"context"
	"encoding/json"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

const passwordlessChallenge = "passkey-login"

func startPasswordless(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	origin := ""
	if wantsRefresh(a, req) {
		origin = refreshOrigin(a, req)
		if origin == "" {
			return refreshForbidden()
		}
	}
	wa, err := a.webAuthn()
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la verificación")
	}
	options, session, err := wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la verificación")
	}
	raw, err := json.Marshal(session)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la verificación")
	}
	id, err := newChallengeID()
	if err == nil {
		err = put(ctx, a, mfaChallenge{PK: challengePK(id), SK: "MFA", Kind: passwordlessChallenge, RefreshOrigin: origin, Session: string(raw), ExpiresAt: time.Now().Add(passkeyCeremony).Unix()})
	}
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la verificación")
	}
	return response(200, map[string]any{"challengeId": id, "options": options})
}

func finishPasswordless(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest, id string, ch mfaChallenge, assertion json.RawMessage) (events.APIGatewayV2HTTPResponse, error) {
	reject := func() (events.APIGatewayV2HTTPResponse, error) {
		return fail(401, "INVALID_PASSKEY", "No fue posible verificar la llave de acceso")
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(assertion)
	if err != nil {
		return reject()
	}
	if wantsRefresh(a, req) && (ch.RefreshOrigin != refreshOrigin(a, req) || ch.RefreshOrigin != parsed.Response.CollectedClientData.Origin) {
		return refreshForbidden()
	}
	var session webauthn.SessionData
	if json.Unmarshal([]byte(ch.Session), &session) != nil || session.UserVerification != protocol.VerificationRequired {
		return reject()
	}
	// Un solo intento por ceremonia, incluso con dos solicitudes concurrentes.
	_, err = a.DDB.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &a.Table, Key: map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: challengePK(id)}, "sk": &types.AttributeValueMemberS{Value: "MFA"}}, ConditionExpression: aws.String("kind = :kind AND expiresAt > :now"), ExpressionAttributeValues: map[string]types.AttributeValue{":kind": &types.AttributeValueMemberS{Value: passwordlessChallenge}, ":now": numberValue(time.Now().Unix())}})
	if err != nil {
		return reject()
	}
	wa, err := a.webAuthn()
	if err != nil {
		return reject()
	}
	var account domain.User
	lookup := func(_ []byte, handle []byte) (webauthn.User, error) {
		if len(handle) == 0 || len(handle) > 64 || get(ctx, a, "USER#"+string(handle), "IDENTITY", &account) != nil || !account.Active || isLocked(account, time.Now()) {
			return nil, errChallengeInvalid
		}
		keys, err := loadPasskeys(ctx, a, account.ID)
		if err != nil {
			return nil, err
		}
		return newWAUser(account, keys)
	}
	_, credential, err := wa.ValidatePasskeyLogin(lookup, session, parsed)
	if err != nil || credential.Authenticator.CloneWarning {
		return reject()
	}
	recordPasskeyUse(ctx, a, account.ID, credential)
	clearAuthFailures(ctx, a, account.ID)
	return openIdentitySession(ctx, a, req, account, nil, passkeySK(credential.ID))
}
