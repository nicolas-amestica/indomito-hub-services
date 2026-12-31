package functions

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

const (
	maxPasskeysPerUser = 10
	maxPasskeyNameLen  = 40
	defaultPasskeyName = "Llave de acceso"
	passkeyCeremony    = 5 * time.Minute
)

// storedPasskey es una llave de acceso persistida. Solo contiene la clave pública: no hay secreto que proteger.
type storedPasskey struct {
	PK         string `dynamodbav:"pk"`
	SK         string `dynamodbav:"sk"`
	Credential string `dynamodbav:"credential"`
	Name       string `dynamodbav:"name"`
	CreatedAt  string `dynamodbav:"createdAt"`
	LastUsedAt string `dynamodbav:"lastUsedAt,omitempty"`
}

// passkeyView es lo que se muestra al usuario de cada llave.
type passkeyView struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	CreatedAt  string `json:"createdAt"`
	LastUsedAt string `json:"lastUsedAt,omitempty"`
}

func passkeyPK(userID string) string { return "PASSKEYS#" + userID }
func passkeySK(credentialID []byte) string {
	return "CRED#" + base64.RawURLEncoding.EncodeToString(credentialID)
}

func (p storedPasskey) id() string { return strings.TrimPrefix(p.SK, "CRED#") }

func (p storedPasskey) view() passkeyView {
	return passkeyView{ID: p.id(), Name: p.Name, CreatedAt: p.CreatedAt, LastUsedAt: p.LastUsedAt}
}

func (p storedPasskey) credential() (webauthn.Credential, error) {
	var c webauthn.Credential
	if err := json.Unmarshal([]byte(p.Credential), &c); err != nil {
		return webauthn.Credential{}, fmt.Errorf("leer llave de acceso: %w", err)
	}
	return c, nil
}

// waUser adapta una cuenta a lo que pide la librería WebAuthn.
type waUser struct {
	id          []byte
	name        string
	displayName string
	credentials []webauthn.Credential
}

func (u waUser) WebAuthnID() []byte                         { return u.id }
func (u waUser) WebAuthnName() string                       { return u.name }
func (u waUser) WebAuthnDisplayName() string                { return u.displayName }
func (u waUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

func newWAUser(u domain.User, stored []storedPasskey) (waUser, error) {
	creds := make([]webauthn.Credential, 0, len(stored))
	for _, p := range stored {
		c, err := p.credential()
		if err != nil {
			return waUser{}, err
		}
		creds = append(creds, c)
	}
	display := strings.TrimSpace(u.Name)
	if display == "" {
		display = u.Email
	}
	return waUser{id: []byte(u.ID), name: u.Email, displayName: display, credentials: creds}, nil
}

// webAuthn construye el cliente de la librería una sola vez. Las llaves quedan atadas al dominio configurado.
func (a *App) webAuthn() (*webauthn.WebAuthn, error) {
	a.webAuthnOnce.Do(func() {
		if a.PasskeyRPID == "" || len(a.PasskeyOrigins) == 0 {
			a.webAuthnInitErr = errors.New("llaves de acceso no configuradas")
			return
		}
		name := a.PasskeyRPName
		if name == "" {
			name = "Indómito Hub"
		}
		a.webAuthnClient, a.webAuthnInitErr = webauthn.New(&webauthn.Config{
			RPID:          a.PasskeyRPID,
			RPDisplayName: name,
			RPOrigins:     a.PasskeyOrigins,
			Timeouts: webauthn.TimeoutsConfig{
				Login:        webauthn.TimeoutConfig{Timeout: passkeyCeremony, TimeoutUVD: passkeyCeremony},
				Registration: webauthn.TimeoutConfig{Timeout: passkeyCeremony, TimeoutUVD: passkeyCeremony},
			},
		})
	})
	return a.webAuthnClient, a.webAuthnInitErr
}

func loadPasskeys(ctx context.Context, a *App, userID string) ([]storedPasskey, error) {
	items, err := a.DDB.Query(ctx, &dynamodb.QueryInput{
		TableName:                 &a.Table,
		KeyConditionExpression:    aws.String("pk = :pk AND begins_with(sk, :prefix)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: passkeyPK(userID)}, ":prefix": &types.AttributeValueMemberS{Value: "CRED#"}},
		ConsistentRead:            aws.Bool(true),
	})
	if err != nil {
		return nil, err
	}
	var out []storedPasskey
	if err = attributevalue.UnmarshalListOfMaps(items.Items, &out); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func adjustPasskeyCount(ctx context.Context, a *App, userID string, delta int) {
	_, err := a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &a.Table,
		Key:                       userKey(userID),
		UpdateExpression:          aws.String("ADD passkeyCount :d"),
		ConditionExpression:       aws.String("attribute_exists(pk)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":d": numberValue(int64(delta))},
	})
	if err != nil {
		log.Printf("passkey event=count_update_failed userId=%s", userID)
	}
}

// reconcilePasskeyCount corrige el contador si se desincronizó de las llaves reales (por ejemplo, tras un
// fallo entre guardar la llave y actualizar el contador).
func reconcilePasskeyCount(ctx context.Context, a *App, u domain.User, actual int) {
	if u.PasskeyCount == actual {
		return
	}
	update := "SET passkeyCount = :n"
	values := map[string]types.AttributeValue{":n": numberValue(int64(actual))}
	if actual == 0 {
		update, values = "REMOVE passkeyCount", nil
	}
	_, _ = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: &a.Table, Key: userKey(u.ID), UpdateExpression: aws.String(update),
		ConditionExpression:       aws.String("attribute_exists(pk)"),
		ExpressionAttributeValues: values,
	})
}

