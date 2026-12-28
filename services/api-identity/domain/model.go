package domain

import "strings"

type User struct {
	PK                     string `dynamodbav:"pk" json:"-"`
	SK                     string `dynamodbav:"sk" json:"-"`
	ID                     string `dynamodbav:"id" json:"id"`
	Name                   string `dynamodbav:"name" json:"name"`
	Email                  string `dynamodbav:"email" json:"email"`
	RUT                    string `dynamodbav:"rut" json:"rut"`
	PasswordHash           string `dynamodbav:"passwordHash" json:"-"`
	ProfileCode            string `dynamodbav:"profileCode" json:"profileCode"`
	Active                 bool   `dynamodbav:"active" json:"active"`
	ProfilePhoto           string `dynamodbav:"-" json:"profilePhoto,omitempty"`
	CreatedAt              string `dynamodbav:"createdAt" json:"createdAt"`
	PasswordResetHash      string `dynamodbav:"passwordResetHash,omitempty" json:"-"`
	PasswordResetExpiresAt int64  `dynamodbav:"passwordResetExpiresAt,omitempty" json:"-"`
	PasswordResetAttempts  int    `dynamodbav:"passwordResetAttempts,omitempty" json:"-"`
	// MFA contiene los factores adicionales de la cuenta. Nunca se serializa al cliente.
	MFA *UserMFA `dynamodbav:"mfa,omitempty" json:"-"`
	// PasskeyCount es la cantidad de llaves de acceso registradas. Las llaves viven en ítems aparte
	// (PASSKEYS#<id>); este contador evita consultarlas en cada inicio de sesión.
	PasskeyCount int `dynamodbav:"passkeyCount,omitempty" json:"-"`
	// FailedLogins y LockedUntil implementan el bloqueo temporal por intentos fallidos.
	// FailedLoginsAt es el instante del último fallo contado; los fallos fuera de la ventana se descartan.
	FailedLogins   int   `dynamodbav:"failedLogins,omitempty" json:"-"`
	FailedLoginsAt int64 `dynamodbav:"failedLoginsAt,omitempty" json:"-"`
	LockedUntil    int64 `dynamodbav:"lockedUntil,omitempty" json:"-"`
}

// UserMFA agrupa los factores de autenticación adicionales de un usuario.
// Hoy solo existe TOTP; la estructura permite agregar otros factores sin migrar.
type UserMFA struct {
	TOTP *TOTPFactor `dynamodbav:"totp,omitempty"`
	// RecoveryHashes guarda el HMAC de cada código de recuperación vigente.
	RecoveryHashes []string `dynamodbav:"recoveryHashes,omitempty"`
}

// TOTPFactor es el factor de contraseña de un solo uso basado en tiempo (RFC 6238).
type TOTPFactor struct {
	// SecretEnc es el secreto activo cifrado con AES-256-GCM. Vacío mientras no se confirma.
	SecretEnc  string `dynamodbav:"secretEnc,omitempty"`
	EnrolledAt string `dynamodbav:"enrolledAt,omitempty"`
	// LastStep es el último paso de 30 s aceptado; impide reutilizar un código.
	LastStep int64 `dynamodbav:"lastStep,omitempty"`
	// PendingSecretEnc es el secreto de una activación o cambio aún sin confirmar.
	PendingSecretEnc string `dynamodbav:"pendingSecretEnc,omitempty"`
	PendingExpiresAt int64  `dynamodbav:"pendingExpiresAt,omitempty"`
}

// HasSecondFactor indica si la cuenta tiene al menos un segundo factor: TOTP o alguna llave de acceso.
func (u User) HasSecondFactor() bool { return u.MFAEnabled() || u.PasskeyCount > 0 }

// MFAEnabled indica si el usuario tiene un TOTP confirmado y activo.
func (u User) MFAEnabled() bool {
	return u.MFA != nil && u.MFA.TOTP != nil && u.MFA.TOTP.SecretEnc != ""
}

type Module struct {
	PK         string   `dynamodbav:"pk" json:"-"`
	SK         string   `dynamodbav:"sk" json:"-"`
	Code       string   `dynamodbav:"code" json:"code"`
	Title      string   `dynamodbav:"title" json:"title"`
	Category   string   `dynamodbav:"category,omitempty" json:"category"`
	Path       string   `dynamodbav:"path" json:"path"`
	Icon       string   `dynamodbav:"icon" json:"icon"`
	Order      int      `dynamodbav:"order" json:"order"`
	Active     bool     `dynamodbav:"active" json:"active"`
	Endpoints  []string `dynamodbav:"endpoints" json:"endpoints"`
	Tooltip    string   `dynamodbav:"tooltip,omitempty" json:"tooltip"`
	Color      string   `dynamodbav:"color,omitempty" json:"color"`
	Level      string   `dynamodbav:"level,omitempty" json:"level"`
	ParentCode string   `dynamodbav:"parentCode,omitempty" json:"parentCode,omitempty"`
	Deprecated bool     `dynamodbav:"isDeprecated" json:"isDeprecated"`
	CreatedAt  string   `dynamodbav:"createdAt,omitempty" json:"createdAt"`
}
type Profile struct {
	PK              string `dynamodbav:"pk" json:"-"`
	SK              string `dynamodbav:"sk" json:"-"`
	Code            string `dynamodbav:"code" json:"code"`
	Title           string `dynamodbav:"title" json:"title"`
	Description     string `dynamodbav:"description" json:"description"`
	Active          bool   `dynamodbav:"active" json:"active"`
	Tooltip         string `dynamodbav:"tooltip,omitempty" json:"tooltip"`
	Deprecated      bool   `dynamodbav:"isDeprecated" json:"isDeprecated"`
	PermissionCount int    `dynamodbav:"-" json:"permissionCount"`
	UserCount       int    `dynamodbav:"-" json:"userCount"`
}
type Permission struct {
	PK         string   `dynamodbav:"pk" json:"-"`
	SK         string   `dynamodbav:"sk" json:"-"`
	ModuleCode string   `dynamodbav:"moduleCode" json:"moduleCode"`
	Allowances []string `dynamodbav:"allowances" json:"allowances"`
	ParentCode string   `dynamodbav:"parentCode,omitempty" json:"parentCode,omitempty"`
}
type LoginAlias struct {
	PK     string `dynamodbav:"pk"`
	SK     string `dynamodbav:"sk"`
	UserID string `dynamodbav:"userId"`
}

func NormalizeLogin(v string) string {
	return strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(v), ".", ""), "-", ""))
}
