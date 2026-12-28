//go:build e2e

package functions

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

// TestE2EServer levanta el handler real de api-identity sobre HTTP para pruebas de punta a punta con un
// navegador. Solo se compila con `-tags e2e`. Simula lo único que en producción hace el authorizer:
// validar el JWT y publicar el userId en el contexto. Se detiene al crearse el archivo E2E_STOP_FILE.
//
//	MFA_DYNAMODB_LOCAL_ENDPOINT=http://127.0.0.1:18000 E2E_ORIGIN=http://localhost:4397 \
//	  go test -tags e2e -run TestE2EServer -timeout 30m ./functions
func TestE2EServer(t *testing.T) {
	origin := os.Getenv("E2E_ORIGIN")
	if origin == "" {
		t.Skip("E2E_ORIGIN no está definido")
	}
	stopFile := envOr("E2E_STOP_FILE", "/tmp/e2e-stop")
	readyFile := envOr("E2E_READY_FILE", "/tmp/e2e-ready")
	_ = os.Remove(stopFile)
	_ = os.Remove(readyFile)

	h := newMFAHarness(t, os.Getenv("E2E_MFA_POLICY"))
	h.app.PasskeyRPID, h.app.PasskeyRPName, h.app.PasskeyOrigins = "localhost", "Indómito Hub (e2e)", []string{origin}
	h.seedUser("u1", "op@example.com", "OPE")
	h.seedUser("admin", "admin@example.com", "ADMIN")
	// Un módulo de inicio visible para los perfiles de prueba, para que la aplicación cargue como en producción.
	for _, profile := range []string{"OPE", "ADMIN"} {
		must(t, put(h.ctx, h.app, map[string]any{"pk": profilePermissionsPK, "sk": "PFL#" + profile + "#" + appPK + "#LV1#HOME", "moduleCode": "HOME", "allowances": []string{"r"}}))
	}
	must(t, put(h.ctx, h.app, map[string]any{"pk": appPK, "sk": appPK + "#LV1#HOME", "code": "HOME", "title": "Inicio", "category": "General", "path": "/inicio", "icon": "icon-[tabler--home]", "order": 1, "active": true, "level": "LV1", "endpoints": []string{}}))
	once.Do(func() {})
	instance = h.app

	public := map[string]bool{"/auth/login": true, "/auth/mfa/verificar": true, "/auth/mfa/passkey/opciones": true}
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req := events.APIGatewayV2HTTPRequest{RawPath: r.URL.Path, Body: string(body), Headers: map[string]string{}}
		req.RequestContext.HTTP.Method = r.Method
		req.RequestContext.HTTP.SourceIP = "127.0.0.1"
		if !public[r.URL.Path] {
			userID, ok := e2eAuthorize(h.app.secret, r.Header.Get("Authorization"))
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"Unauthorized"}`))
				return
			}
			req.RequestContext.Authorizer = &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{"userId": userID}}
		}
		res, _ := Handle(r.Context(), req)
		for k, v := range res.Headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write([]byte(res.Body))
	})
	srv := &http.Server{Addr: "127.0.0.1:18090", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.ListenAndServe() }()
	defer func() { _ = srv.Close() }()

	_ = os.WriteFile(readyFile, []byte("ready"), 0o600)
	deadline := time.Now().Add(25 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(stopFile); err == nil {
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// e2eAuthorize valida un JWT HS256 firmado por signToken y devuelve el userId del cuerpo.
func e2eAuthorize(secret, header string) (string, bool) {
	token := strings.TrimPrefix(header, "Bearer ")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal([]byte(base64.RawURLEncoding.EncodeToString(mac.Sum(nil))), []byte(parts[2])) {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	var payload struct {
		Body struct {
			UserID string `json:"userId"`
		} `json:"body"`
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.Exp < time.Now().Unix() || payload.Body.UserID == "" {
		return "", false
	}
	return payload.Body.UserID, true
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