// verifyAccountPassword exige la clave actual para operaciones sensibles. Una falla cuenta para el bloqueo.
func verifyAccountPassword(ctx context.Context, a *App, u domain.User, password string) (ok bool, locked bool) {
	if len(password) == 0 || len(password) > 128 || !verifyPassword(u.PasswordHash, password) {
		return false, registerAuthFailure(ctx, a, u.ID)
	}
	return true, false
}

// listPasskeys devuelve las llaves de la cuenta.
func listPasskeys(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	u, ok := authenticatedAccount(ctx, a, req)
	if !ok {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	stored, err := loadPasskeys(ctx, a, u.ID)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible cargar las llaves de acceso")
	}
	reconcilePasskeyCount(ctx, a, u, len(stored))
	views := make([]passkeyView, 0, len(stored))
	for _, p := range stored {
		views = append(views, p.view())
	}
	return response(200, map[string]any{"passkeys": views})
}

// startPasskeyRegistration inicia el registro de una llave nueva. Pide la clave actual: con solo un JWT robado
// no se debería poder dejar una llave propia como acceso permanente.
func startPasskeyRegistration(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	u, ok := authenticatedAccount(ctx, a, req)
	if !ok {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	var in struct {
		Password string `json:"password"`
	}
	if json.Unmarshal([]byte(req.Body), &in) != nil || in.Password == "" {
		return fail(400, "VALIDATION_ERROR", "Ingresa tu clave")
	}
	if isLocked(u, time.Now()) {
		return tooManyAttempts()
	}
	if valid, locked := verifyAccountPassword(ctx, a, u, in.Password); !valid {
		if locked {
			return tooManyAttempts()
		}
		return fail(400, "INVALID_PASSWORD", "La clave no es correcta")
	}
	wa, err := a.webAuthn()
	if err != nil {
		log.Printf("passkey event=not_configured userId=%s", u.ID)
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar el registro")
	}
	stored, err := loadPasskeys(ctx, a, u.ID)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar el registro")
	}
	if len(stored) >= maxPasskeysPerUser {
		return fail(400, "PASSKEY_LIMIT", "Alcanzaste el máximo de llaves de acceso")
	}
	user, err := newWAUser(u, stored)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar el registro")
	}
	exclusions := make([]protocol.CredentialDescriptor, 0, len(user.credentials))
	for _, c := range user.credentials {
		exclusions = append(exclusions, c.Descriptor())
	}
	creation, session, err := wa.BeginRegistration(user,
		webauthn.WithExclusions(exclusions),
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			UserVerification: protocol.VerificationRequired,
		}),
		// Aplicar al final para conservar residentKey y requireResidentKey.
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired),
		webauthn.WithConveyancePreference(protocol.PreferNoAttestation),
	)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar el registro")
	}
	raw, err := json.Marshal(session)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar el registro")
	}
	id, err := createPasskeyRegisterChallenge(ctx, a, u.ID, string(raw))
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar el registro")
	}
	return response(200, map[string]any{"registrationId": id, "options": creation})
}

func cleanPasskeyName(name string) string {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return defaultPasskeyName
	}
	if utf8.RuneCountInString(name) > maxPasskeyNameLen {
		name = string([]rune(name)[:maxPasskeyNameLen])
	}
	return name
}

