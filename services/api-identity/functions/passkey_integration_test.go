package functions

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/fxamacker/cbor/v2"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

const (
	testRPID     = "hub.example.test"
	testOrigin   = "https://hub.example.test"
	flagUP       = 0x01
	flagUV       = 0x04
	flagAT       = 0x40
	attestNone   = "none"
	coseES256    = -7
	coseKeyTypeE = 2
)

// softAuthenticator es un autenticador WebAuthn de software mínimo para ejercer el servidor completo:
// genera una clave P-256, entrega atestación "none" y firma aserciones ES256, igual que una llave real.
type softAuthenticator struct {
	key       *ecdsa.PrivateKey
	id        []byte
	signCount uint32
	origin    string
}

func newSoftAuthenticator(t *testing.T) *softAuthenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 32)
	if _, err = rand.Read(id); err != nil {
		t.Fatal(err)
	}
	return &softAuthenticator{key: key, id: id, origin: testOrigin}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (s *softAuthenticator) clientData(t *testing.T, kind, challenge string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": s.origin, "crossOrigin": false})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func rpHash(rpID string) []byte { sum := sha256.Sum256([]byte(rpID)); return sum[:] }

// register responde a navigator.credentials.create con la carga que el navegador enviaría al servidor.
func (s *softAuthenticator) register(t *testing.T, options map[string]any) json.RawMessage {
	t.Helper()
	challenge := options["publicKey"].(map[string]any)["challenge"].(string)
	x, y := s.key.X.FillBytes(make([]byte, 32)), s.key.Y.FillBytes(make([]byte, 32))
	cose, err := cbor.Marshal(map[int]any{1: coseKeyTypeE, 3: coseES256, -1: 1, -2: x, -3: y})
	if err != nil {
		t.Fatal(err)
	}
	authData := append(rpHash(testRPID), flagUP|flagUV|flagAT)
	authData = binary.BigEndian.AppendUint32(authData, s.signCount)
	authData = append(authData, make([]byte, 16)...) // AAGUID en ceros
	authData = binary.BigEndian.AppendUint16(authData, uint16(len(s.id)))
	authData = append(authData, s.id...)
	authData = append(authData, cose...)
	attestation, err := cbor.Marshal(map[string]any{"fmt": attestNone, "attStmt": map[string]any{}, "authData": authData})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"id": b64(s.id), "rawId": b64(s.id), "type": "public-key",
		"response": map[string]any{"clientDataJSON": b64(s.clientData(t, "webauthn.create", challenge)), "attestationObject": b64(attestation)},
	})
	return raw
}

// assert responde a navigator.credentials.get firmando el desafío.
func (s *softAuthenticator) assert(t *testing.T, options map[string]any, userHandle string) json.RawMessage {
	t.Helper()
	challenge := options["publicKey"].(map[string]any)["challenge"].(string)
	client := s.clientData(t, "webauthn.get", challenge)
	s.signCount++
	authData := append(rpHash(testRPID), flagUP|flagUV)
	authData = binary.BigEndian.AppendUint32(authData, s.signCount)
	clientHash := sha256.Sum256(client)
	digest := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, s.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"id": b64(s.id), "rawId": b64(s.id), "type": "public-key",
		"response": map[string]any{
			"clientDataJSON": b64(client), "authenticatorData": b64(authData), "signature": b64(signature),
			"userHandle": b64([]byte(userHandle)),
		},
	})
	return raw
}

func newPasskeyHarness(t *testing.T) *mfaHarness {
	h := newMFAHarness(t, "optional")
	h.app.PasskeyRPID, h.app.PasskeyRPName, h.app.PasskeyOrigins = testRPID, "Indómito Hub (test)", []string{testOrigin}
	return h
}

