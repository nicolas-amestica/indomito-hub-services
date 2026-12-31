package functions

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

// Estas pruebas ejercen las expresiones reales de DynamoDB. Se activan con
// MFA_DYNAMODB_LOCAL_ENDPOINT (por ejemplo http://127.0.0.1:18000); sin esa variable se omiten.

const testPassword = "clave-segura-123"

type mfaHarness struct {
	t   *testing.T
	app *App
	ctx context.Context
	key []byte
}

func newMFAHarness(t *testing.T, policy string) *mfaHarness {
	t.Helper()
	endpoint := os.Getenv("MFA_DYNAMODB_LOCAL_ENDPOINT")
	if endpoint == "" {
		t.Skip("MFA_DYNAMODB_LOCAL_ENDPOINT no está definido")
	}
	ctx := context.Background()
	client := dynamodb.New(dynamodb.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(endpoint),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "x", SecretAccessKey: "x"}, nil
		}),
	})
	table := fmt.Sprintf("users-%d", time.Now().UnixNano())
	_, err := client.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName:            &table,
		BillingMode:          types.BillingModePayPerRequest,
		AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("pk"), AttributeType: types.ScalarAttributeTypeS}, {AttributeName: aws.String("sk"), AttributeType: types.ScalarAttributeTypeS}},
		KeySchema:            []types.KeySchemaElement{{AttributeName: aws.String("pk"), KeyType: types.KeyTypeHash}, {AttributeName: aws.String("sk"), KeyType: types.KeyTypeRange}},
	})
	if err != nil {
		t.Fatalf("crear tabla: %v", err)
	}
	key := make([]byte, mfaKeyBytes)
	for i := range key {
		key[i] = byte(i + 1)
	}
	app := &App{DDB: client, Table: table, MFAPolicy: policy, MFAIssuer: "Indomito Hub (test)"}
	app.keyCache.key, app.keyCache.expiresAt = key, time.Now().Add(time.Hour)
	app.secretOnce.Do(func() { app.secret = "secreto-jwt-de-prueba-secreto-jwt-de-prueba" })
	return &mfaHarness{t: t, app: app, ctx: context.Background(), key: key}
}

func (h *mfaHarness) seedUser(id, email, profile string) domain.User {
	h.t.Helper()
	hash, err := protectPassword(testPassword)
	if err != nil {
		h.t.Fatal(err)
	}
	u := domain.User{PK: "USER#" + id, SK: "IDENTITY", ID: id, Name: "Usuario " + id, Email: email, RUT: "1-9", PasswordHash: hash, ProfileCode: profile, Active: true}
	if err = put(h.ctx, h.app, u); err != nil {
		h.t.Fatal(err)
	}
	if err = put(h.ctx, h.app, domain.LoginAlias{PK: "LOGIN#" + domain.NormalizeLogin(email), SK: "IDENTITY", UserID: id}); err != nil {
		h.t.Fatal(err)
	}
	return u
}

func (h *mfaHarness) user(id string) domain.User {
	h.t.Helper()
	var u domain.User
	if err := get(h.ctx, h.app, "USER#"+id, "IDENTITY", &u); err != nil {
		h.t.Fatal(err)
	}
	return u
}

// call ejecuta un endpoint y devuelve estado y el contenido de "data" o el código de error.
func (h *mfaHarness) call(handler func(context.Context, *App, events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error), userID, path string, body any) (int, map[string]any, string) {
	h.t.Helper()
	raw, _ := json.Marshal(body)
	req := events.APIGatewayV2HTTPRequest{RawPath: path, Body: string(raw)}
	if userID != "" {
		req.RequestContext.Authorizer = &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{"userId": userID}}
	}
	res, err := handler(h.ctx, h.app, req)
	if err != nil {
		h.t.Fatal(err)
	}
	var env struct {
		Data  map[string]any `json:"data"`
		Error *apiError      `json:"error"`
	}
	_ = json.Unmarshal([]byte(res.Body), &env)
	code := ""
	if env.Error != nil {
		code = env.Error.Code
	}
	return res.StatusCode, env.Data, code
}

