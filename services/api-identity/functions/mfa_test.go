package functions

import (
	"strings"
	"testing"
	"time"

	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

// Vectores de RFC 6238 (apéndice B) para SHA-1 con el secreto ASCII "12345678901234567890",
// reducidos a 6 dígitos.
func TestTOTPCodeMatchesRFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	vectors := map[int64]string{
		59:          "287082",
		1111111109:  "081804",
		1111111111:  "050471",
		1234567890:  "005924",
		2000000000:  "279037",
		20000000000: "353130",
	}
	for unix, want := range vectors {
		if got := totpCode(secret, unix/totpPeriod); got != want {
			t.Errorf("t=%d: código %s, se esperaba %s", unix, got, want)
		}
	}
}

func TestVerifyTOTPWindowAndReplay(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1111111109, 0)
	current := now.Unix() / totpPeriod
	for _, offset := range []int64{-1, 0, 1} {
		if _, ok := verifyTOTP(secret, totpCode(secret, current+offset), now, 0); !ok {
			t.Errorf("el paso con desfase %d debe aceptarse", offset)
		}
	}
	for _, offset := range []int64{-2, 2} {
		if _, ok := verifyTOTP(secret, totpCode(secret, current+offset), now, 0); ok {
			t.Errorf("el paso con desfase %d debe rechazarse", offset)
		}
	}
	step, ok := verifyTOTP(secret, totpCode(secret, current), now, 0)
	if !ok || step != current {
		t.Fatalf("paso devuelto %d, se esperaba %d", step, current)
	}
	if _, ok := verifyTOTP(secret, totpCode(secret, current), now, step); ok {
		t.Error("un código del paso ya aceptado no debe repetirse")
	}
	if _, ok := verifyTOTP(secret, totpCode(secret, current-1), now, step); ok {
		t.Error("un código de un paso anterior al aceptado no debe volver a servir")
	}
}

func TestVerifyTOTPRejectsMalformedCodes(t *testing.T) {
	secret := []byte("12345678901234567890")
	now := time.Unix(1111111109, 0)
	for _, code := range []string{"", "12345", "1234567", "12345a", " 12345", "١٢٣٤٥٦"} {
		if _, ok := verifyTOTP(secret, code, now, 0); ok {
			t.Errorf("%q no debe aceptarse", code)
		}
	}
}

func TestTOTPURIIsReadableByAuthenticatorApps(t *testing.T) {
	secret := []byte("12345678901234567890")
	uri := totpURI("Indomito Hub", "op@example.com", secret)
	for _, want := range []string{"otpauth://totp/Indomito%20Hub:op@example.com?", "secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", "issuer=Indomito%20Hub", "digits=6", "period=30", "algorithm=SHA1"} {
		if !strings.Contains(uri, want) {
			t.Errorf("la URI %q no contiene %q", uri, want)
		}
	}
}