// registerPasskey recorre el registro completo con la clave correcta y devuelve el estado final.
func (h *mfaHarness) registerPasskey(t *testing.T, userID string, auth *softAuthenticator, name string) (int, map[string]any, string) {
	t.Helper()
	status, data, code := h.call(startPasskeyRegistration, userID, "", map[string]string{"password": testPassword})
	if status != 200 {
		return status, data, code
	}
	options := data["options"].(map[string]any)
	return h.call(finishPasskeyRegistration, userID, "", map[string]any{
		"registrationId": data["registrationId"], "name": name, "credential": auth.register(t, options),
	})
}

// loginWithPasskey inicia sesión con clave y llave; devuelve el resultado de /auth/mfa/verificar.
func (h *mfaHarness) loginWithPasskey(t *testing.T, auth *softAuthenticator, userID string) (int, map[string]any, string, string) {
	t.Helper()
	status, step, code := h.login()
	wantStatus(t, "login", status, 200, code)
	challenge := step["challengeId"].(string)
	status, options, code := h.call(passkeyLoginOptions, "", "", map[string]string{"challengeId": challenge})
	wantStatus(t, "opciones de la llave", status, 200, code)
	status, data, code := h.call(verifyMFA, "", "", map[string]any{"challengeId": challenge, "passkey": auth.assert(t, options, userID)})
	return status, data, code, challenge
}