func (h *mfaHarness) login() (int, map[string]any, string) {
	return h.call(login, "", "/auth/login", map[string]string{"login": "op@example.com", "password": testPassword})
}

// freeCodeSlot simula el paso del tiempo entre dos códigos: el paso aceptado nunca retrocede en producción.
func (h *mfaHarness) freeCodeSlot(id string) {
	h.t.Helper()
	_, err := h.app.DDB.UpdateItem(h.ctx, &dynamodb.UpdateItemInput{
		TableName: &h.app.Table, Key: userKey(id), UpdateExpression: aws.String("SET #m.#t.#l = :z"),
		ExpressionAttributeNames:  map[string]string{"#m": "mfa", "#t": "totp", "#l": "lastStep"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":z": &types.AttributeValueMemberN{Value: "0"}},
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

func currentCode(secretB32 string, offset int64) string {
	secret, _ := totpEncoding.DecodeString(secretB32)
	return totpCode(secret, time.Now().Unix()/totpPeriod+offset)
}

func wantStatus(t *testing.T, label string, got, want int, code string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: estado %d (código %q), se esperaba %d", label, got, code, want)
	}
}

func TestMFAIntegration_VoluntaryEnrollmentAndLogin(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.seedUser("u1", "op@example.com", "OPE")

	status, data, code := h.login()
	wantStatus(t, "login sin MFA", status, 200, code)
	if data["token"] == nil || data["step"] != nil {
		t.Fatal("con política opcional y sin MFA debe abrir sesión directo")
	}

	status, data, code = h.call(getMFAStatus, "u1", "/auth/cuenta/mfa", nil)
	wantStatus(t, "estado", status, 200, code)
	if data["enabled"] != false || data["policy"] != "optional" {
		t.Fatalf("estado inesperado: %v", data)
	}

	status, data, code = h.call(startMFASetup, "u1", "/auth/cuenta/mfa/inicio", nil)
	wantStatus(t, "inicio", status, 200, code)
	secret := data["secret"].(string)
	if uri := data["otpauthUri"].(string); !strings.HasPrefix(uri, "otpauth://totp/") || !strings.Contains(uri, "secret="+secret) || !strings.Contains(uri, "op@example.com") {
		t.Fatalf("URI inesperada: %v", data["otpauthUri"])
	}

	status, _, code = h.call(confirmMFASetup, "u1", "/auth/cuenta/mfa/confirmacion", map[string]string{"code": "000000"})
	wantStatus(t, "confirmación con código malo", status, 400, code)
	if code != "INVALID_MFA_CODE" {
		t.Fatalf("código de error %q", code)
	}

	status, data, code = h.call(confirmMFASetup, "u1", "/auth/cuenta/mfa/confirmacion", map[string]string{"code": currentCode(secret, 0)})
	wantStatus(t, "confirmación", status, 200, code)
	codes := data["recoveryCodes"].([]any)
	if len(codes) != recoveryCodeCount {
		t.Fatalf("se esperaban %d códigos de recuperación y llegaron %d", recoveryCodeCount, len(codes))
	}
	stored := h.user("u1")
	if !stored.MFAEnabled() || strings.Contains(stored.MFA.TOTP.SecretEnc, secret) || stored.MFA.TOTP.PendingSecretEnc != "" {
		t.Fatal("el secreto debe quedar activo, cifrado y sin pendiente")
	}

	// Login con MFA activo: pide el segundo paso y no entrega token.
	status, data, code = h.login()
	wantStatus(t, "login con MFA", status, 200, code)
	if data["step"] != "mfa" || data["token"] != nil {
		t.Fatalf("debe pedir MFA sin token: %v", data)
	}
	challenge := data["challengeId"].(string)

	status, _, code = h.call(verifyMFA, "", "/auth/mfa/verificar", map[string]string{"challengeId": challenge, "code": "123456"})
	wantStatus(t, "código incorrecto", status, 400, code)

	// El código de la ventana siguiente es válido; el de la activación (mismo paso o anterior) está quemado.
	status, _, code = h.call(verifyMFA, "", "/auth/mfa/verificar", map[string]string{"challengeId": challenge, "code": currentCode(secret, 0)})
	wantStatus(t, "código ya usado en la activación", status, 400, code)

	status, data, code = h.call(verifyMFA, "", "/auth/mfa/verificar", map[string]string{"challengeId": challenge, "code": currentCode(secret, 1)})
	wantStatus(t, "código correcto", status, 200, code)
	if data["token"] == nil {
		t.Fatal("debe entregar token")
	}
	status, _, code = h.call(verifyMFA, "", "/auth/mfa/verificar", map[string]string{"challengeId": challenge, "code": currentCode(secret, 1)})
	wantStatus(t, "desafío de un solo uso", status, 400, code)
	if code != "CHALLENGE_INVALID" {
		t.Fatalf("código %q", code)
	}

	// Inicio de sesión con código de recuperación: sirve una vez.
	_, data, _ = h.login()
	recovery := codes[0].(string)
	status, data, code = h.call(verifyMFA, "", "/auth/mfa/verificar", map[string]string{"challengeId": data["challengeId"].(string), "recoveryCode": recovery})
	wantStatus(t, "recuperación", status, 200, code)
	if data["recoveryCodesRemaining"].(float64) != float64(recoveryCodeCount-1) {
		t.Fatalf("restantes: %v", data["recoveryCodesRemaining"])
	}
	_, data, _ = h.login()
	status, _, code = h.call(verifyMFA, "", "/auth/mfa/verificar", map[string]string{"challengeId": data["challengeId"].(string), "recoveryCode": recovery})
	wantStatus(t, "recuperación reutilizada", status, 400, code)
}

func TestMFAIntegration_ManageFromSettings(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.seedUser("u1", "op@example.com", "OPE")
	_, data, _ := h.call(startMFASetup, "u1", "", nil)
	secret := data["secret"].(string)
	status, _, code := h.call(confirmMFASetup, "u1", "", map[string]string{"code": currentCode(secret, 0)})
	wantStatus(t, "activar", status, 200, code)

	// Regenerar códigos exige un código vigente.
	h.freeCodeSlot("u1")
	status, _, code = h.call(regenerateRecoveryCodes, "u1", "", map[string]string{"code": "000000"})
	wantStatus(t, "regenerar con código malo", status, 400, code)
	status, data, code = h.call(regenerateRecoveryCodes, "u1", "", map[string]string{"code": currentCode(secret, 0)})
	wantStatus(t, "regenerar", status, 200, code)
	if len(data["recoveryCodes"].([]any)) != recoveryCodeCount {
		t.Fatal("deben regenerarse los códigos")
	}

	// Cambiar de dispositivo: el secreto nuevo no rige hasta confirmarlo y exige el código del anterior.
	_, data, _ = h.call(startMFASetup, "u1", "", nil)
	newSecret := data["secret"].(string)
	if newSecret == secret {
		t.Fatal("el secreto nuevo debe ser distinto")
	}
	h.freeCodeSlot("u1")
	status, _, code = h.call(confirmMFASetup, "u1", "", map[string]string{"code": currentCode(newSecret, 0)})
	wantStatus(t, "cambio sin código actual", status, 400, code)
	h.freeCodeSlot("u1")
	status, _, code = h.call(confirmMFASetup, "u1", "", map[string]string{"code": currentCode(newSecret, 0), "currentCode": currentCode(secret, 0)})
	wantStatus(t, "cambio de dispositivo", status, 200, code)

	// Tras el cambio, solo el secreto nuevo sirve para iniciar sesión.
	h.freeCodeSlot("u1")
	_, data, _ = h.login()
	status, _, code = h.call(verifyMFA, "", "", map[string]string{"challengeId": data["challengeId"].(string), "code": currentCode(secret, 1)})
	wantStatus(t, "secreto anterior", status, 400, code)
	_, data, _ = h.login()
	status, _, code = h.call(verifyMFA, "", "", map[string]string{"challengeId": data["challengeId"].(string), "code": currentCode(newSecret, 1)})
	wantStatus(t, "secreto nuevo", status, 200, code)

	// Desactivar: clave y código obligatorios.
	h.freeCodeSlot("u1")
	status, _, code = h.call(disableMFA, "u1", "", map[string]string{"password": "otra-clave-xyz", "code": currentCode(newSecret, 0)})
	wantStatus(t, "desactivar con clave mala", status, 400, code)
	status, _, code = h.call(disableMFA, "u1", "", map[string]string{"password": testPassword, "code": currentCode(newSecret, 0)})
	wantStatus(t, "desactivar", status, 200, code)
	if h.user("u1").MFAEnabled() {
		t.Fatal("el MFA debe quedar desactivado")
	}
}

func TestMFAIntegration_RequiredPolicy(t *testing.T) {
	h := newMFAHarness(t, "required")
	h.seedUser("u1", "op@example.com", "OPE")

	status, data, code := h.login()
	wantStatus(t, "login", status, 200, code)
	if data["step"] != "mfa-setup" || data["token"] != nil || data["secret"] == nil {
		t.Fatalf("debe forzar la activación: %v", data)
	}
	secret := data["secret"].(string)
	status, _, code = h.call(verifyMFA, "", "", map[string]string{"challengeId": data["challengeId"].(string), "code": "000000"})
	wantStatus(t, "activación con código malo", status, 400, code)
	status, data, code = h.call(verifyMFA, "", "", map[string]string{"challengeId": data["challengeId"].(string), "code": currentCode(secret, 0)})
	wantStatus(t, "activación forzada", status, 200, code)
	if data["token"] == nil || len(data["recoveryCodes"].([]any)) != recoveryCodeCount {
		t.Fatal("debe entregar token y códigos de recuperación")
	}
	if !h.user("u1").MFAEnabled() {
		t.Fatal("el MFA debe quedar activo")
	}

	h.freeCodeSlot("u1")
	status, _, code = h.call(disableMFA, "u1", "", map[string]string{"password": testPassword, "code": currentCode(secret, 0)})
	wantStatus(t, "desactivar con política obligatoria", status, 403, code)
}

func TestMFAIntegration_LockoutAfterFailures(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.seedUser("u1", "op@example.com", "OPE")
	for i := 0; i < authMaxFailures; i++ {
		status, _, code := h.call(login, "", "", map[string]string{"login": "op@example.com", "password": "clave-incorrecta-1"})
		want := 401
		if i == authMaxFailures-1 {
			want = 429
		}
		wantStatus(t, fmt.Sprintf("intento %d", i+1), status, want, code)
	}
	status, _, code := h.login()
	wantStatus(t, "clave correcta durante el bloqueo", status, 429, code)
}

func TestMFAIntegration_AdminResetAndUserEditKeepsMFA(t *testing.T) {
	h := newMFAHarness(t, "optional")
	if err := put(h.ctx, h.app, domain.Profile{PK: "PROFILES", SK: "PROFILE#OPE", Code: "OPE", Active: true}); err != nil {
		t.Fatal(err)
	}
	h.seedUser("admin", "admin@example.com", "ADMIN")
	h.seedUser("u1", "op@example.com", "OPE")
	_, data, _ := h.call(startMFASetup, "u1", "", nil)
	status, _, code := h.call(confirmMFASetup, "u1", "", map[string]string{"code": currentCode(data["secret"].(string), 0)})
	wantStatus(t, "activar", status, 200, code)

	// Editar al usuario desde IAM no debe borrar su MFA ni copiarlo a la proyección pública.
	status, _, code = h.call(saveUser, "admin", "/iam/usuarios", map[string]any{"id": "u1", "name": "Nombre nuevo", "email": "op@example.com", "rut": "1-9", "profileCode": "OPE"})
	wantStatus(t, "editar usuario", status, 200, code)
	if !h.user("u1").MFAEnabled() {
		t.Fatal("editar un usuario desde IAM borró su MFA")
	}
	var projection domain.User
	if err := get(h.ctx, h.app, "USERS", "USER#u1", &projection); err != nil || projection.MFA != nil {
		t.Fatalf("la proyección no debe llevar MFA (err=%v)", err)
	}

	status, _, code = h.call(resetUserMFA, "u1", "/iam/usuarios/admin/mfa/reinicio", nil)
	wantStatus(t, "OPE intenta reiniciar a otro", status, 403, code)
	status, _, code = h.call(resetUserMFA, "admin", "/iam/usuarios/admin/mfa/reinicio", nil)
	wantStatus(t, "ADMIN se reinicia a sí mismo", status, 400, code)
	status, _, code = h.call(resetUserMFA, "admin", "/iam/usuarios/u1/mfa/reinicio", nil)
	wantStatus(t, "ADMIN reinicia a otro", status, 200, code)
	if h.user("u1").MFAEnabled() {
		t.Fatal("el reinicio debe quitar el MFA")
	}
}

func (h *mfaHarness) rawUser(id string) map[string]types.AttributeValue {
	h.t.Helper()
	out, err := h.app.DDB.GetItem(h.ctx, &dynamodb.GetItemInput{TableName: &h.app.Table, Key: userKey(id), ConsistentRead: aws.Bool(true)})
	if err != nil {
		h.t.Fatal(err)
	}
	return out.Item
}

func (h *mfaHarness) setNumber(id, attribute string, value int64) {
	h.t.Helper()
	_, err := h.app.DDB.UpdateItem(h.ctx, &dynamodb.UpdateItemInput{
		TableName: &h.app.Table, Key: userKey(id), UpdateExpression: aws.String("SET #a = :v"),
		ExpressionAttributeNames:  map[string]string{"#a": attribute},
		ExpressionAttributeValues: map[string]types.AttributeValue{":v": numberValue(value)},
	})
	if err != nil {
		h.t.Fatal(err)
	}
}

func hasAttr(item map[string]types.AttributeValue, names ...string) bool {
	for _, name := range names {
		if _, ok := item[name]; ok {
			return true
		}
	}
	return false
}

func TestMFAIntegration_FailuresOutsideTheWindowDoNotAccumulate(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.seedUser("u1", "op@example.com", "OPE")
	bad := map[string]string{"login": "op@example.com", "password": "clave-incorrecta-1"}

	for i := 0; i < authMaxFailures-1; i++ {
		h.call(login, "", "", bad)
	}
	if h.user("u1").FailedLogins != authMaxFailures-1 {
		t.Fatalf("debían contarse %d fallos", authMaxFailures-1)
	}

	// Pasa la ventana: los fallos anteriores ya no cuentan, así que un fallo nuevo NO bloquea la cuenta.
	h.setNumber("u1", "failedLoginsAt", time.Now().Add(-authFailureWindow-time.Minute).Unix())
	status, _, code := h.call(login, "", "", bad)
	wantStatus(t, "fallo tras la ventana", status, 401, code)
	if got := h.user("u1").FailedLogins; got != 1 {
		t.Fatalf("el contador debía reiniciarse en 1 y es %d", got)
	}

	// Un ingreso correcto limpia todos los rastros.
	status, _, code = h.login()
	wantStatus(t, "ingreso correcto", status, 200, code)
	if hasAttr(h.rawUser("u1"), "failedLogins", "failedLoginsAt", "lockedUntil") {
		t.Fatal("un ingreso correcto debe borrar contador, instante y bloqueo")
	}
}

func TestMFAIntegration_PrunesExpiredSecurityState(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.seedUser("u1", "op@example.com", "OPE")
	h.setNumber("u1", "lockedUntil", time.Now().Add(-time.Minute).Unix())
	h.setNumber("u1", "failedLogins", 3)
	h.setNumber("u1", "failedLoginsAt", time.Now().Add(-time.Hour).Unix())

	// Un usuario con un secreto pendiente vencido y sin factor activo: el mapa mfa completo es residuo.
	_, data, _ := h.call(startMFASetup, "u1", "", nil)
	_ = data
	_, err := h.app.DDB.UpdateItem(h.ctx, &dynamodb.UpdateItemInput{
		TableName: &h.app.Table, Key: userKey("u1"), UpdateExpression: aws.String("SET #m.#t.#e = :past"),
		ExpressionAttributeNames:  map[string]string{"#m": "mfa", "#t": "totp", "#e": "pendingExpiresAt"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":past": numberValue(time.Now().Add(-time.Minute).Unix())},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pedir el estado sin ingresar la clave también poda.
	status, _, code := h.call(getMFAStatus, "u1", "", nil)
	wantStatus(t, "estado", status, 200, code)
	item := h.rawUser("u1")
	if hasAttr(item, "lockedUntil", "failedLogins", "failedLoginsAt", "mfa") {
		t.Fatalf("quedaron residuos vencidos: %v", item)
	}
	if h.user("u1").Email != "op@example.com" {
		t.Fatal("la poda no debe tocar los datos de la cuenta")
	}
}

func TestMFAIntegration_PruneKeepsActiveFactorAndLiveState(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.seedUser("u1", "op@example.com", "OPE")
	_, data, _ := h.call(startMFASetup, "u1", "", nil)
	status, _, code := h.call(confirmMFASetup, "u1", "", map[string]string{"code": currentCode(data["secret"].(string), 0)})
	wantStatus(t, "activar", status, 200, code)

	// Con un cambio de dispositivo vencido solo se borra el secreto pendiente; el factor activo queda intacto.
	h.call(startMFASetup, "u1", "", nil)
	_, err := h.app.DDB.UpdateItem(h.ctx, &dynamodb.UpdateItemInput{
		TableName: &h.app.Table, Key: userKey("u1"), UpdateExpression: aws.String("SET #m.#t.#e = :past"),
		ExpressionAttributeNames:  map[string]string{"#m": "mfa", "#t": "totp", "#e": "pendingExpiresAt"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":past": numberValue(time.Now().Add(-time.Minute).Unix())},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Estado vigente que NO debe tocarse.
	h.setNumber("u1", "lockedUntil", time.Now().Add(5*time.Minute).Unix())
	h.setNumber("u1", "failedLogins", 2)
	h.setNumber("u1", "failedLoginsAt", time.Now().Unix())

	h.call(getMFAStatus, "u1", "", nil)
	u := h.user("u1")
	if !u.MFAEnabled() || len(u.MFA.RecoveryHashes) != recoveryCodeCount {
		t.Fatal("la poda no debe tocar el factor activo ni sus códigos de recuperación")
	}
	if u.MFA.TOTP.PendingSecretEnc != "" || u.MFA.TOTP.PendingExpiresAt != 0 {
		t.Fatal("el secreto pendiente vencido debía borrarse")
	}
	if u.LockedUntil == 0 || u.FailedLogins != 2 || u.FailedLoginsAt == 0 {
		t.Fatalf("el bloqueo y los fallos vigentes deben conservarse: %+v", u)
	}
}

func TestMFAIntegration_PruneDoesNotOverwriteAConcurrentChange(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.seedUser("u1", "op@example.com", "OPE")
	oldLock := time.Now().Add(-time.Minute).Unix()
	h.setNumber("u1", "lockedUntil", oldLock)
	stale := h.user("u1")

	// Entre la lectura y el borrado alguien bloquea la cuenta de nuevo.
	newLock := time.Now().Add(10 * time.Minute).Unix()
	h.setNumber("u1", "lockedUntil", newLock)

	pruneStaleAuthState(h.ctx, h.app, stale, time.Now())
	if got := h.user("u1").LockedUntil; got != newLock {
		t.Fatalf("la poda borró un bloqueo nuevo: %d", got)
	}
}

// rawUserProjection lee la proyección pública de un usuario (la que consume el listado de IAM).
func (h *mfaHarness) rawUserProjection(t *testing.T, id string) map[string]types.AttributeValue {
	t.Helper()
	out, err := h.app.DDB.GetItem(h.ctx, &dynamodb.GetItemInput{
		TableName: &h.app.Table, ConsistentRead: aws.Bool(true),
		Key: map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: "USERS"}, "sk": &types.AttributeValueMemberS{Value: "USER#" + id}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.Item
}