func TestSealSecretRoundTripAndBinding(t *testing.T) {
	key := make([]byte, mfaKeyBytes)
	key[0] = 7
	sealed, err := sealSecret(key, []byte("secreto"), totpAAD("u1"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "secreto") {
		t.Fatal("el texto cifrado no debe contener el secreto")
	}
	if plain, err := openSecret(key, sealed, totpAAD("u1")); err != nil || string(plain) != "secreto" {
		t.Fatalf("no descifró: %v", err)
	}
	if _, err = openSecret(key, sealed, totpAAD("u2")); err == nil {
		t.Error("copiar el secreto a otro usuario no debe funcionar")
	}
	if _, err = openSecret(key, sealed, setupAAD("u1")); err == nil {
		t.Error("el secreto activo no debe abrirse como secreto de desafío")
	}
	other := make([]byte, mfaKeyBytes)
	if _, err = openSecret(other, sealed, totpAAD("u1")); err == nil {
		t.Error("otra clave no debe descifrar")
	}
	again, _ := sealSecret(key, []byte("secreto"), totpAAD("u1"))
	if again == sealed {
		t.Error("cada cifrado debe usar un nonce distinto")
	}
	if _, err = sealSecret(key[:16], []byte("x"), "a"); err == nil {
		t.Error("una clave corta debe rechazarse")
	}
}

func TestParseMFAKey(t *testing.T) {
	valid := "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=" // 32 bytes
	if key, err := parseMFAKey(valid + "\n"); err != nil || len(key) != 32 {
		t.Fatalf("clave válida rechazada: %v", err)
	}
	for _, bad := range []string{"", "no-es-base64!", "AQID"} {
		if _, err := parseMFAKey(bad); err == nil {
			t.Errorf("%q debe rechazarse", bad)
		}
	}
}

func TestRecoveryCodes(t *testing.T) {
	key := make([]byte, mfaKeyBytes)
	key[1] = 9
	codes, err := newRecoveryCodes()
	if err != nil || len(codes) != recoveryCodeCount {
		t.Fatalf("códigos: %v %v", len(codes), err)
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if len(c) != 14 || c[4] != '-' || c[9] != '-' || !validRecoveryFormat(c) || seen[c] {
			t.Fatalf("código inválido o repetido: %q", c)
		}
		seen[c] = true
	}
	hashes := hashRecoveryCodes(key, codes)
	remaining, ok := consumeRecoveryCode(key, hashes, strings.ToLower(strings.ReplaceAll(codes[3], "-", " ")))
	if !ok || len(remaining) != recoveryCodeCount-1 {
		t.Fatal("el código debe aceptarse sin importar mayúsculas ni separadores")
	}
	if _, ok = consumeRecoveryCode(key, remaining, codes[3]); ok {
		t.Fatal("un código usado no debe servir otra vez")
	}
	if len(hashes) != recoveryCodeCount {
		t.Fatal("consumir no debe modificar la lista original")
	}
	other := make([]byte, mfaKeyBytes)
	if _, ok = consumeRecoveryCode(other, hashes, codes[0]); ok {
		t.Fatal("el hash depende de la clave MFA")
	}
	if _, ok = consumeRecoveryCode(key, hashes, "AAAA-AAAA-AAAA"); ok {
		t.Fatal("un código inexistente no debe servir")
	}
	if _, ok = consumeRecoveryCode(key, hashes, "no valido"); ok {
		t.Fatal("un formato inválido no debe servir")
	}
}

func TestStatusReflectsPolicy(t *testing.T) {
	enabled := domain.User{MFA: &domain.UserMFA{TOTP: &domain.TOTPFactor{SecretEnc: "x", EnrolledAt: "2026-01-01T00:00:00Z"}, RecoveryHashes: []string{"a", "b"}}}
	optional, required := &App{MFAPolicy: ""}, &App{MFAPolicy: "Required"}

	if s := statusOf(optional, domain.User{}); s.Enabled || s.CanDisable || s.Policy != "optional" {
		t.Errorf("sin MFA: %+v", s)
	}
	if s := statusOf(optional, enabled); !s.Enabled || !s.CanDisable || s.RecoveryCodesRemaining != 2 || s.EnrolledAt == "" {
		t.Errorf("con MFA opcional: %+v", s)
	}
	if s := statusOf(required, enabled); !s.Enabled || s.CanDisable || s.Policy != "required" {
		t.Errorf("con MFA obligatorio no debe poder desactivarse: %+v", s)
	}
	pending := domain.User{MFA: &domain.UserMFA{TOTP: &domain.TOTPFactor{PendingSecretEnc: "x"}}}
	if pending.MFAEnabled() {
		t.Error("un secreto pendiente no cuenta como MFA activo")
	}
}

func TestIsLocked(t *testing.T) {
	now := time.Now()
	if isLocked(domain.User{}, now) || isLocked(domain.User{LockedUntil: now.Add(-time.Second).Unix()}, now) {
		t.Error("sin bloqueo vigente no debe estar bloqueada")
	}
	if !isLocked(domain.User{LockedUntil: now.Add(time.Minute).Unix()}, now) {
		t.Error("con bloqueo vigente debe estar bloqueada")
	}
}

func TestFindStaleAuthState(t *testing.T) {
	now := time.Now()
	old := now.Add(-authFailureWindow - time.Minute).Unix()
	fresh := now.Add(-time.Minute).Unix()
	expiredPending := &domain.UserMFA{TOTP: &domain.TOTPFactor{PendingSecretEnc: "x", PendingExpiresAt: now.Add(-time.Minute).Unix()}}
	livePending := &domain.UserMFA{TOTP: &domain.TOTPFactor{PendingSecretEnc: "x", PendingExpiresAt: now.Add(time.Minute).Unix()}}

	cases := []struct {
		name string
		user domain.User
		want staleAuthState
	}{
		{"cuenta limpia", domain.User{}, staleAuthState{}},
		{"bloqueo vencido", domain.User{LockedUntil: now.Add(-time.Second).Unix()}, staleAuthState{lock: true}},
		{"bloqueo vigente se conserva", domain.User{LockedUntil: now.Add(time.Minute).Unix()}, staleAuthState{}},
		{"fallos fuera de ventana", domain.User{FailedLogins: 3, FailedLoginsAt: old}, staleAuthState{failures: true}},
		{"fallos dentro de ventana se conservan", domain.User{FailedLogins: 3, FailedLoginsAt: fresh}, staleAuthState{}},
		{"contador sin instante (estado previo)", domain.User{FailedLogins: 2}, staleAuthState{failures: true}},
		{"secreto pendiente expirado", domain.User{MFA: expiredPending}, staleAuthState{pending: true}},
		{"secreto pendiente vigente se conserva", domain.User{MFA: livePending}, staleAuthState{}},
	}
	for _, c := range cases {
		if got := findStaleAuthState(c.user, now); got != c.want {
			t.Errorf("%s: %+v, se esperaba %+v", c.name, got, c.want)
		}
	}
}
