package functions

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

const (
	mfaKeyBytes       = 32
	mfaKeyCacheTTL    = 5 * time.Minute
	recoveryCodeCount = 8
	// recoveryAlphabet omite 0/O/1/I para que el código se lea sin ambigüedad.
	recoveryAlphabet   = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	recoveryCodeLength = 12
)

// mfaKeyCache guarda la clave de cifrado por un tiempo corto para no consultar SSM en cada invocación.
type mfaKeyCache struct {
	mu        sync.Mutex
	key       []byte
	expiresAt time.Time
}

// mfaKey lee la clave AES-256 desde SSM SecureString (alias/aws/ssm). Los errores no se cachean,
// así crear el parámetro después del despliegue no exige reiniciar la Lambda.
func (a *App) mfaKey(ctx context.Context) ([]byte, error) {
	a.keyCache.mu.Lock()
	defer a.keyCache.mu.Unlock()
	if len(a.keyCache.key) == mfaKeyBytes && time.Now().Before(a.keyCache.expiresAt) {
		return a.keyCache.key, nil
	}
	if a.MFAKeyParam == "" {
		return nil, errors.New("clave MFA no configurada")
	}
	out, err := a.SSM.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(a.MFAKeyParam), WithDecryption: aws.Bool(true)})
	if err != nil {
		return nil, fmt.Errorf("leer clave MFA: %w", err)
	}
	if out.Parameter == nil || out.Parameter.Value == nil {
		return nil, errors.New("clave MFA vacía")
	}
	key, err := parseMFAKey(*out.Parameter.Value)
	if err != nil {
		return nil, err
	}
	a.keyCache.key, a.keyCache.expiresAt = key, time.Now().Add(mfaKeyCacheTTL)
	return key, nil
}

// parseMFAKey exige 32 bytes en base64. Una clave más corta debilitaría el cifrado en silencio.
func parseMFAKey(raw string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil || len(key) != mfaKeyBytes {
		return nil, errors.New("la clave MFA debe ser de 32 bytes en base64")
	}
	return key, nil
}

// sealSecret cifra con AES-256-GCM. aad ata el texto cifrado a su dueño, de modo que copiarlo
// a otro usuario en la base de datos no sirva.
func sealSecret(key, plaintext []byte, aad string) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generar nonce: %w", err)
	}
	return base64.RawStdEncoding.EncodeToString(gcm.Seal(nonce, nonce, plaintext, []byte(aad))), nil
}

func openSecret(key []byte, sealed, aad string) ([]byte, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	raw, err := base64.RawStdEncoding.DecodeString(sealed)
	if err != nil || len(raw) <= gcm.NonceSize() {
		return nil, errors.New("secreto cifrado inválido")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], []byte(aad))
	if err != nil {
		return nil, errors.New("secreto cifrado inválido")
	}
	return plain, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != mfaKeyBytes {
		return nil, errors.New("clave MFA inválida")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// totpAAD y setupAAD separan los contextos de cifrado del secreto activo y del secreto de un desafío.
func totpAAD(userID string) string  { return "totp:" + userID }
func setupAAD(userID string) string { return "totp-setup:" + userID }

// newRecoveryCodes genera los códigos de recuperación con el formato XXXX-XXXX-XXXX.
func newRecoveryCodes() ([]string, error) {
	codes := make([]string, 0, recoveryCodeCount)
	for len(codes) < recoveryCodeCount {
		raw := make([]byte, recoveryCodeLength)
		if _, err := rand.Read(raw); err != nil {
			return nil, fmt.Errorf("generar código de recuperación: %w", err)
		}
		var b strings.Builder
		for i, v := range raw {
			if i > 0 && i%4 == 0 {
				b.WriteByte('-')
			}
			// 32 divide a 256, por lo que el módulo no introduce sesgo.
			b.WriteByte(recoveryAlphabet[int(v)%len(recoveryAlphabet)])
		}
		codes = append(codes, b.String())
	}
	return codes, nil
}

func normalizeRecoveryCode(code string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(code)))
}

func validRecoveryFormat(code string) bool {
	normalized := normalizeRecoveryCode(code)
	if len(normalized) != recoveryCodeLength {
		return false
	}
	for _, r := range normalized {
		if !strings.ContainsRune(recoveryAlphabet, r) {
			return false
		}
	}
	return true
}

// hashRecoveryCode usa HMAC con una clave derivada de la clave MFA: quien copie la tabla no puede
// probar códigos sin conocer esa clave.
func hashRecoveryCode(key []byte, code string) string {
	derived := hmac.New(sha256.New, key)
	derived.Write([]byte("recovery-codes"))
	mac := hmac.New(sha256.New, derived.Sum(nil))
	mac.Write([]byte(normalizeRecoveryCode(code)))
	return hex.EncodeToString(mac.Sum(nil))
}

func hashRecoveryCodes(key []byte, codes []string) []string {
	hashes := make([]string, len(codes))
	for i, c := range codes {
		hashes[i] = hashRecoveryCode(key, c)
	}
	return hashes
}

// consumeRecoveryCode devuelve la lista sin el código usado. Cada código sirve una sola vez.
func consumeRecoveryCode(key []byte, hashes []string, code string) ([]string, bool) {
	if !validRecoveryFormat(code) {
		return hashes, false
	}
	want := hashRecoveryCode(key, code)
	for i, h := range hashes {
		if hmac.Equal([]byte(h), []byte(want)) {
			remaining := make([]string, 0, len(hashes)-1)
			remaining = append(remaining, hashes[:i]...)
			return append(remaining, hashes[i+1:]...), true
		}
	}
	return hashes, false
}
