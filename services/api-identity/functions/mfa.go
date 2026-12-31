package functions

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

const (
	mfaPolicyRequired    = "required"
	pendingSetupLifetime = 10 * time.Minute
	// adminProfileCode es el código persistido del perfil "Administrador".
	adminProfileCode = "ADMIN"
)

func (a *App) mfaRequired() bool { return strings.EqualFold(a.MFAPolicy, mfaPolicyRequired) }

func tooManyAttempts() (events.APIGatewayV2HTTPResponse, error) {
	return fail(429, "TOO_MANY_ATTEMPTS", "Demasiados intentos fallidos. Espera unos minutos antes de volver a intentarlo")
}

func invalidMFACode() (events.APIGatewayV2HTTPResponse, error) {
	return fail(400, "INVALID_MFA_CODE", "El código no es válido o ya fue usado")
}

// beginMFAStep decide qué sigue tras validar la clave de un usuario. Devuelve el cuerpo de respuesta
// cuando falta un paso MFA, o nil cuando la cuenta puede abrir sesión de inmediato.
func beginMFAStep(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest, u domain.User) (map[string]any, error) {
	proof := ""
	if wantsRefresh(a, req) {
		proof = refreshPasswordProof(req, u)
	}
	if u.HasSecondFactor() {
		id, err := createChallenge(ctx, a, challengeKindVerify, u.ID, "", proof)
		if err != nil {
			return nil, err
		}
		// methods le dice a la pantalla qué puede ofrecer; la validación real ocurre en verifyMFA.
		methods := []string{}
		if u.PasskeyCount > 0 {
			methods = append(methods, "passkey")
		}
		if u.MFAEnabled() {
			methods = append(methods, "totp")
		}
		return map[string]any{"step": "mfa", "challengeId": id, "methods": methods}, nil
	}
	if !a.mfaRequired() {
		return nil, nil
	}
	key, err := a.mfaKey(ctx)
	if err != nil {
		return nil, err
	}
	secret, err := newTOTPSecret()
	if err != nil {
		return nil, err
	}
	sealed, err := sealSecret(key, secret, setupAAD(u.ID))
	if err != nil {
		return nil, err
	}
	id, err := createChallenge(ctx, a, challengeKindSetup, u.ID, sealed, proof)
	if err != nil {
		return nil, err
	}
	return map[string]any{"step": "mfa-setup", "challengeId": id, "otpauthUri": totpURI(a.MFAIssuer, u.Email, secret), "secret": encodeTOTPSecret(secret)}, nil
}