// finishPasskeyRegistration valida la respuesta del autenticador y guarda la llave.
func finishPasskeyRegistration(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	u, ok := authenticatedAccount(ctx, a, req)
	if !ok {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	var in struct {
		RegistrationID string          `json:"registrationId"`
		Name           string          `json:"name"`
		Credential     json.RawMessage `json:"credential"`
	}
	if json.Unmarshal([]byte(req.Body), &in) != nil || len(in.Credential) == 0 {
		return fail(400, "VALIDATION_ERROR", "Datos de la llave inválidos")
	}
	ch, err := loadChallenge(ctx, a, in.RegistrationID)
	if err != nil || ch.Kind != challengeKindPasskeyRegister || ch.UserID != u.ID {
		return fail(400, "CHALLENGE_INVALID", "El registro expiró. Inténtalo nuevamente")
	}
	// El desafío sirve una sola vez, haya o no éxito: un registro fallido se reinicia desde cero.
	defer deleteChallenge(ctx, a, in.RegistrationID)
	var session webauthn.SessionData
	if json.Unmarshal([]byte(ch.Session), &session) != nil {
		return fail(400, "CHALLENGE_INVALID", "El registro expiró. Inténtalo nuevamente")
	}
	wa, err := a.webAuthn()
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible guardar la llave")
	}
	stored, err := loadPasskeys(ctx, a, u.ID)
	if err != nil || len(stored) >= maxPasskeysPerUser {
		return fail(400, "PASSKEY_LIMIT", "Alcanzaste el máximo de llaves de acceso")
	}
	user, err := newWAUser(u, stored)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible guardar la llave")
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(in.Credential)
	if err != nil {
		return fail(400, "INVALID_PASSKEY", "La llave de acceso no es válida")
	}
	credential, err := wa.CreateCredential(user, session, parsed)
	if err != nil {
		log.Printf("passkey event=register_rejected userId=%s", u.ID)
		return fail(400, "INVALID_PASSKEY", "La llave de acceso no es válida")
	}
	raw, err := json.Marshal(credential)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible guardar la llave")
	}
	item, err := attributevalue.MarshalMap(storedPasskey{
		PK: passkeyPK(u.ID), SK: passkeySK(credential.ID), Credential: string(raw),
		Name: cleanPasskeyName(in.Name), CreatedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible guardar la llave")
	}
	if _, err = a.DDB.PutItem(ctx, &dynamodb.PutItemInput{TableName: &a.Table, Item: item, ConditionExpression: aws.String("attribute_not_exists(sk)")}); err != nil {
		return fail(400, "INVALID_PASSKEY", "Esa llave ya está registrada")
	}
	adjustPasskeyCount(ctx, a, u.ID, 1)
	clearAuthFailures(ctx, a, u.ID)
	log.Printf("passkey event=registered userId=%s", u.ID)
	return listPasskeys(ctx, a, req)
}

// deletePasskey elimina una llave de la cuenta. Pide la clave actual.
func deletePasskey(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	u, ok := authenticatedAccount(ctx, a, req)
	if !ok {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	var in struct {
		ID       string `json:"id"`
		Password string `json:"password"`
	}
	if json.Unmarshal([]byte(req.Body), &in) != nil || in.ID == "" || len(in.ID) > 512 || in.Password == "" {
		return fail(400, "VALIDATION_ERROR", "Ingresa tu clave")
	}
	if isLocked(u, time.Now()) {
		return tooManyAttempts()
	}
	if valid, locked := verifyAccountPassword(ctx, a, u, in.Password); !valid {
		if locked {
			return tooManyAttempts()
		}
		return fail(400, "INVALID_PASSWORD", "La clave no es correcta")
	}
	_, err := a.DDB.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName:           &a.Table,
		Key:                 map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: passkeyPK(u.ID)}, "sk": &types.AttributeValueMemberS{Value: "CRED#" + in.ID}},
		ConditionExpression: aws.String("attribute_exists(sk)"),
	})
	var missing *types.ConditionalCheckFailedException
	if errors.As(err, &missing) {
		return fail(404, "NOT_FOUND", "La llave de acceso no existe")
	}
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible eliminar la llave")
	}
	adjustPasskeyCount(ctx, a, u.ID, -1)
	clearAuthFailures(ctx, a, u.ID)
	log.Printf("passkey event=deleted userId=%s", u.ID)
	return listPasskeys(ctx, a, req)
}

