package functions

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238: SHA-1 es el algoritmo que Google Authenticator exige.
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	totpDigits      = 6
	totpPeriod      = 30
	totpSecretBytes = 20
	// totpWindow es la cantidad de pasos de 30 s que se toleran hacia cada lado
	// para absorber el desfase de reloj del teléfono.
	totpWindow = 1
)

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// newTOTPSecret genera un secreto aleatorio de 160 bits, el tamaño recomendado por RFC 4226.
func newTOTPSecret() ([]byte, error) {
	secret := make([]byte, totpSecretBytes)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("generar secreto TOTP: %w", err)
	}
	return secret, nil
}

// encodeTOTPSecret devuelve el secreto en base32, el formato que las apps muestran y aceptan.
func encodeTOTPSecret(secret []byte) string { return totpEncoding.EncodeToString(secret) }

// totpCode calcula el código de 6 dígitos del paso indicado (RFC 4226 §5.3).
func totpCode(secret []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := (uint32(sum[offset]&0x7f) << 24) | (uint32(sum[offset+1]) << 16) | (uint32(sum[offset+2]) << 8) | uint32(sum[offset+3])
	return fmt.Sprintf("%0*d", totpDigits, value%1_000_000)
}

// verifyTOTP comprueba el código dentro de la ventana de tolerancia. Solo acepta
// pasos posteriores a lastStep, de modo que un código usado no pueda repetirse.
// Devuelve el paso que coincidió.
func verifyTOTP(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	if !validTOTPFormat(code) {
		return 0, false
	}
	current := now.Unix() / totpPeriod
	matched := int64(0)
	found := false
	// Se recorren todos los pasos sin cortar el ciclo para no filtrar cuál coincidió por tiempo de respuesta.
	for offset := int64(-totpWindow); offset <= totpWindow; offset++ {
		step := current + offset
		if step <= lastStep {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(totpCode(secret, step)), []byte(code)) == 1 && !found {
			matched, found = step, true
		}
	}
	return matched, found
}

func validTOTPFormat(code string) bool {
	if len(code) != totpDigits {
		return false
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// totpURI construye la URI otpauth:// que las apps autenticadoras leen desde el QR.
func totpURI(issuer, account string, secret []byte) string {
	label := url.PathEscape(issuer + ":" + account)
	query := url.Values{}
	query.Set("secret", encodeTOTPSecret(secret))
	query.Set("issuer", issuer)
	query.Set("algorithm", "SHA1")
	query.Set("digits", fmt.Sprint(totpDigits))
	query.Set("period", fmt.Sprint(totpPeriod))
	return "otpauth://totp/" + label + "?" + strings.ReplaceAll(query.Encode(), "+", "%20")
}