// verifyMFA completa el inicio de sesión con el código TOTP, un código de recuperación o la activación forzada.
func verifyMFA(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	if wantsRefresh(a, req) && refreshOrigin(a, req) == "" {
		return refreshForbidden()
	}
	var in struct {
		ChallengeID  string          `json:"challengeId"`
		Code         string          `json:"code"`
		RecoveryCode string          `json:"recoveryCode"`
		Passkey      json.RawMessage `json:"passkey"`
	}
	if json.Unmarshal([]byte(req.Body), &in) != nil || len(in.Code) > 16 || len(in.RecoveryCode) > 32 || len(in.Passkey) > 16*1024 || credentialsProvided(in.Code, in.RecoveryCode, in.Passkey) != 1 {
		return fail(400, "VALIDATION_ERROR", "Ingresa el código de verificación")
	}
	if string(in.Passkey) == "null" {
		in.Passkey = nil
	}
	expired := func() (events.APIGatewayV2HTTPResponse, error) {
		return fail(400, "CHALLENGE_INVALID", "La verificación expiró. Inicia sesión nuevamente")
	}
	ch, err := loadChallenge(ctx, a, in.ChallengeID)
	if err != nil {
		return expired()
	}
	if ch.Kind == passwordlessChallenge {
		return finishPasswordless(ctx, a, req, in.ChallengeID, ch, in.Passkey)
	}
	var u domain.User
	if get(ctx, a, "USER#"+ch.UserID, "IDENTITY", &u) != nil || !u.Active {
		return expired()
	}
	if wantsRefresh(a, req) && ch.PasswordProof != refreshPasswordProof(req, u) {
		return expired()
	}
	u = pruneStaleAuthState(ctx, a, u, time.Now())
	if isLocked(u, time.Now()) {
		return tooManyAttempts()
	}
	if !bumpChallengeAttempts(ctx, a, in.ChallengeID) {
		deleteChallenge(ctx, a, in.ChallengeID)
		return tooManyAttempts()
	}
	data := map[string]any{}
	// La clave de cifrado MFA solo se lee cuando hace falta: una cuenta que usa únicamente llaves de acceso
	// no depende de ella.
	var key []byte
	if len(in.Passkey) == 0 || ch.Kind == challengeKindSetup {
		var keyErr error
		if key, keyErr = a.mfaKey(ctx); keyErr != nil {
			log.Printf("mfa event=key_unavailable userId=%s", u.ID)
			return fail(500, "INTERNAL_ERROR", "No fue posible validar el código")
		}
	}
	var passkey string
	switch ch.Kind {
	case challengeKindVerify:
		if len(in.Passkey) > 0 {
			if u.PasskeyCount > 0 {
				passkey = verifyPasskeyAssertion(ctx, a, u, ch, in.Passkey)
			}
			if passkey == "" {
				return mfaFailure(ctx, a, u.ID)
			}
			break
		}
		if !u.MFAEnabled() {
			return expired()
		}
		if in.RecoveryCode != "" {
			remaining, ok := consumeRecoveryCode(key, u.MFA.RecoveryHashes, in.RecoveryCode)
			if !ok || !replaceRecoveryHashes(ctx, a, u.ID, u.MFA.RecoveryHashes, remaining) {
				return mfaFailure(ctx, a, u.ID)
			}
			data["recoveryCodesRemaining"] = len(remaining)
			log.Printf("mfa event=recovery_code_used userId=%s remaining=%d", u.ID, len(remaining))
		} else {
			secret, err := openSecret(key, u.MFA.TOTP.SecretEnc, totpAAD(u.ID))
			if err != nil {
				return fail(500, "INTERNAL_ERROR", "No fue posible validar el código")
			}
			step, ok := verifyTOTP(secret, in.Code, time.Now(), u.MFA.TOTP.LastStep)
			if !ok || !advanceTOTPStep(ctx, a, u.ID, step) {
				return mfaFailure(ctx, a, u.ID)
			}
		}
	case challengeKindSetup:
		if in.RecoveryCode != "" || len(in.Passkey) > 0 || u.MFAEnabled() {
			return expired()
		}
		secret, err := openSecret(key, ch.SecretEnc, setupAAD(u.ID))
		if err != nil {
			return expired()
		}
		step, ok := verifyTOTP(secret, in.Code, time.Now(), 0)
		if !ok {
			return mfaFailure(ctx, a, u.ID)
		}
		codes, hashes, err := freshRecoveryCodes(key)
		if err != nil {
			return fail(500, "INTERNAL_ERROR", "No fue posible activar la verificación")
		}
		sealed, err := sealSecret(key, secret, totpAAD(u.ID))
		if err != nil {
			return fail(500, "INTERNAL_ERROR", "No fue posible activar la verificación")
		}
		if wantsRefresh(a, req) {
			if err := completeLoginTOTPSetup(ctx, a, ch, u, sealed, step, hashes); err != nil {
				if refreshConditionFailed(err) {
					return expired()
				}
				return fail(500, "INTERNAL_ERROR", "No fue posible activar la verificación")
			}
			u.MFA = &domain.UserMFA{TOTP: &domain.TOTPFactor{SecretEnc: sealed}}
		} else if activateTOTP(ctx, a, u.ID, sealed, step, hashes) != nil {
			return fail(500, "INTERNAL_ERROR", "No fue posible activar la verificación")
		}
		data["recoveryCodes"] = codes
		log.Printf("mfa event=totp_enrolled_at_login userId=%s", u.ID)
	default:
		return expired()
	}
	if ch.Kind != challengeKindSetup && wantsRefresh(a, req) {
		if err := consumeRefreshChallenge(ctx, a, in.ChallengeID, ch); err != nil {
			return refreshWriteError(err)
		}
	} else if !wantsRefresh(a, req) {
		deleteChallenge(ctx, a, in.ChallengeID)
	}
	clearAuthFailures(ctx, a, u.ID)
	res, err := openIdentitySession(ctx, a, req, u, data, passkey)
	if ch.Kind == challengeKindSetup && wantsRefresh(a, req) && (err != nil || res.StatusCode != http.StatusOK) {
		// El alta ya es irreversible y solo esta respuesta puede entregar los códigos.
		// El cliente conserva los códigos y vuelve a iniciar sesión con el factor activo.
		data["step"] = "mfa-enrolled"
		res, err = response(http.StatusOK, data)
		res.Headers["cache-control"] = "no-store"
	}
	return res, err
}