// removeAllPasskeys elimina todas las llaves de una cuenta y su contador. Lo usa el reinicio administrativo.
func removeAllPasskeys(ctx context.Context, a *App, userID string) error {
	stored, err := loadPasskeys(ctx, a, userID)
	if err != nil {
		return err
	}
	for _, p := range stored {
		if err = deleteItem(ctx, a, p.PK, p.SK); err != nil {
			return err
		}
	}
	_, err = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: &a.Table, Key: userKey(userID), UpdateExpression: aws.String("REMOVE passkeyCount"),
		ConditionExpression: aws.String("attribute_exists(pk)"),
	})
	return err
}

// passkeyLoginOptions entrega al navegador lo necesario para firmar con una llave durante el inicio de sesión.
// No consume intentos: el usuario puede cancelar el aviso del dispositivo y reintentar.
func passkeyLoginOptions(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	var in struct {
		Passwordless bool   `json:"passwordless"`
		ChallengeID  string `json:"challengeId"`
	}
	if json.Unmarshal([]byte(req.Body), &in) != nil {
		return fail(400, "VALIDATION_ERROR", "Solicitud inválida")
	}
	if in.Passwordless && in.ChallengeID == "" {
		return startPasswordless(ctx, a, req)
	}
	ch, err := loadChallenge(ctx, a, in.ChallengeID)
	if err != nil || ch.Kind != challengeKindVerify {
		return fail(400, "CHALLENGE_INVALID", "La verificación expiró. Inicia sesión nuevamente")
	}
	var u domain.User
	if get(ctx, a, "USER#"+ch.UserID, "IDENTITY", &u) != nil || !u.Active {
		return fail(400, "CHALLENGE_INVALID", "La verificación expiró. Inicia sesión nuevamente")
	}
	if isLocked(u, time.Now()) {
		return tooManyAttempts()
	}
	stored, err := loadPasskeys(ctx, a, u.ID)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la verificación")
	}
	if len(stored) == 0 {
		return fail(400, "NO_PASSKEY", "Esta cuenta no tiene llaves de acceso")
	}
	wa, err := a.webAuthn()
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la verificación")
	}
	user, err := newWAUser(u, stored)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la verificación")
	}
	assertion, session, err := wa.BeginLogin(user, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la verificación")
	}
	raw, err := json.Marshal(session)
	if err != nil || setChallengeSession(ctx, a, in.ChallengeID, string(raw)) != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la verificación")
	}
	return response(200, assertion)
}

// verifyPasskeyAssertion valida la firma de una llave durante el inicio de sesión y registra su uso.
func verifyPasskeyAssertion(ctx context.Context, a *App, u domain.User, ch mfaChallenge, assertion json.RawMessage) string {
	if ch.Session == "" {
		return ""
	}
	var session webauthn.SessionData
	if json.Unmarshal([]byte(ch.Session), &session) != nil {
		return ""
	}
	wa, err := a.webAuthn()
	if err != nil {
		return ""
	}
	stored, err := loadPasskeys(ctx, a, u.ID)
	if err != nil {
		return ""
	}
	user, err := newWAUser(u, stored)
	if err != nil {
		return ""
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(assertion)
	if err != nil {
		return ""
	}
	credential, err := wa.ValidateLogin(user, session, parsed)
	if err != nil {
		log.Printf("passkey event=login_rejected userId=%s", u.ID)
		return ""
	}
	if credential.Authenticator.CloneWarning {
		// El contador retrocedió: la llave pudo haberse clonado. Se rechaza y queda registrado.
		log.Printf("passkey event=clone_warning userId=%s", u.ID)
		return ""
	}
	recordPasskeyUse(ctx, a, u.ID, credential)
	return passkeySK(credential.ID)
}

// recordPasskeyUse actualiza el contador de firmas y la fecha de último uso. Es best-effort.
func recordPasskeyUse(ctx context.Context, a *App, userID string, credential *webauthn.Credential) {
	raw, err := json.Marshal(credential)
	if err != nil {
		return
	}
	_, _ = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &a.Table,
		Key:                       map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: passkeyPK(userID)}, "sk": &types.AttributeValueMemberS{Value: passkeySK(credential.ID)}},
		UpdateExpression:          aws.String("SET #c = :c, lastUsedAt = :t"),
		ConditionExpression:       aws.String("attribute_exists(sk)"),
		ExpressionAttributeNames:  map[string]string{"#c": "credential"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":c": &types.AttributeValueMemberS{Value: string(raw)}, ":t": &types.AttributeValueMemberS{Value: time.Now().UTC().Format(time.RFC3339)}},
	})
}
