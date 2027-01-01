package functions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

const testConfirmPath = refreshPath + "/confirmacion"

type refreshConfirmationTimeout struct {
	identityDynamoDB
	commit bool
	calls  int
}

func (d *refreshConfirmationTimeout) UpdateItem(ctx context.Context, input *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	d.calls++
	if d.commit {
		if _, err := d.identityDynamoDB.UpdateItem(ctx, input, opts...); err != nil {
			return nil, err
		}
	}
	return nil, context.DeadlineExceeded
}

func TestRefreshConfirmationIntegrationTimeout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		commit bool
	}{
		{name: "before_commit"},
		{name: "after_commit", commit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMFAHarness(t, "optional")
			h.app.RefreshEnabled = true
			h.app.PasskeyOrigins = []string{testHubOrigin}
			u := h.seedUser("confirm-timeout", "confirm-timeout@example.test", "TEST")
			if err := put(h.ctx, h.app, domain.Profile{PK: profilePermissionsPK, SK: "PFL#TEST#METADATA", Code: "TEST", Active: true}); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
			req.Header.Set("Origin", testHubOrigin)
			req.Header.Set("X-Identity-Refresh", "2")
			body, _ := json.Marshal(map[string]string{"login": u.Email, "password": testPassword})
			cookie, csrf := readRefreshHTTP(t, identityHTTP(h.app, req, string(body)))
			id, _, _ := strings.Cut(cookie.Value, ".")
			readSession := func() refreshSession {
				t.Helper()
				var session refreshSession
				if err := get(h.ctx, h.app, "AUTH_REFRESH#"+refreshDigest(id), "SESSION", &session); err != nil {
					t.Fatal(err)
				}
				return session
			}
			pending := readSession()
			if pending.Status != refreshPending || pending.ConfirmBy <= time.Now().Unix() {
				t.Fatal("el login debe persistir la generación pendiente")
			}
			active := pending
			active.Status, active.ConfirmBy = refreshActive, 0

			original := h.app.DDB
			fault := &refreshConfirmationTimeout{identityDynamoDB: original, commit: tc.commit}
			h.app.DDB = fault
			res := refreshHTTP(h.app, testConfirmPath, testHubOrigin, csrf, cookie)
			h.app.DDB = original
			requireRefreshDenial(t, res, http.StatusServiceUnavailable)
			var failure struct {
				Error apiError `json:"error"`
			}
			if err := json.Unmarshal(res.Body.Bytes(), &failure); err != nil || failure.Error.Code != "REFRESH_UNAVAILABLE" || fault.calls != 1 {
				t.Fatal("el deadline debe producir REFRESH_UNAVAILABLE tras un intento de UpdateItem")
			}
			want := pending
			if tc.commit {
				want = active
			}
			if readSession() != want {
				t.Fatal("el estado persistido tras el deadline no coincide con el resultado de la escritura")
			}

			res = refreshHTTP(h.app, testConfirmPath, testHubOrigin, csrf, cookie)
			if res.Code != http.StatusNoContent || res.Body.Len() != 0 || res.Header().Get("Cache-Control") != "no-store" || len(res.Header().Values("Set-Cookie")) != 0 {
				t.Fatalf("el reintento con el mismo par debe devolver 204 vacío, no-store y sin Set-Cookie, HTTP %d", res.Code)
			}
			if readSession() != active {
				t.Fatal("el reintento debe confirmar la misma generación y conservar su vencimiento")
			}

			next, nextCSRF := readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie))
			successor := readSession()
			if successor.Status != refreshPending || successor.TokenHash == active.TokenHash || successor.CSRFHash == active.CSRFHash || successor.ExpiresAt != active.ExpiresAt {
				t.Fatal("la renovación debe persistir una generación sucesora pendiente")
			}
			requireRefreshDenial(t, refreshHTTP(h.app, testConfirmPath, testHubOrigin, csrf, cookie), http.StatusUnauthorized)
			if readSession() != successor {
				t.Fatal("la confirmación del par anterior alteró la generación sucesora")
			}
			res = refreshHTTP(h.app, testConfirmPath, testHubOrigin, nextCSRF, next)
			if res.Code != http.StatusNoContent {
				t.Fatalf("el par sucesor debe poder confirmarse, HTTP %d", res.Code)
			}
		})
	}
}