// credentialsProvided cuenta cuántos tipos de credencial llegaron; debe ser exactamente uno.
func credentialsProvided(code, recoveryCode string, passkey json.RawMessage) int {
	count := 0
	if code != "" {
		count++
	}
	if recoveryCode != "" {
		count++
	}
	if len(passkey) > 0 && string(passkey) != "null" {
		count++
	}
	return count
}

func mfaFailure(ctx context.Context, a *App, userID string) (events.APIGatewayV2HTTPResponse, error) {
	if registerAuthFailure(ctx, a, userID) {
		return tooManyAttempts()
	}
	return invalidMFACode()
}

func freshRecoveryCodes(key []byte) ([]string, []string, error) {
	codes, err := newRecoveryCodes()
	if err != nil {
		return nil, nil, err
	}
	return codes, hashRecoveryCodes(key, codes), nil
}

// authenticatedAccount carga la cuenta de la sesión. El identificador sale siempre del contexto del
// authorizer y nunca del cuerpo ni de la ruta, así una cuenta no puede operar sobre otra.
func authenticatedAccount(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (domain.User, bool) {
	userID, ok := authenticatedUserID(req)
	if !ok {
		return domain.User{}, false
	}
	var u domain.User
	if get(ctx, a, "USER#"+userID, "IDENTITY", &u) != nil || !u.Active {
		return domain.User{}, false
	}
	return pruneStaleAuthState(ctx, a, u, time.Now()), true
}

// verifyAccountCode valida un código TOTP vigente de la cuenta y lo consume. Una falla cuenta para el bloqueo.
func verifyAccountCode(ctx context.Context, a *App, key []byte, u domain.User, code string) (bool, bool) {
	if !u.MFAEnabled() {
		return false, false
	}
	secret, err := openSecret(key, u.MFA.TOTP.SecretEnc, totpAAD(u.ID))
	if err != nil {
		return false, false
	}
	step, ok := verifyTOTP(secret, code, time.Now(), u.MFA.TOTP.LastStep)
	if !ok || !advanceTOTPStep(ctx, a, u.ID, step) {
		return false, registerAuthFailure(ctx, a, u.ID)
	}
	return true, false
}

type mfaStatus struct {
	Enabled                bool   `json:"enabled"`
	Policy                 string `json:"policy"`
	CanDisable             bool   `json:"canDisable"`
	EnrolledAt             string `json:"enrolledAt,omitempty"`
	RecoveryCodesRemaining int    `json:"recoveryCodesRemaining"`
}

func statusOf(a *App, u domain.User) mfaStatus {
	policy := "optional"
	if a.mfaRequired() {
		policy = mfaPolicyRequired
	}
	status := mfaStatus{Enabled: u.MFAEnabled(), Policy: policy}
	status.CanDisable = status.Enabled && !a.mfaRequired()
	if status.Enabled {
		status.EnrolledAt = u.MFA.TOTP.EnrolledAt
		status.RecoveryCodesRemaining = len(u.MFA.RecoveryHashes)
	}
	return status
}

func getMFAStatus(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	u, ok := authenticatedAccount(ctx, a, req)
	if !ok {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	return response(200, statusOf(a, u))
}

// startMFASetup genera el secreto de una activación o cambio de dispositivo. Mientras no se confirme
// con un código, el factor vigente sigue siendo el anterior.
func startMFASetup(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	u, ok := authenticatedAccount(ctx, a, req)
	if !ok {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	key, err := a.mfaKey(ctx)
	if err != nil {
		log.Printf("mfa event=key_unavailable userId=%s", u.ID)
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la configuración")
	}
	secret, err := newTOTPSecret()
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la configuración")
	}
	sealed, err := sealSecret(key, secret, setupAAD(u.ID))
	if err != nil || savePendingTOTP(ctx, a, u, sealed) != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la configuración")
	}
	return response(200, map[string]any{"otpauthUri": totpURI(a.MFAIssuer, u.Email, secret), "secret": encodeTOTPSecret(secret), "expiresIn": int(pendingSetupLifetime.Seconds())})
}

// confirmMFASetup activa el secreto pendiente con su primer código. Si ya había un TOTP activo,
// exige además un código vigente del dispositivo anterior.
func confirmMFASetup(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	u, ok := authenticatedAccount(ctx, a, req)
	if !ok {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	var in struct {
		Code        string `json:"code"`
		CurrentCode string `json:"currentCode"`
	}
	if json.Unmarshal([]byte(req.Body), &in) != nil || !validTOTPFormat(in.Code) || (u.MFAEnabled() && !validTOTPFormat(in.CurrentCode)) {
		return fail(400, "VALIDATION_ERROR", "Ingresa los códigos de 6 dígitos")
	}
	if isLocked(u, time.Now()) {
		return tooManyAttempts()
	}
	if u.MFA == nil || u.MFA.TOTP == nil || u.MFA.TOTP.PendingSecretEnc == "" || u.MFA.TOTP.PendingExpiresAt < time.Now().Unix() {
		return fail(400, "SETUP_EXPIRED", "La configuración expiró. Genera un nuevo código QR")
	}
	key, err := a.mfaKey(ctx)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible confirmar la configuración")
	}
	if u.MFAEnabled() {
		valid, locked := verifyAccountCode(ctx, a, key, u, in.CurrentCode)
		if locked {
			return tooManyAttempts()
		}
		if !valid {
			return invalidMFACode()
		}
	}
	secret, err := openSecret(key, u.MFA.TOTP.PendingSecretEnc, setupAAD(u.ID))
	if err != nil {
		return fail(400, "SETUP_EXPIRED", "La configuración expiró. Genera un nuevo código QR")
	}
	step, valid := verifyTOTP(secret, in.Code, time.Now(), 0)
	if !valid {
		return mfaFailure(ctx, a, u.ID)
	}
	codes, hashes, err := freshRecoveryCodes(key)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible confirmar la configuración")
	}
	sealed, err := sealSecret(key, secret, totpAAD(u.ID))
	if err != nil || activateTOTP(ctx, a, u.ID, sealed, step, hashes) != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible confirmar la configuración")
	}
	clearAuthFailures(ctx, a, u.ID)
	log.Printf("mfa event=totp_activated userId=%s replaced=%t", u.ID, u.MFAEnabled())
	u.MFA = &domain.UserMFA{TOTP: &domain.TOTPFactor{SecretEnc: sealed, EnrolledAt: time.Now().UTC().Format(time.RFC3339)}, RecoveryHashes: hashes}
	return response(200, map[string]any{"status": statusOf(a, u), "recoveryCodes": codes})
}