func TestPasskeyIntegration_RegisterListAndDelete(t *testing.T) {
	h := newPasskeyHarness(t)
	h.seedUser("u1", "op@example.com", "OPE")
	auth := newSoftAuthenticator(t)

	status, _, code := h.call(startPasskeyRegistration, "u1", "", map[string]string{"password": "otra-clave-xyz"})
	wantStatus(t, "registro con clave incorrecta", status, 400, code)
	if code != "INVALID_PASSWORD" {
		t.Fatalf("código %q", code)
	}

	status, data, code := h.registerPasskey(t, "u1", auth, "  Mi   teléfono  ")
	wantStatus(t, "registro", status, 200, code)
	list := data["passkeys"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "Mi teléfono" {
		t.Fatalf("lista inesperada: %v", list)
	}
	if h.user("u1").PasskeyCount != 1 || !h.user("u1").HasSecondFactor() {
		t.Fatal("el contador y el segundo factor deben reflejar la llave")
	}
	if got := h.rawUser("u1"); hasAttr(got, "credential", "publicKey") {
		t.Fatal("el ítem del usuario no debe contener datos de la llave")
	}

	// La misma llave no puede registrarse dos veces.
	status, _, code = h.registerPasskey(t, "u1", auth, "Duplicada")
	wantStatus(t, "llave duplicada", status, 400, code)

	id := list[0].(map[string]any)["id"].(string)
	status, _, code = h.call(deletePasskey, "u1", "", map[string]string{"id": id, "password": "otra-clave-xyz"})
	wantStatus(t, "eliminar con clave incorrecta", status, 400, code)
	status, data, code = h.call(deletePasskey, "u1", "", map[string]string{"id": id, "password": testPassword})
	wantStatus(t, "eliminar", status, 200, code)
	if len(data["passkeys"].([]any)) != 0 || h.user("u1").PasskeyCount != 0 || h.user("u1").HasSecondFactor() {
		t.Fatal("la cuenta debe quedar sin llaves ni segundo factor")
	}
	status, _, code = h.call(deletePasskey, "u1", "", map[string]string{"id": id, "password": testPassword})
	wantStatus(t, "eliminar una llave inexistente", status, 404, code)
}

func TestPasskeyIntegration_LoginWithOnlyAPasskey(t *testing.T) {
	h := newPasskeyHarness(t)
	h.seedUser("u1", "op@example.com", "OPE")
	auth := newSoftAuthenticator(t)
	status, _, code := h.registerPasskey(t, "u1", auth, "Teléfono")
	wantStatus(t, "registro", status, 200, code)

	// Sin clave MFA en SSM: una cuenta que solo usa llaves no debe depender de ella.
	h.app.MFAKeyParam = ""
	h.app.keyCache.expiresAt = time.Now().Add(-time.Hour)

	status, step, code := h.login()
	wantStatus(t, "login", status, 200, code)
	if step["step"] != "mfa" || step["token"] != nil {
		t.Fatalf("debe pedir el segundo factor sin token: %v", step)
	}
	methods := step["methods"].([]any)
	if len(methods) != 1 || methods[0] != "passkey" {
		t.Fatalf("métodos ofrecidos: %v", methods)
	}

	status, data, code, challenge := h.loginWithPasskey(t, auth, "u1")
	wantStatus(t, "verificar con la llave", status, 200, code)
	if data["token"] == nil {
		t.Fatal("debe entregar la sesión")
	}
	if sec := data["security"].(map[string]any); sec["passkeys"].(float64) != 1 || sec["totp"] != false {
		t.Fatalf("resumen de seguridad: %v", sec)
	}

	// El desafío es de un solo uso.
	status, _, code = h.call(verifyMFA, "", "", map[string]any{"challengeId": challenge, "passkey": auth.assert(t, map[string]any{"publicKey": map[string]any{"challenge": "AAAA"}}, "u1")})
	wantStatus(t, "desafío reutilizado", status, 400, code)

	// El último uso queda registrado.
	_, list, _ := h.call(listPasskeys, "u1", "", nil)
	if list["passkeys"].([]any)[0].(map[string]any)["lastUsedAt"] == nil {
		t.Fatal("debe registrarse la fecha del último uso")
	}
}

func TestPasskeyIntegration_RejectsForeignAndTamperedAssertions(t *testing.T) {
	h := newPasskeyHarness(t)
	h.seedUser("u1", "op@example.com", "OPE")
	owner, attacker := newSoftAuthenticator(t), newSoftAuthenticator(t)
	status, _, code := h.registerPasskey(t, "u1", owner, "Mía")
	wantStatus(t, "registro", status, 200, code)

	// Una llave que la cuenta no conoce.
	status, _, code, _ = h.loginWithPasskey(t, attacker, "u1")
	wantStatus(t, "llave ajena", status, 400, code)
	if code != "INVALID_MFA_CODE" {
		t.Fatalf("código %q", code)
	}

	// Una llave propia pero firmada para otro origen (sitio falso).
	phishing := *owner
	phishing.origin = "https://hub-falso.example.test"
	status, _, code, _ = h.loginWithPasskey(t, &phishing, "u1")
	wantStatus(t, "origen distinto", status, 400, code)

	// La falla cuenta para el bloqueo de la cuenta.
	if h.user("u1").FailedLogins < 2 {
		t.Fatalf("las llaves rechazadas deben contar como intentos fallidos: %d", h.user("u1").FailedLogins)
	}

	// La llave legítima sigue funcionando.
	status, _, code, _ = h.loginWithPasskey(t, owner, "u1")
	wantStatus(t, "llave propia", status, 200, code)
}

func TestPasskeyIntegration_RejectsAClonedAuthenticator(t *testing.T) {
	h := newPasskeyHarness(t)
	h.seedUser("u1", "op@example.com", "OPE")
	auth := newSoftAuthenticator(t)
	status, _, code := h.registerPasskey(t, "u1", auth, "Llave")
	wantStatus(t, "registro", status, 200, code)

	auth.signCount = 10
	status, _, code, _ = h.loginWithPasskey(t, auth, "u1")
	wantStatus(t, "uso normal", status, 200, code)

	// El contador retrocede: otra copia de la llave estuvo en uso.
	auth.signCount = 2
	status, _, code, _ = h.loginWithPasskey(t, auth, "u1")
	wantStatus(t, "contador retrocedido", status, 400, code)
}

func TestPasskeyIntegration_TOTPAndPasskeyCoexist(t *testing.T) {
	h := newPasskeyHarness(t)
	h.seedUser("u1", "op@example.com", "OPE")
	auth := newSoftAuthenticator(t)

	// Solo TOTP.
	_, data, _ := h.call(startMFASetup, "u1", "", nil)
	secret := data["secret"].(string)
	status, _, code := h.call(confirmMFASetup, "u1", "", map[string]string{"code": currentCode(secret, 0)})
	wantStatus(t, "activar TOTP", status, 200, code)
	_, step, _ := h.login()
	if m := step["methods"].([]any); len(m) != 1 || m[0] != "totp" {
		t.Fatalf("solo TOTP debía ofrecer totp: %v", m)
	}

	// TOTP y llave: se ofrecen ambos y cada uno entra por sí solo.
	status, _, code = h.registerPasskey(t, "u1", auth, "Llave")
	wantStatus(t, "registrar llave", status, 200, code)
	_, step, _ = h.login()
	if m := step["methods"].([]any); len(m) != 2 || m[0] != "passkey" || m[1] != "totp" {
		t.Fatalf("debía ofrecer passkey y totp: %v", m)
	}
	h.freeCodeSlot("u1")
	status, _, code = h.call(verifyMFA, "", "", map[string]string{"challengeId": step["challengeId"].(string), "code": currentCode(secret, 1)})
	wantStatus(t, "entrar con TOTP teniendo llave", status, 200, code)
	status, _, code, _ = h.loginWithPasskey(t, auth, "u1")
	wantStatus(t, "entrar con la llave teniendo TOTP", status, 200, code)

	// Desactivar el TOTP no toca las llaves.
	h.freeCodeSlot("u1")
	status, _, code = h.call(disableMFA, "u1", "", map[string]string{"password": testPassword, "code": currentCode(secret, 0)})
	wantStatus(t, "desactivar TOTP", status, 200, code)
	if h.user("u1").PasskeyCount != 1 || !h.user("u1").HasSecondFactor() {
		t.Fatal("la llave debe seguir siendo un segundo factor")
	}
}

func TestPasskeyIntegration_RejectsAmbiguousOrEmptyCredentials(t *testing.T) {
	h := newPasskeyHarness(t)
	h.seedUser("u1", "op@example.com", "OPE")
	auth := newSoftAuthenticator(t)
	h.registerPasskey(t, "u1", auth, "Llave")
	_, step, _ := h.login()
	challenge := step["challengeId"].(string)
	_, options, _ := h.call(passkeyLoginOptions, "", "", map[string]string{"challengeId": challenge})
	assertion := auth.assert(t, options, "u1")

	for name, body := range map[string]map[string]any{
		"sin credencial":       {"challengeId": challenge},
		"passkey nulo":         {"challengeId": challenge, "passkey": nil},
		"código y llave":       {"challengeId": challenge, "code": "123456", "passkey": assertion},
		"llave y recuperación": {"challengeId": challenge, "recoveryCode": "AAAA-BBBB-CCCC", "passkey": assertion},
	} {
		status, _, code := h.call(verifyMFA, "", "", body)
		if status != 400 || code != "VALIDATION_ERROR" {
			t.Errorf("%s: estado %d código %q", name, status, code)
		}
	}
	// Ninguno de esos intentos consumió el desafío.
	status, _, code := h.call(verifyMFA, "", "", map[string]any{"challengeId": challenge, "passkey": assertion})
	wantStatus(t, "el desafío sigue vigente", status, 200, code)
}

func TestPasskeyIntegration_AdminResetRemovesPasskeys(t *testing.T) {
	h := newPasskeyHarness(t)
	h.seedUser("admin", "admin@example.com", "ADMIN")
	h.seedUser("u1", "op@example.com", "OPE")
	status, _, code := h.registerPasskey(t, "u1", newSoftAuthenticator(t), "Llave")
	wantStatus(t, "registro", status, 200, code)

	status, _, code = h.call(resetUserMFA, "admin", "/iam/usuarios/u1/mfa/reinicio", nil)
	wantStatus(t, "reinicio", status, 200, code)
	stored, err := loadPasskeys(h.ctx, h.app, "u1")
	if err != nil || len(stored) != 0 || h.user("u1").PasskeyCount != 0 {
		t.Fatalf("el reinicio debe borrar las llaves (n=%d err=%v)", len(stored), err)
	}
}

func TestPasskeyIntegration_EditingAUserKeepsItsPasskeys(t *testing.T) {
	h := newPasskeyHarness(t)
	if err := put(h.ctx, h.app, domain.Profile{PK: profilePermissionsPK, SK: "PFL#OPE#METADATA", Code: "OPE", Active: true}); err != nil {
		t.Fatal(err)
	}
	h.seedUser("admin", "admin@example.com", "ADMIN")
	h.seedUser("u1", "op@example.com", "OPE")
	h.registerPasskey(t, "u1", newSoftAuthenticator(t), "Llave")

	status, _, code := h.call(saveUser, "admin", "/iam/usuarios", map[string]any{"id": "u1", "name": "Nuevo", "email": "op@example.com", "rut": "1-9", "profileCode": "OPE"})
	wantStatus(t, "editar usuario", status, 200, code)
	if h.user("u1").PasskeyCount != 1 {
		t.Fatal("editar un usuario desde IAM borró su contador de llaves")
	}
	var projection map[string]any
	item := h.rawUserProjection(t, "u1")
	_ = projection
	if hasAttr(item, "passkeyCount", "mfa") {
		t.Fatal("la proyección pública no debe llevar datos de seguridad")
	}
}

func TestPasskeyIntegration_UnconfiguredRelyingPartyFailsClosed(t *testing.T) {
	h := newMFAHarness(t, "optional") // sin PasskeyRPID
	h.seedUser("u1", "op@example.com", "OPE")
	status, _, code := h.call(startPasskeyRegistration, "u1", "", map[string]string{"password": testPassword})
	wantStatus(t, "registro sin configurar", status, 500, code)
}

func TestPasskeyHelpers(t *testing.T) {
	if got := cleanPasskeyName("   "); got != defaultPasskeyName {
		t.Errorf("nombre vacío: %q", got)
	}
	if got := cleanPasskeyName("  a   b  "); got != "a b" {
		t.Errorf("espacios: %q", got)
	}
	long := ""
	for i := 0; i < 100; i++ {
		long += "ñ"
	}
	if got := []rune(cleanPasskeyName(long)); len(got) != maxPasskeyNameLen {
		t.Errorf("largo: %d", len(got))
	}
	if credentialsProvided("", "", nil) != 0 || credentialsProvided("1", "", nil) != 1 || credentialsProvided("1", "x", nil) != 2 ||
		credentialsProvided("", "", json.RawMessage(`null`)) != 0 || credentialsProvided("", "", json.RawMessage(`{}`)) != 1 {
		t.Error("credentialsProvided cuenta mal")
	}
	_ = events.APIGatewayV2HTTPRequest{}
}

func TestPasswordlessLogin(t *testing.T) {
	h := newPasskeyHarness(t)
	h.seedUser("u1", "op@example.com", "OPE")
	auth := newSoftAuthenticator(t)
	status, _, code := h.registerPasskey(t, "u1", auth, "Teléfono")
	wantStatus(t, "registro", status, 200, code)
	status, options, code := h.call(passkeyLoginOptions, "", "", map[string]bool{"passwordless": true})
	wantStatus(t, "inicio sin clave", status, 200, code)
	id := options["challengeId"]
	status, _, _ = h.call(verifyMFA, "", "", map[string]any{"challengeId": id, "code": "123456"})
	if status == 200 {
		t.Fatal("TOTP aceptado en desafío de llave")
	}
	body := map[string]any{"challengeId": id, "passkey": auth.assert(t, options["options"].(map[string]any), "u1")}
	status, data, code := h.call(verifyMFA, "", "", body)
	wantStatus(t, "llave sin clave", status, 200, code)
	if data["token"] == nil {
		t.Fatal("falta JWT")
	}
	status, _, _ = h.call(verifyMFA, "", "", body)
	if status == 200 {
		t.Fatal("desafío reutilizado")
	}
}