func TestRefreshConfirmationHTTPGuards(t *testing.T) {
	a := &App{PasskeyOrigins: []string{testHubOrigin}}
	csrf, err := newChallengeID()
	if err != nil {
		t.Fatal(err)
	}
	if res := refreshHTTP(a, testConfirmPath, testHubOrigin, csrf); res.Code != 404 {
		t.Fatalf("confirmación deshabilitada: HTTP %d", res.Code)
	}
	a.RefreshEnabled = true
	cookie := &http.Cookie{Name: refreshCookieName, Value: csrf + "." + csrf}
	for _, tc := range []struct {
		origin  string
		csrf    string
		cookies []*http.Cookie
		want    int
	}{
		{testHubOrigin, csrf, nil, 401},
		{testHubOrigin, csrf, []*http.Cookie{cookie, cookie}, 401},
		{testHubOrigin, "", []*http.Cookie{cookie}, 403},
		{testOtherOrigin, csrf, []*http.Cookie{cookie}, 403},
	} {
		res := refreshHTTP(a, testConfirmPath, tc.origin, tc.csrf, tc.cookies...)
		if res.Code != tc.want || len(res.Header().Values("Set-Cookie")) != 0 || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("confirmación: HTTP %d, se esperaba %d sin cookie y con no-store", res.Code, tc.want)
		}
	}
}

func TestRefreshConfirmationIntegrationHTTP(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.app.RefreshEnabled = true
	h.app.PasskeyOrigins = []string{testHubOrigin, testOtherOrigin}
	u := h.seedUser("confirm-test", "confirm@example.test", "TEST")
	if err := put(h.ctx, h.app, domain.Profile{PK: profilePermissionsPK, SK: "PFL#TEST#METADATA", Code: "TEST", Active: true}); err != nil {
		t.Fatal(err)
	}
	login := func(mode string) (*http.Cookie, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
		req.Header.Set("Origin", testHubOrigin)
		req.Header.Set("X-Identity-Refresh", mode)
		body, _ := json.Marshal(map[string]string{"login": u.Email, "password": testPassword})
		return readRefreshHTTP(t, identityHTTP(h.app, req, string(body)))
	}
	check := func(path, origin string, cookie *http.Cookie, csrf string, want int) {
		t.Helper()
		res := refreshHTTP(h.app, path, origin, csrf, cookie)
		if res.Code != want || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: HTTP %d, se esperaba %d y no-store", path, res.Code, want)
		}
		if want == 204 && res.Body.Len() != 0 {
			t.Fatalf("%s: 204 con cuerpo", path)
		}
		cookies := res.Result().Cookies()
		if path == testRevokePath && want == 204 {
			if len(cookies) != 1 || cookies[0].MaxAge != -1 {
				t.Fatal("revocación sin borrado de cookie")
			}
		} else if len(cookies) != 0 {
			t.Fatalf("%s: cookie inesperada", path)
		}
	}

	legacy, legacyCSRF := login("1")
	check(testConfirmPath, testHubOrigin, legacy, legacyCSRF, 401)
	readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, legacyCSRF, legacy))

	cookie, csrf := login("2")
	check(testConfirmPath, testHubOrigin, cookie, "", 403) // llegaron las cabeceras sin el cuerpo
	check(testConfirmPath, testOtherOrigin, cookie, csrf, 403)
	check(testRenewPath, testHubOrigin, cookie, csrf, 401)

	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, 4)
	for range cap(results) {
		go func() {
			<-start
			results <- refreshHTTP(h.app, testConfirmPath, testHubOrigin, csrf, cookie)
		}()
	}
	close(start)
	for range cap(results) {
		res := <-results
		if res.Code != 204 || res.Body.Len() != 0 || res.Header().Get("Cache-Control") != "no-store" || len(res.Header().Values("Set-Cookie")) != 0 {
			t.Fatalf("confirmación concurrente: HTTP %d", res.Code)
		}
	}
	check(testConfirmPath, testHubOrigin, cookie, csrf, 204) // reintento tras perder el 204

	rotated := refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie)
	next, nextCSRF := readRefreshHTTP(t, rotated)
	var payload struct {
		Data struct {
			ConfirmBy int64 `json:"refreshConfirmBy"`
		} `json:"data"`
	}
	now := time.Now()
	if err := json.Unmarshal(rotated.Body.Bytes(), &payload); err != nil ||
		payload.Data.ConfirmBy <= now.Unix() || payload.Data.ConfirmBy > now.Add(refreshConfirmationWindow).Unix() ||
		next.Value == cookie.Value || nextCSRF == csrf || !next.Expires.Equal(cookie.Expires) {
		t.Fatal("la rotación debe emitir un nuevo par pendiente con vencimiento absoluto invariable")
	}
	check(testConfirmPath, testHubOrigin, cookie, csrf, 401)
	check(testConfirmPath, testHubOrigin, next, csrf, 403)
	check(testRenewPath, testHubOrigin, next, nextCSRF, 401)
	check(testRevokePath, testHubOrigin, next, nextCSRF, 204)
	check(testConfirmPath, testHubOrigin, next, nextCSRF, 401)

	expiring, expiringCSRF := login("2")
	id, _, _ := strings.Cut(expiring.Value, ".")
	var s refreshSession
	if err := get(h.ctx, h.app, "AUTH_REFRESH#"+refreshDigest(id), "SESSION", &s); err != nil {
		t.Fatal(err)
	}
	s.ConfirmBy = time.Now().Unix()
	if err := put(h.ctx, h.app, s); err != nil {
		t.Fatal(err)
	}
	check(testConfirmPath, testHubOrigin, expiring, expiringCSRF, 401)
	check(testRenewPath, testHubOrigin, expiring, expiringCSRF, 401)
	check(testRevokePath, testHubOrigin, expiring, expiringCSRF, 204)

	expired, expiredCSRF := login("2")
	check(testConfirmPath, testHubOrigin, expired, expiredCSRF, 204)
	id, _, _ = strings.Cut(expired.Value, ".")
	if err := get(h.ctx, h.app, "AUTH_REFRESH#"+refreshDigest(id), "SESSION", &s); err != nil {
		t.Fatal(err)
	}
	s.ExpiresAt = time.Now().Unix()
	if err := put(h.ctx, h.app, s); err != nil {
		t.Fatal(err)
	}
	check(testConfirmPath, testHubOrigin, expired, expiredCSRF, 401)
	check(testRenewPath, testHubOrigin, expired, expiredCSRF, 401)
}