// regenerateRecoveryCodes invalida los códigos anteriores y entrega un juego nuevo.
func regenerateRecoveryCodes(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	u, ok := authenticatedAccount(ctx, a, req)
	if !ok {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	var in struct {
		Code string `json:"code"`
	}
	if json.Unmarshal([]byte(req.Body), &in) != nil || !validTOTPFormat(in.Code) || !u.MFAEnabled() {
		return fail(400, "VALIDATION_ERROR", "Ingresa el código de 6 dígitos de tu app autenticadora")
	}
	if isLocked(u, time.Now()) {
		return tooManyAttempts()
	}
	key, err := a.mfaKey(ctx)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible regenerar los códigos")
	}
	valid, locked := verifyAccountCode(ctx, a, key, u, in.Code)
	if locked {
		return tooManyAttempts()
	}
	if !valid {
		return invalidMFACode()
	}
	codes, hashes, err := freshRecoveryCodes(key)
	if err != nil || setRecoveryHashes(ctx, a, u.ID, hashes) != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible regenerar los códigos")
	}
	clearAuthFailures(ctx, a, u.ID)
	log.Printf("mfa event=recovery_codes_regenerated userId=%s", u.ID)
	return response(200, map[string]any{"recoveryCodes": codes})
}

// disableMFA elimina el TOTP de la cuenta. Con la política obligatoria no está permitido.
func disableMFA(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	u, ok := authenticatedAccount(ctx, a, req)
	if !ok {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	if a.mfaRequired() {
		return fail(403, "MFA_REQUIRED", "La verificación en dos pasos es obligatoria y no se puede desactivar")
	}
	var in struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if json.Unmarshal([]byte(req.Body), &in) != nil || !validTOTPFormat(in.Code) || len(in.Password) == 0 || len(in.Password) > 128 || !u.MFAEnabled() {
		return fail(400, "VALIDATION_ERROR", "Ingresa tu clave y el código de 6 dígitos")
	}
	if isLocked(u, time.Now()) {
		return tooManyAttempts()
	}
	if !verifyPassword(u.PasswordHash, in.Password) {
		if registerAuthFailure(ctx, a, u.ID) {
			return tooManyAttempts()
		}
		return fail(400, "INVALID_PASSWORD", "La clave no es correcta")
	}
	key, err := a.mfaKey(ctx)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible desactivar la verificación")
	}
	valid, locked := verifyAccountCode(ctx, a, key, u, in.Code)
	if locked {
		return tooManyAttempts()
	}
	if !valid {
		return invalidMFACode()
	}
	if removeMFA(ctx, a, u.ID) != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible desactivar la verificación")
	}
	log.Printf("mfa event=totp_disabled userId=%s", u.ID)
	u.MFA = nil
	return response(200, statusOf(a, u))
}

// resetUserMFA permite al perfil Administrador dejar sin MFA a otra cuenta, por ejemplo si perdió el teléfono
// y sus códigos de recuperación. Con la política obligatoria, la cuenta debe enrolarse de nuevo en su próximo inicio.
func resetUserMFA(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	actor, ok := authenticatedAccount(ctx, a, req)
	if !ok {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	if !strings.EqualFold(actor.ProfileCode, adminProfileCode) {
		log.Printf("mfa event=reset_denied actorId=%s", actor.ID)
		return fail(403, "FORBIDDEN", "Solo el perfil Administrador puede reiniciar la verificación en dos pasos")
	}
	targetID := pathID(req.RawPath)
	if targetID == "" || strings.ContainsAny(targetID, "/\\") {
		return fail(400, "VALIDATION_ERROR", "Usuario inválido")
	}
	if targetID == actor.ID {
		return fail(400, "VALIDATION_ERROR", "Para cambiar tu propia verificación usa Configuración")
	}
	var target domain.User
	if get(ctx, a, "USER#"+targetID, "IDENTITY", &target) != nil {
		return fail(404, "NOT_FOUND", "Usuario no encontrado")
	}
	if removeMFA(ctx, a, targetID) != nil || removeAllPasskeys(ctx, a, targetID) != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible reiniciar la verificación")
	}
	log.Printf("mfa event=admin_reset actorId=%s targetId=%s", actor.ID, targetID)
	return response(200, map[string]bool{"reset": true})
}

// securitySummary resume los segundos factores de la cuenta para que la app decida si sugerir configurarlos.
type securitySummary struct {
	TOTP     bool `json:"totp"`
	Passkeys int  `json:"passkeys"`
}

func securityOf(u domain.User) securitySummary {
	return securitySummary{TOTP: u.MFAEnabled(), Passkeys: u.PasskeyCount}
}