func postConfirmationOptIn(t *testing.T, app *App, origin, path string, input any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.Header.Set("Origin", origin)
	req.Header.Set("X-Identity-Refresh", "2")
	return identityHTTP(app, req, string(body))
}

func confirmationStep(t *testing.T, res *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var payload struct {
		Data map[string]any `json:"data"`
	}
	if res.Code != http.StatusOK || len(res.Header().Values("Set-Cookie")) != 0 ||
		json.Unmarshal(res.Body.Bytes(), &payload) != nil || payload.Data["challengeId"] == nil ||
		payload.Data["token"] != nil || payload.Data["csrfToken"] != nil || payload.Data["refreshConfirmBy"] != nil {
		t.Fatalf("el desafío debe responder 200 sin credenciales de sesión, HTTP %d", res.Code)
	}
	return payload.Data
}

func requireConfirmationSuccess(t *testing.T, res *httptest.ResponseRecorder) {
	t.Helper()
	if res.Code != http.StatusNoContent || res.Body.Len() != 0 ||
		res.Header().Get("Cache-Control") != "no-store" || len(res.Header().Values("Set-Cookie")) != 0 {
		t.Fatalf("se esperaba 204 vacío, no-store y sin Set-Cookie, HTTP %d", res.Code)
	}
}

func readConfirmationSession(t *testing.T, h *mfaHarness, cookie *http.Cookie) refreshSession {
	t.Helper()
	id, _, _ := strings.Cut(cookie.Value, ".")
	var session refreshSession
	if err := get(h.ctx, h.app, "AUTH_REFRESH#"+refreshDigest(id), "SESSION", &session); err != nil {
		t.Fatal(err)
	}
	return session
}

func requirePendingConfirmation(t *testing.T, h *mfaHarness, res *httptest.ResponseRecorder) (*http.Cookie, string) {
	t.Helper()
	cookie, csrf := readRefreshHTTP(t, res)
	var payload struct {
		Data struct {
			ConfirmBy int64 `json:"refreshConfirmBy"`
		} `json:"data"`
	}
	session := readConfirmationSession(t, h, cookie)
	now := time.Now()
	if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil ||
		session.Status != refreshPending || session.ConfirmBy != payload.Data.ConfirmBy ||
		session.ConfirmBy <= now.Unix() || session.ConfirmBy > now.Add(refreshConfirmationWindow).Unix() {
		t.Fatal("la emisión debe anunciar el plazo de la generación pendiente persistida")
	}
	return cookie, csrf
}

func TestRefreshConfirmationIntegrationFactors(t *testing.T) {
	for _, factor := range []string{"totp", "passkey"} {
		t.Run(factor, func(t *testing.T) {
			var h *mfaHarness
			origin := testHubOrigin
			if factor == "passkey" {
				h = newPasskeyHarness(t)
				origin = testOrigin
			} else {
				h = newMFAHarness(t, "required")
				h.app.PasskeyOrigins = []string{origin}
			}
			h.app.RefreshEnabled = true
			u := h.seedUser("confirm-factor", "confirm-factor@example.test", "TEST")
			if err := put(h.ctx, h.app, domain.Profile{PK: profilePermissionsPK, SK: "PFL#TEST#METADATA", Code: "TEST", Active: true}); err != nil {
				t.Fatal(err)
			}

			var proof map[string]any
			if factor == "passkey" {
				auth := newSoftAuthenticator(t)
				status, _, code := h.registerPasskey(t, u.ID, auth, "Teléfono")
				wantStatus(t, "registro", status, http.StatusOK, code)
				step := confirmationStep(t, postConfirmationOptIn(t, h.app, origin, "/auth/mfa/passkey/opciones", map[string]bool{"passwordless": true}))
				proof = map[string]any{"challengeId": step["challengeId"], "passkey": auth.assert(t, step["options"].(map[string]any), u.ID)}
			} else {
				step := confirmationStep(t, postConfirmationOptIn(t, h.app, origin, "/auth/login", map[string]string{"login": u.Email, "password": testPassword}))
				secret, ok := step["secret"].(string)
				if step["step"] != "mfa-setup" || !ok || secret == "" {
					t.Fatal("se esperaba un desafío de enrolamiento TOTP")
				}
				proof = map[string]any{"challengeId": step["challengeId"], "code": currentCode(secret, 0)}
			}

			completed := postConfirmationOptIn(t, h.app, origin, "/auth/mfa/verificar", proof)
			cookie, csrf := requirePendingConfirmation(t, h, completed)
			requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, origin, csrf, cookie), http.StatusUnauthorized)
			requireConfirmationSuccess(t, refreshHTTP(h.app, testConfirmPath, origin, csrf, cookie))
			requirePendingConfirmation(t, h, refreshHTTP(h.app, testRenewPath, origin, csrf, cookie))
		})
	}
}

type refreshConfirmationInterleave struct {
	identityDynamoDB
	before func()
	err    error
}

func (d *refreshConfirmationInterleave) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	d.before()
	out, err := d.identityDynamoDB.UpdateItem(ctx, in, opts...)
	d.err = err
	return out, err
}

func TestRefreshConfirmationIntegrationCASAfterRotation(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.app.RefreshEnabled = true
	h.app.PasskeyOrigins = []string{testHubOrigin}
	u := h.seedUser("confirm-cas", "confirm-cas@example.test", "TEST")
	if err := put(h.ctx, h.app, domain.Profile{PK: profilePermissionsPK, SK: "PFL#TEST#METADATA", Code: "TEST", Active: true}); err != nil {
		t.Fatal(err)
	}
	login := postConfirmationOptIn(t, h.app, testHubOrigin, "/auth/login", map[string]string{"login": u.Email, "password": testPassword})
	cookie, csrf := requirePendingConfirmation(t, h, login)
	requireConfirmationSuccess(t, refreshHTTP(h.app, testConfirmPath, testHubOrigin, csrf, cookie))

	var next *http.Cookie
	var nextCSRF string
	var successor refreshSession
	original := h.app.DDB
	hook := &refreshConfirmationInterleave{identityDynamoDB: original, before: func() {
		// El reintento ya leyó la generación activa. Rotar antes de enviar su CAS.
		h.app.DDB = original
		rotated := refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie)
		next, nextCSRF = requirePendingConfirmation(t, h, rotated)
		successor = readConfirmationSession(t, h, next)
	}}
	h.app.DDB = hook
	requireRefreshDenial(t, refreshHTTP(h.app, testConfirmPath, testHubOrigin, csrf, cookie), http.StatusUnauthorized)
	var conflict *types.ConditionalCheckFailedException
	if !errors.As(hook.err, &conflict) {
		t.Fatalf("DynamoDB debía rechazar el CAS obsoleto, error %v", hook.err)
	}
	if readConfirmationSession(t, h, next) != successor {
		t.Fatal("el CAS obsoleto alteró la generación sucesora")
	}
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, nextCSRF, next), http.StatusUnauthorized)
	requireConfirmationSuccess(t, refreshHTTP(h.app, testConfirmPath, testHubOrigin, nextCSRF, next))
}
