package functions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

const (
	testHubOrigin   = "https://hub.example.test"
	testOtherOrigin = "https://other.example.test"
	testRenewPath   = refreshPath + "/renovacion"
	testRevokePath  = refreshPath + "/revocacion"
)

// identityHTTP convierte los encabezados y las cookies como API Gateway HTTP API v2.
func identityHTTP(a *App, r *http.Request, body string) *httptest.ResponseRecorder {
	event := events.APIGatewayV2HTTPRequest{RawPath: r.URL.Path, Body: body, Headers: make(map[string]string)}
	event.RequestContext.HTTP.Method = r.Method
	for name, values := range r.Header {
		if name == "Cookie" {
			event.Cookies = values
		} else {
			event.Headers[strings.ToLower(name)] = strings.Join(values, ",")
		}
	}
	res, err := handleIdentity(r.Context(), a, event)
	if err != nil {
		panic(err)
	}
	out := httptest.NewRecorder()
	for name, value := range res.Headers {
		out.Header().Set(name, value)
	}
	for _, cookie := range res.Cookies {
		out.Header().Add("Set-Cookie", cookie)
	}
	out.WriteHeader(res.StatusCode)
	_, _ = out.WriteString(res.Body)
	return out
}

func refreshHTTP(a *App, path, origin, csrf string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.Header.Set("Origin", origin)
	req.Header.Set("X-CSRF-Token", csrf)
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	return identityHTTP(a, req, "")
}

func TestRefreshHTTPDeniesByDefault(t *testing.T) {
	csrf, err := newChallengeID()
	if err != nil {
		t.Fatal(err)
	}
	a := &App{PasskeyOrigins: []string{testHubOrigin}}
	for _, path := range []string{testRenewPath, testRevokePath} {
		if res := refreshHTTP(a, path, testHubOrigin, csrf); res.Code != 404 || len(res.Header().Values("Set-Cookie")) != 0 {
			t.Fatalf("%s deshabilitada: HTTP %d", path, res.Code)
		}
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
		{testHubOrigin + ", " + testHubOrigin, csrf, []*http.Cookie{cookie}, 403},
	} {
		res := refreshHTTP(a, testRenewPath, tc.origin, tc.csrf, tc.cookies...)
		if res.Code != tc.want || len(res.Header().Values("Set-Cookie")) != 0 || res.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("denegación: HTTP %d, se esperaba %d sin cookie y con no-store", res.Code, tc.want)
		}
	}

	req := httptest.NewRequest(http.MethodPost, testRenewPath, nil)
	req.Header.Set("Origin", testHubOrigin)
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Authorization", "Bearer token-publico-sintetico")
	if res := identityHTTP(a, req, ""); res.Code != 401 {
		t.Fatalf("bearer público: HTTP %d", res.Code)
	}

	req = httptest.NewRequest(http.MethodGet, testRenewPath, nil)
	if res := identityHTTP(a, req, ""); res.Code != 404 {
		t.Fatalf("método incorrecto: HTTP %d", res.Code)
	}
}

func readRefreshHTTP(t *testing.T, res *httptest.ResponseRecorder) (*http.Cookie, string) {
	t.Helper()
	if res.Code != 200 || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("sesión: HTTP %d, se esperaba 200 y no-store", res.Code)
	}
	cookies := res.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies: %d", len(cookies))
	}
	c := cookies[0]
	if c.Name != refreshCookieName || c.Path != refreshPath || c.Domain != "" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteNoneMode || !c.Expires.After(time.Now()) {
		t.Fatal("atributos de cookie incorrectos")
	}
	var payload struct {
		Data struct {
			Token     string `json:"token"`
			ExpiresIn int    `json:"expiresIn"`
			CSRF      string `json:"csrfToken"`
		} `json:"data"`
	}
	if json.Unmarshal(res.Body.Bytes(), &payload) != nil || strings.Count(payload.Data.Token, ".") != 2 || payload.Data.ExpiresIn != 28800 || !validRefreshValue(payload.Data.CSRF) || strings.Contains(res.Body.String(), c.Value) {
		t.Fatal("contrato de sesión incorrecto")
	}
	return c, payload.Data.CSRF
}

func TestRefreshIntegrationHTTP(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.app.RefreshEnabled = true
	h.app.PasskeyOrigins = []string{testHubOrigin, testOtherOrigin}
	u := h.seedUser("refresh-test", "refresh@example.test", "TEST")
	if err := put(h.ctx, h.app, domain.Profile{PK: profilePermissionsPK, SK: "PFL#TEST#METADATA", Code: "TEST", Active: true}); err != nil {
		t.Fatal(err)
	}
	loginRequest := func(withRefresh bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
		req.Header.Set("Origin", testHubOrigin)
		if withRefresh {
			req.Header.Set("X-Identity-Refresh", "1")
		}
		body, _ := json.Marshal(map[string]string{"login": u.Email, "password": testPassword})
		return identityHTTP(h.app, req, string(body))
	}
	legacy := loginRequest(false)
	if legacy.Code != 200 || len(legacy.Header().Values("Set-Cookie")) != 0 || strings.Contains(legacy.Body.String(), "csrfToken") {
		t.Fatal("cambió el contrato del login existente")
	}

	cookie, csrf := readRefreshHTTP(t, loginRequest(true))
	otherCookie, otherCSRF := readRefreshHTTP(t, loginRequest(true))
	for _, res := range []*httptest.ResponseRecorder{
		refreshHTTP(h.app, testRenewPath, testOtherOrigin, csrf, cookie),
		refreshHTTP(h.app, testRenewPath, testHubOrigin, otherCSRF, cookie),
		refreshHTTP(h.app, testRevokePath, testHubOrigin, otherCSRF, cookie),
	} {
		if res.Code != 403 || len(res.Header().Values("Set-Cookie")) != 0 {
			t.Fatalf("control de alcance: HTTP %d", res.Code)
		}
	}

	rotated, rotatedCSRF := readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie))
	descendant, descendantCSRF := readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, rotatedCSRF, rotated))
	if rotated.Value == cookie.Value || rotatedCSRF == csrf || !rotated.Expires.Equal(cookie.Expires) {
		t.Fatal("rotación sin credenciales nuevas o con cambio de vencimiento")
	}
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, otherCSRF, cookie), 403)
	descendant, descendantCSRF = readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, descendantCSRF, descendant))
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie), 401)
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, rotatedCSRF, rotated), 401)
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, descendantCSRF, descendant), 401)
	otherCookie, otherCSRF = readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, otherCSRF, otherCookie))

	racingCookie, racingCSRF := readRefreshHTTP(t, loginRequest(true))
	var winner *httptest.ResponseRecorder
	interceptRefreshCommit(t, h.app, func() {
		winner = refreshHTTP(h.app, testRenewPath, testHubOrigin, racingCSRF, racingCookie)
	})
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, racingCSRF, racingCookie), 401)
	successor, successorCSRF := readRefreshHTTP(t, winner)
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, successorCSRF, successor), 401)

	id, _, _ := strings.Cut(racingCookie.Value, ".")
	if _, err := getIdentityItem(h.ctx, h.app, "AUTH_REFRESH#"+refreshDigest(id), "SESSION"); !errors.Is(err, errIdentityItemMissing) {
		t.Fatalf("la familia reutilizada sigue persistida: %v", err)
	}

	conflicted, conflictedCSRF := readRefreshHTTP(t, loginRequest(true))
	id, oldToken, _ := strings.Cut(conflicted.Value, ".")
	pk := "AUTH_REFRESH#" + refreshDigest(id)
	hook := &refreshCommitHook{
		identityDynamoDB: h.app.DDB,
		deleteConflicts:  1,
		commitError: &types.TransactionCanceledException{CancellationReasons: []types.CancellationReason{
			{Code: aws.String("TransactionConflict")},
		}},
	}
	h.app.DDB = hook
	hook.afterRead = func(input *dynamodb.GetItemInput) {
		if !reflect.DeepEqual(input.Key, identityKey(pk, "SPENT#"+refreshDigest(oldToken))) {
			return
		}
		if !aws.ToBool(input.ConsistentRead) {
			t.Fatal("la reconciliación exige lectura consistente")
		}
		hook.afterRead = nil
		winner = refreshHTTP(h.app, testRenewPath, testHubOrigin, conflictedCSRF, conflicted)
		readRefreshHTTP(t, winner)
	}
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, conflictedCSRF, conflicted), 401)
	if hook.deleteConflicts != 0 {
		t.Fatal("no se inyectó el conflicto durante el borrado de la familia")
	}
	successor, successorCSRF = readRefreshHTTP(t, winner)
	if _, err := getIdentityItem(h.ctx, h.app, pk, "SESSION"); !errors.Is(err, errIdentityItemMissing) {
		t.Fatalf("la familia en conflicto sigue persistida: %v", err)
	}
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, successorCSRF, successor), 401)

	id, _, _ = strings.Cut(otherCookie.Value, ".")
	pk = "AUTH_REFRESH#" + refreshDigest(id)
	before, err := getIdentityItem(h.ctx, h.app, pk, "SESSION")
	if err != nil {
		t.Fatal(err)
	}
	hook.commitError = &types.TransactionConflictException{}
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, otherCSRF, otherCookie), 503)
	after, err := getIdentityItem(h.ctx, h.app, pk, "SESSION")
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("el conflicto sin consumo alteró la sesión: %v", err)
	}
	otherCookie, otherCSRF = readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, otherCSRF, otherCookie))

	revoked, revokedCSRF := readRefreshHTTP(t, loginRequest(true))
	res := refreshHTTP(h.app, testRevokePath, testHubOrigin, revokedCSRF, revoked)
	cleared := res.Result().Cookies()
	if res.Code != 204 || res.Body.Len() != 0 || res.Header().Get("Cache-Control") != "no-store" || len(cleared) != 1 || cleared[0].MaxAge != -1 || cleared[0].Path != refreshPath {
		t.Fatalf("revocación: HTTP %d o cookie de borrado inválida", res.Code)
	}
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, revokedCSRF, revoked), 401)

	id, _, _ = strings.Cut(otherCookie.Value, ".")
	_, err = h.app.DDB.UpdateItem(context.Background(), &dynamodb.UpdateItemInput{
		TableName: &h.app.Table, Key: userKeyForRefreshTest(id),
		UpdateExpression:          aws.String("SET expiresAt = :past"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":past": numberValue(time.Now().Add(-time.Minute).Unix())},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res = refreshHTTP(h.app, testRenewPath, testHubOrigin, otherCSRF, otherCookie); res.Code != 401 {
		t.Fatalf("sesión vencida: HTTP %d", res.Code)
	}

	cookie, csrf = readRefreshHTTP(t, loginRequest(true))
	u.Active = false
	if err := put(h.ctx, h.app, u); err != nil {
		t.Fatal(err)
	}
	if res = refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie); res.Code != 401 {
		t.Fatalf("cuenta inactiva: HTTP %d", res.Code)
	}
}

func userKeyForRefreshTest(id string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: "AUTH_REFRESH#" + refreshDigest(id)},
		"sk": &types.AttributeValueMemberS{Value: "SESSION"},
	}
}

func TestRefreshHTTPResponse(t *testing.T) {
	expires := time.Now().Add(time.Hour).Unix()
	cookie := refreshCookie("opaque", expires)
	res, err := refreshResponse(map[string]any{"token": "header.payload.signature", "expiresIn": 28800}, cookie, refreshDigest("csrf"))
	if err != nil {
		t.Fatal(err)
	}
	httpRes := httptest.NewRecorder()
	httpRes.Header().Set("Cache-Control", res.Headers["cache-control"])
	for _, cookie := range res.Cookies {
		httpRes.Header().Add("Set-Cookie", cookie)
	}
	httpRes.WriteHeader(res.StatusCode)
	_, _ = httpRes.WriteString(res.Body)
	got, _ := readRefreshHTTP(t, httpRes)
	if got.Value != "opaque" || got.Expires.Unix() != expires {
		t.Fatal("la cookie cambió al emitir la respuesta")
	}
}

func TestRefreshIntegrationRequiresCompletedMFA(t *testing.T) {
	h := newMFAHarness(t, "required")
	h.app.RefreshEnabled = true
	h.app.PasskeyOrigins = []string{testHubOrigin, testOtherOrigin}
	u := h.seedUser("refresh-mfa", "mfa@example.test", "TEST")
	if err := put(h.ctx, h.app, domain.Profile{PK: profilePermissionsPK, SK: "PFL#TEST#METADATA", Code: "TEST", Active: true}); err != nil {
		t.Fatal(err)
	}
	call := func(path, origin string, input map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("X-Identity-Refresh", "1")
		body, _ := json.Marshal(input)
		return identityHTTP(h.app, req, string(body))
	}
	start := call("/auth/login", testHubOrigin, map[string]string{"login": u.Email, "password": testPassword})
	var payload struct {
		Data struct {
			Step        string `json:"step"`
			ChallengeID string `json:"challengeId"`
			Secret      string `json:"secret"`
			Token       string `json:"token"`
			CSRF        string `json:"csrfToken"`
		} `json:"data"`
	}
	if json.Unmarshal(start.Body.Bytes(), &payload) != nil || start.Code != 200 || payload.Data.Step != "mfa-setup" || payload.Data.Secret == "" || payload.Data.Token != "" || payload.Data.CSRF != "" || len(start.Header().Values("Set-Cookie")) != 0 {
		t.Fatal("el paso MFA pendiente no debe emitir sesión")
	}
	params := map[string]string{"challengeId": payload.Data.ChallengeID, "code": currentCode(payload.Data.Secret, 0)}
	if res := call("/auth/mfa/verificar", testOtherOrigin, params); res.Code != 400 || len(res.Header().Values("Set-Cookie")) != 0 {
		t.Fatalf("segundo factor fuera del origen del desafío: HTTP %d", res.Code)
	}
	var winner *httptest.ResponseRecorder
	interceptRefreshCommit(t, h.app, func() {
		winner = call("/auth/mfa/verificar", testHubOrigin, params)
	})
	loser := call("/auth/mfa/verificar", testHubOrigin, params)
	if loser.Code != 400 || len(loser.Result().Cookies()) != 0 {
		t.Fatalf("confirmación concurrente perdedora: HTTP %d", loser.Code)
	}
	cookie, csrf := readRefreshHTTP(t, winner)
	var completed struct {
		Data struct {
			RecoveryCodes []string `json:"recoveryCodes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(winner.Body.Bytes(), &completed); err != nil {
		t.Fatal(err)
	}
	codes := completed.Data.RecoveryCodes
	if len(codes) == 0 || !slices.Equal(hashRecoveryCodes(h.key, codes), h.user(u.ID).MFA.RecoveryHashes) {
		t.Fatal("los códigos persistidos corresponden a la confirmación ganadora")
	}
	readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie))
}

func requireRefreshDenial(t *testing.T, res *httptest.ResponseRecorder, status int) {
	t.Helper()
	if res.Code != status || res.Header().Get("Cache-Control") != "no-store" || len(res.Result().Cookies()) != 0 || strings.Contains(res.Body.String(), `"token"`) {
		t.Fatalf("denegación: HTTP %d, se esperaba %d sin credenciales y con no-store", res.Code, status)
	}
}

type refreshCommitHook struct {
	identityDynamoDB
	deleteConflicts int
	before          func()
	after           func()
	commitError     error
	afterRead       func(*dynamodb.GetItemInput)
	failQuery       bool
	failOpen        bool
}

func (d *refreshCommitHook) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if before := d.before; before != nil {
		d.before = nil
		before()
	}
	if d.commitError != nil {
		err := d.commitError
		d.commitError = nil
		return nil, err
	}
	if d.failOpen {
		for _, item := range in.TransactItems {
			if item.Put == nil {
				continue
			}
			pk, ok := item.Put.Item["pk"].(*types.AttributeValueMemberS)
			if ok && strings.HasPrefix(pk.Value, "AUTH_REFRESH#") {
				return nil, errors.New("injected refresh storage failure")
			}
		}
	}
	out, err := d.identityDynamoDB.TransactWriteItems(ctx, in, opts...)
	if err == nil && d.after != nil {
		d.after()
	}
	return out, err
}

func (d *refreshCommitHook) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if d.deleteConflicts > 0 {
		d.deleteConflicts--
		return nil, &types.TransactionConflictException{}
	}
	return d.identityDynamoDB.DeleteItem(ctx, in, opts...)
}

func (d *refreshCommitHook) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	out, err := d.identityDynamoDB.GetItem(ctx, in, opts...)
	if d.afterRead != nil {
		d.afterRead(in)
	}
	return out, err
}

func (d *refreshCommitHook) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if d.failQuery {
		return nil, errors.New("injected permission read failure")
	}
	return d.identityDynamoDB.Query(ctx, in, opts...)
}

func TestRefreshIntegrationReturnsSuccessorWhenPostCommitReadWouldFail(t *testing.T) {
	h := newMFAHarness(t, "optional")
	h.app.RefreshEnabled = true
	h.app.PasskeyOrigins = []string{testHubOrigin}
	u := h.seedUser("refresh-commit", "commit@example.test", "TEST")
	if err := put(h.ctx, h.app, domain.Profile{PK: "PROFILES", SK: "PROFILE#TEST", Code: "TEST", Active: true}); err != nil {
		t.Fatal(err)
	}
	if err := put(h.ctx, h.app, domain.Permission{PK: "PROFILE#TEST", SK: "MODULE#TEST", ModuleCode: "TEST", Allowances: []string{"r"}}); err != nil {
		t.Fatal(err)
	}
	if err := put(h.ctx, h.app, domain.Module{PK: "MODULES", SK: "MODULE#TEST", Code: "TEST", Active: true, Endpoints: []string{"/test"}}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	req.Header.Set("Origin", testHubOrigin)
	req.Header.Set("X-Identity-Refresh", "1")
	body, _ := json.Marshal(map[string]string{"login": u.Email, "password": testPassword})
	cookie, csrf := readRefreshHTTP(t, identityHTTP(h.app, req, string(body)))

	original := h.app.DDB
	hook := &refreshCommitHook{identityDynamoDB: original, failQuery: true}
	h.app.DDB = hook
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie), http.StatusServiceUnavailable)
	hook.failQuery = false
	committed := false
	hook.after = func() {
		committed = true
		hook.failQuery = true
	}
	next, nextCSRF := readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie))
	if !committed || next.Value == cookie.Value || nextCSRF == csrf {
		t.Fatal("la rotación confirmada debe entregar la cookie y el CSRF sucesores")
	}
	h.app.DDB = original
	cookie, csrf = readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, nextCSRF, next))

	interceptRefreshCommit(t, h.app, func() {
		// La primera fila canónica desplaza a todos los permisos legacy.
		req := httptest.NewRequest(http.MethodPut, "/iam/perfiles/TEST/permisos", nil)
		res := identityHTTP(h.app, req, `[{"moduleCode":"TEST","allowances":[]}]`)
		if res.Code != http.StatusOK {
			t.Fatalf("guardado del primer permiso canónico: HTTP %d: %s", res.Code, res.Body)
		}
	})
	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie), http.StatusServiceUnavailable)
	readRefreshHTTP(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie))
}

func interceptRefreshCommit(t *testing.T, a *App, before func()) {
	t.Helper()
	original := a.DDB
	a.DDB = &refreshCommitHook{identityDynamoDB: original, before: before}
	t.Cleanup(func() { a.DDB = original })
}

func TestRefreshIntegrationAuthorityChangesBeforeCommit(t *testing.T) {
	for _, tc := range []struct {
		name          string
		open          bool
		pk, sk, field string
		value         types.AttributeValue
	}{
		{"apertura cuenta desactivada", true, "USER#authority-test", "IDENTITY", "active", &types.AttributeValueMemberBOOL{Value: false}},
		{"renovación cambio de perfil", false, "USER#authority-test", "IDENTITY", "profileCode", &types.AttributeValueMemberS{Value: "OTHER"}},
		{"renovación perfil desactivado", false, profilePermissionsPK, "PFL#TEST#METADATA", "active", &types.AttributeValueMemberBOOL{Value: false}},
		{"apertura permiso retirado", true, profilePermissionsPK, "PFL#TEST#" + appPK + "#LV1#TEST", "allowances", &types.AttributeValueMemberL{}},
		{"renovación módulo desactivado", false, appPK, appPK + "#LV1#TEST", "active", &types.AttributeValueMemberBOOL{Value: false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMFAHarness(t, "optional")
			h.app.RefreshEnabled = true
			h.app.PasskeyOrigins = []string{testHubOrigin}
			u := h.seedUser("authority-test", "authority@example.test", "TEST")
			if err := put(h.ctx, h.app, domain.Profile{PK: profilePermissionsPK, SK: "PFL#TEST#METADATA", Code: "TEST", Active: true}); err != nil {
				t.Fatal(err)
			}
			if err := put(h.ctx, h.app, domain.Permission{PK: profilePermissionsPK, SK: "PFL#TEST#" + appPK + "#LV1#TEST", ModuleCode: "TEST", Allowances: []string{"r"}}); err != nil {
				t.Fatal(err)
			}
			if err := put(h.ctx, h.app, domain.Module{PK: appPK, SK: appPK + "#LV1#TEST", Code: "TEST", Active: true, Endpoints: []string{"/test"}}); err != nil {
				t.Fatal(err)
			}
			login := func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
				req.Header.Set("Origin", testHubOrigin)
				req.Header.Set("X-Identity-Refresh", "1")
				body, _ := json.Marshal(map[string]string{"login": u.Email, "password": testPassword})
				return identityHTTP(h.app, req, string(body))
			}
			request := login
			if !tc.open {
				cookie, csrf := readRefreshHTTP(t, login())
				request = func() *httptest.ResponseRecorder {
					return refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie)
				}
			}
			interceptRefreshCommit(t, h.app, func() {
				_, err := h.app.DDB.UpdateItem(h.ctx, &dynamodb.UpdateItemInput{
					TableName: &h.app.Table, Key: identityKey(tc.pk, tc.sk),
					UpdateExpression:          aws.String("SET #field = :value"),
					ExpressionAttributeNames:  map[string]string{"#field": tc.field},
					ExpressionAttributeValues: map[string]types.AttributeValue{":value": tc.value},
				})
				if err != nil {
					t.Fatal(err)
				}
			})
			res := request()
			if tc.open {
				if res.Code != 401 || len(res.Result().Cookies()) != 0 || strings.Contains(res.Body.String(), `"token"`) {
					t.Fatalf("apertura con autoridad obsoleta: HTTP %d", res.Code)
				}
			} else {
				requireRefreshDenial(t, res, 401)
			}
		})
	}
}

func TestRefreshIntegrationPreservesRecoveryCodesOnOpenFailure(t *testing.T) {
	h := newMFAHarness(t, "required")
	h.app.RefreshEnabled = true
	h.app.PasskeyOrigins = []string{testHubOrigin}
	u := h.seedUser("refresh-enroll", "enroll@example.test", "TEST")
	if err := put(h.ctx, h.app, domain.Profile{PK: profilePermissionsPK, SK: "PFL#TEST#METADATA", Code: "TEST", Active: true}); err != nil {
		t.Fatal(err)
	}
	call := func(path string, input map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("Origin", testHubOrigin)
		req.Header.Set("X-Identity-Refresh", "1")
		body, _ := json.Marshal(input)
		return identityHTTP(h.app, req, string(body))
	}
	start := call("/auth/login", map[string]string{"login": u.Email, "password": testPassword})
	var setup struct {
		Data struct {
			Secret, ChallengeID string
		}
	}
	if err := json.Unmarshal(start.Body.Bytes(), &setup); err != nil || start.Code != http.StatusOK || setup.Data.Secret == "" {
		t.Fatalf("inicio de alta: HTTP %d", start.Code)
	}
	h.app.DDB = &refreshCommitHook{identityDynamoDB: h.app.DDB, failOpen: true}
	input := map[string]string{"challengeId": setup.Data.ChallengeID, "code": currentCode(setup.Data.Secret, 0)}
	res := call("/auth/mfa/verificar", input)
	var result struct {
		Data struct {
			Step, Token, CSRFToken string
			RecoveryCodes          []string
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil || res.Code != http.StatusOK ||
		result.Data.Step != "mfa-enrolled" || result.Data.Token != "" || result.Data.CSRFToken != "" ||
		len(res.Result().Cookies()) != 0 || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("alta confirmada sin sesión: HTTP %d", res.Code)
	}
	stored := h.user(u.ID)
	if !stored.MFAEnabled() || len(result.Data.RecoveryCodes) == 0 ||
		!slices.Equal(hashRecoveryCodes(h.key, result.Data.RecoveryCodes), stored.MFA.RecoveryHashes) {
		t.Fatal("el alta debe entregar los códigos correspondientes a los hashes persistidos")
	}
	if replay := call("/auth/mfa/verificar", input); replay.Code != http.StatusBadRequest ||
		strings.Contains(replay.Body.String(), "recoveryCodes") {
		t.Fatalf("el desafío consumido no debe devolver códigos: HTTP %d", replay.Code)
	}
}

func TestRefreshIntegrationLegacyTOTPEnrollment(t *testing.T) {
	h := newMFAHarness(t, "required")
	u := h.seedUser("legacy-enroll", "legacy-enroll@example.test", "TEST")
	interceptRefreshCommit(t, h.app, func() {
		t.Fatal("el alta TOTP tradicional no requiere una transacción")
	})
	call := func(path string, input map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("X-Identity-Refresh", "1")
		body, _ := json.Marshal(input)
		return identityHTTP(h.app, req, string(body))
	}
	start := call("/auth/login", map[string]string{"login": u.Email, "password": testPassword})
	var setup struct {
		Data struct {
			Step, Secret, ChallengeID string
		}
	}
	if err := json.Unmarshal(start.Body.Bytes(), &setup); err != nil || start.Code != http.StatusOK ||
		setup.Data.Step != "mfa-setup" || setup.Data.Secret == "" {
		t.Fatalf("inicio de alta tradicional: HTTP %d", start.Code)
	}
	input := map[string]string{"challengeId": setup.Data.ChallengeID, "code": currentCode(setup.Data.Secret, 0)}
	res := call("/auth/mfa/verificar", input)
	var result struct {
		Data struct {
			Token, CSRFToken string
			RecoveryCodes    []string
		}
	}
	if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil || res.Code != http.StatusOK ||
		result.Data.Token == "" || result.Data.CSRFToken != "" || len(res.Result().Cookies()) != 0 ||
		len(result.Data.RecoveryCodes) != recoveryCodeCount {
		t.Fatalf("alta tradicional: HTTP %d", res.Code)
	}
	stored := h.user(u.ID)
	if !stored.MFAEnabled() || !slices.Equal(hashRecoveryCodes(h.key, result.Data.RecoveryCodes), stored.MFA.RecoveryHashes) {
		t.Fatal("el factor y los códigos de recuperación deben quedar guardados")
	}
	if replay := call("/auth/mfa/verificar", input); replay.Code != http.StatusBadRequest {
		t.Fatalf("reutilización del desafío tradicional: HTTP %d", replay.Code)
	}
}

type refreshQueryStub struct {
	identityDynamoDB
	query func(*dynamodb.QueryInput) (*dynamodb.QueryOutput, error)
}

func (d refreshQueryStub) Query(_ context.Context, input *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return d.query(input)
}

func TestRefreshPermissionQueryPaginatesConsistently(t *testing.T) {
	first := identityKey(appPK, "FIRST")
	last := identityKey(appPK, "LAST")
	calls := 0
	ddb := refreshQueryStub{query: func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
		calls++
		if !aws.ToBool(input.ConsistentRead) {
			t.Fatal("la consulta de permisos requiere consistencia fuerte en todas las páginas")
		}
		switch calls {
		case 1:
			if len(input.ExclusiveStartKey) != 0 {
				t.Fatal("la primera página no requiere cursor")
			}
			return &dynamodb.QueryOutput{Items: []map[string]types.AttributeValue{first}, LastEvaluatedKey: first}, nil
		case 2:
			if !reflect.DeepEqual(input.ExclusiveStartKey, first) {
				t.Fatal("la segunda página debe continuar desde el cursor devuelto")
			}
			return &dynamodb.QueryOutput{Items: []map[string]types.AttributeValue{last}}, nil
		default:
			return nil, errors.New("consulta posterior a la última página")
		}
	}}
	rows, err := readRefreshPermissionRows(t.Context(), &App{DDB: ddb, Table: "users"}, appPK, "")
	if err != nil || !reflect.DeepEqual(rows, []map[string]types.AttributeValue{first, last}) {
		t.Fatalf("lectura paginada: %v, %v", rows, err)
	}
}

type refreshCatalogStub struct {
	refreshQueryStub
	items map[string]map[string]types.AttributeValue
}

func (d refreshCatalogStub) GetItem(_ context.Context, input *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	pk := input.Key["pk"].(*types.AttributeValueMemberS).Value
	sk := input.Key["sk"].(*types.AttributeValueMemberS).Value
	return &dynamodb.GetItemOutput{Item: d.items[pk+"/"+sk]}, nil
}

func (d refreshCatalogStub) UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	return &dynamodb.UpdateItemOutput{}, nil
}

func TestRefreshLoginWithoutCatalogRevisionHTTP(t *testing.T) {
	const email = "catalog-admin@example.test"
	hash, err := protectPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	marshal := func(value any) map[string]types.AttributeValue {
		t.Helper()
		item, err := attributevalue.MarshalMap(value)
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	items := map[string]map[string]types.AttributeValue{
		"LOGIN#" + domain.NormalizeLogin(email) + "/IDENTITY": marshal(domain.LoginAlias{UserID: "admin"}),
		"USER#admin/IDENTITY":                        marshal(domain.User{ID: "admin", Email: email, ProfileCode: "ADMIN", Active: true, PasswordHash: hash}),
		profilePermissionsPK + "/PFL#ADMIN#METADATA": marshal(domain.Profile{Code: "ADMIN", Active: true}),
	}
	partitions := make(map[string][]map[string]types.AttributeValue)
	for i := range 50 {
		code := fmt.Sprintf("MODULE-%03d", i)
		sk := appPK + "#LV1#" + code
		partitions[appPK] = append(partitions[appPK], marshal(domain.Module{PK: appPK, SK: sk, Code: code, Active: true, Order: i}))
		partitions[profilePermissionsPK] = append(partitions[profilePermissionsPK], marshal(domain.Permission{
			PK: profilePermissionsPK, SK: "PFL#ADMIN#" + sk, ModuleCode: code, Allowances: []string{"r"},
		}))
	}
	ddb := refreshCatalogStub{items: items, refreshQueryStub: refreshQueryStub{
		query: func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			pk := input.ExpressionAttributeValues[":pk"].(*types.AttributeValueMemberS).Value
			return &dynamodb.QueryOutput{Items: partitions[pk]}, nil
		},
	}}
	app := &App{DDB: ddb, Table: "users", MFAPolicy: "optional", RefreshEnabled: true, PasskeyOrigins: []string{testHubOrigin}}
	app.secretOnce.Do(func() { app.secret = "secreto-jwt-de-prueba-secreto-jwt-de-prueba" })
	req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	req.Header.Set("Origin", testHubOrigin)
	body, err := json.Marshal(map[string]string{"login": email, "password": testPassword})
	if err != nil {
		t.Fatal(err)
	}
	legacy := identityHTTP(app, req, string(body))
	if legacy.Code != http.StatusOK || !strings.Contains(legacy.Body.String(), `"token":"`) || len(legacy.Result().Cookies()) != 0 {
		t.Fatalf("ingreso tradicional: HTTP %d, se esperaba 200 con JWT y sin cookie", legacy.Code)
	}

	req.Header.Set("X-Identity-Refresh", "1")
	denied := identityHTTP(app, req, string(body))
	requireRefreshDenial(t, denied, http.StatusServiceUnavailable)
	var payload envelope
	if err := json.Unmarshal(denied.Body.Bytes(), &payload); err != nil ||
		payload.Error == nil || payload.Error.Code != "REFRESH_UNAVAILABLE" || payload.Data != nil {
		t.Fatalf("se esperaba solo el error REFRESH_UNAVAILABLE: %s", denied.Body)
	}
}

func TestDeleteProfileConflictHTTP(t *testing.T) {
	db := refreshCatalogStub{refreshQueryStub: refreshQueryStub{
		query: func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			if input.ExpressionAttributeValues[":pk"].(*types.AttributeValueMemberS).Value == "USERS" {
				return &dynamodb.QueryOutput{}, nil
			}
			return &dynamodb.QueryOutput{Items: []map[string]types.AttributeValue{
				identityKey(profilePermissionsPK, "PFL#TEST#METADATA"),
				identityKey(profilePermissionsPK, "PFL#TEST#APP#TEST"),
			}}, nil
		},
	}}
	hook := &refreshCommitHook{identityDynamoDB: db, commitError: &types.TransactionConflictException{}}
	res := identityHTTP(&App{DDB: hook}, httptest.NewRequest(http.MethodDelete, "/iam/perfiles/TEST", nil), "")
	var payload envelope
	if hook.commitError != nil || res.Code != 500 || json.Unmarshal(res.Body.Bytes(), &payload) != nil ||
		payload.Data != nil || payload.Error == nil || payload.Error.Code != "INTERNAL_ERROR" {
		t.Fatalf("borrado en conflicto: HTTP %d %s", res.Code, res.Body)
	}
}

func TestDeleteProfileIntegrationAtomicHTTP(t *testing.T) {
	h := newMFAHarness(t, "optional")
	profile := domain.Profile{PK: profilePermissionsPK, SK: "PFL#DELETE_TEST#METADATA", Code: "DELETE_TEST"}
	permission := domain.Permission{PK: profilePermissionsPK, SK: "PFL#DELETE_TEST#APP#TEST", ModuleCode: "TEST"}
	for _, row := range []any{profile, permission} {
		if err := put(h.ctx, h.app, row); err != nil {
			t.Fatal(err)
		}
	}
	readRows := func() []map[string]types.AttributeValue {
		t.Helper()
		rows, err := readRefreshPermissionRows(h.ctx, h.app, profilePermissionsPK, "PFL#DELETE_TEST#")
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	revision := func() string {
		t.Helper()
		item, err := getIdentityItem(h.ctx, h.app, permissionRevisionPK, permissionRevisionSK)
		if err != nil {
			t.Fatal(err)
		}
		return item["revision"].(*types.AttributeValueMemberN).Value
	}
	remove := func() *httptest.ResponseRecorder {
		return identityHTTP(h.app, httptest.NewRequest(http.MethodDelete, "/iam/perfiles/DELETE_TEST", nil), "")
	}
	assertFailure := func() {
		t.Helper()
		res := remove()
		var payload envelope
		if res.Code != 500 || json.Unmarshal(res.Body.Bytes(), &payload) != nil ||
			payload.Data != nil || payload.Error == nil || payload.Error.Code != "INTERNAL_ERROR" {
			t.Fatalf("borrado fallido: HTTP %d %s", res.Code, res.Body)
		}
	}
	rows, version := readRows(), revision()
	h.app.DDB = &refreshCommitHook{identityDynamoDB: h.app.DDB, commitError: &types.TransactionConflictException{}}
	assertFailure()
	if !reflect.DeepEqual(readRows(), rows) || revision() != version {
		t.Fatal("el conflicto dejó cambios parciales")
	}

	interceptRefreshCommit(t, h.app, func() {
		if err := put(h.ctx, h.app, domain.Module{PK: appPK, SK: "MODULE#OTHER", Code: "OTHER"}); err != nil {
			t.Fatal(err)
		}
	})
	assertFailure()
	if !reflect.DeepEqual(readRows(), rows) || revision() != "3" {
		t.Fatal("la revisión concurrente debe conservarse junto con todas las filas del perfil")
	}
	res := remove()
	if res.Code != 200 || res.Body.String() != `{"data":{"deleted":true}}` || len(readRows()) != 0 || revision() != "4" {
		t.Fatalf("borrado confirmado: HTTP %d %s", res.Code, res.Body)
	}
}

func TestProfileAssignmentIntegrationAtomicHTTP(t *testing.T) {
	h := newMFAHarness(t, "optional")
	checkProfileAssignmentInterleavings(t, h.app)
}

func TestProfileAssignmentAtomicHTTP(t *testing.T) {
	db := &profileAssignmentDB{refreshCatalogStub: refreshCatalogStub{items: make(map[string]map[string]types.AttributeValue)}}
	db.query = func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
		if !aws.ToBool(input.ConsistentRead) {
			t.Fatal("la consulta de borrado debe ser consistente")
		}
		pk := input.ExpressionAttributeValues[":pk"].(*types.AttributeValueMemberS).Value
		prefix, _ := input.ExpressionAttributeValues[":sk"].(*types.AttributeValueMemberS)
		out := &dynamodb.QueryOutput{}
		for key, item := range db.items {
			if strings.HasPrefix(key, pk+"/") && (prefix == nil || strings.HasPrefix(key, pk+"/"+prefix.Value)) {
				out.Items = append(out.Items, item)
			}
		}
		return out, nil
	}
	checkProfileAssignmentInterleavings(t, &App{DDB: db, Table: "test-table"})
}

type profileAssignmentDB struct {
	refreshCatalogStub
}

func (d *profileAssignmentDB) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	pk := in.Item["pk"].(*types.AttributeValueMemberS).Value
	sk := in.Item["sk"].(*types.AttributeValueMemberS).Value
	d.items[pk+"/"+sk] = in.Item
	return &dynamodb.PutItemOutput{}, nil
}

func (d *profileAssignmentDB) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	keyOf := func(attrs map[string]types.AttributeValue) string {
		return attrs["pk"].(*types.AttributeValueMemberS).Value + "/" + attrs["sk"].(*types.AttributeValueMemberS).Value
	}
	revisionKey := permissionRevisionPK + "/" + permissionRevisionSK
	revision := d.items[revisionKey]
	reasons := make([]types.CancellationReason, len(in.TransactItems))
	for i, op := range in.TransactItems {
		failed := false
		switch {
		case op.ConditionCheck != nil:
			check := op.ConditionCheck
			if aws.ToString(check.ConditionExpression) != "attribute_exists(pk)" {
				return nil, errors.New("unsupported profile condition")
			}
			failed = d.items[keyOf(check.Key)] == nil
		case op.Put != nil:
			if condition := aws.ToString(op.Put.ConditionExpression); condition != "" {
				if condition != "attribute_not_exists(pk)" {
					return nil, errors.New("unsupported Put condition")
				}
				failed = d.items[keyOf(op.Put.Item)] != nil
			}
		case op.Update != nil:
			update := op.Update
			if key := keyOf(update.Key); key != revisionKey {
				row := d.items[key]
				for _, term := range strings.Split(aws.ToString(update.ConditionExpression), " AND ") {
					switch {
					case term == "attribute_exists(pk)":
						failed = failed || row == nil
					case strings.HasPrefix(term, "attribute_not_exists("):
						name := strings.TrimSuffix(strings.TrimPrefix(term, "attribute_not_exists("), ")")
						failed = failed || row[update.ExpressionAttributeNames[name]] != nil
					default:
						name, value, ok := strings.Cut(term, " = ")
						if !ok || update.ExpressionAttributeNames[name] == "" || update.ExpressionAttributeValues[value] == nil {
							return nil, errors.New("unsupported identity condition")
						}
						failed = failed || !reflect.DeepEqual(row[update.ExpressionAttributeNames[name]], update.ExpressionAttributeValues[value])
					}
				}
				break
			}
			if aws.ToString(update.UpdateExpression) != "ADD #revision :one" {
				return nil, errors.New("unsupported revision update")
			}
			switch aws.ToString(update.ConditionExpression) {
			case "attribute_not_exists(pk)":
				failed = revision != nil
			case "attribute_exists(pk) AND #f0 = :v0":
				failed = !reflect.DeepEqual(revision["revision"], update.ExpressionAttributeValues[":v0"])
			case "":
			default:
				return nil, errors.New("unsupported revision condition")
			}
		}
		if failed {
			reasons[i].Code = aws.String("ConditionalCheckFailed")
			return nil, &types.TransactionCanceledException{CancellationReasons: reasons}
		}
	}
	for _, op := range in.TransactItems {
		switch {
		case op.Put != nil:
			d.items[keyOf(op.Put.Item)] = op.Put.Item
		case op.Delete != nil:
			delete(d.items, keyOf(op.Delete.Key))
		case op.Update != nil:
			update := op.Update
			if key := keyOf(update.Key); key != revisionKey {
				expression, ok := strings.CutPrefix(aws.ToString(update.UpdateExpression), "SET ")
				if !ok {
					return nil, errors.New("unsupported identity update")
				}
				row := make(map[string]types.AttributeValue)
				for name, value := range d.items[key] {
					row[name] = value
				}
				for _, assignment := range strings.Split(expression, ", ") {
					name, value, ok := strings.Cut(assignment, " = ")
					if !ok || update.ExpressionAttributeNames[name] == "" || update.ExpressionAttributeValues[value] == nil {
						return nil, errors.New("unsupported identity assignment")
					}
					row[update.ExpressionAttributeNames[name]] = update.ExpressionAttributeValues[value]
				}
				d.items[key] = row
				break
			}
			var version int64
			if v := revision["revision"]; v != nil {
				if err := attributevalue.Unmarshal(v, &version); err != nil {
					return nil, err
				}
			}
			d.items[revisionKey] = identityKey(permissionRevisionPK, permissionRevisionSK)
			d.items[revisionKey]["revision"] = numberValue(version + 1)
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func checkProfileAssignmentInterleavings(t *testing.T, app *App) {
	t.Helper()
	ctx := context.Background()
	baseDB := app.DDB
	for _, assignmentFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("assignment-first=%t", assignmentFirst), func(t *testing.T) {
			app.DDB = baseDB
			code := "TARGET"
			if !assignmentFirst {
				code = "LEGACY_TARGET"
			}
			// La asignación al perfil legado y su borrado usan el mismo protocolo.
			profile := domain.Profile{PK: "PROFILES", SK: "PROFILE#" + code, Code: code}
			if assignmentFirst {
				profile.PK, profile.SK = profilePermissionsPK, "PFL#"+code+"#METADATA"
			}
			if err := put(ctx, app, profile); err != nil {
				t.Fatal(err)
			}
			assign := func() *httptest.ResponseRecorder {
				return identityHTTP(app, httptest.NewRequest(http.MethodPost, "/iam/usuarios", nil),
					`{"id":"`+code+`","name":"Race","email":"`+code+`@example.test","rut":"`+code+`-4","profileCode":"`+code+`","password":"password-de-prueba"}`)
			}
			var mfa *domain.UserMFA
			if assignmentFirst {
				mfa = &domain.UserMFA{TOTP: &domain.TOTPFactor{SecretEnc: "fixture", LastStep: 42}}
				existing := domain.User{
					PK: "USER#" + code, SK: "IDENTITY", ID: code, Name: "Nombre anterior",
					Email: "old@example.test", RUT: "old-4", ProfileCode: "OLD",
					Active: true, PasswordHash: "fixture", MFA: mfa,
				}
				if err := put(ctx, app, existing); err != nil {
					t.Fatal(err)
				}
				assign = func() *httptest.ResponseRecorder {
					return identityHTTP(app, httptest.NewRequest(http.MethodPatch, "/iam/usuarios/"+code, nil),
						`{"name":"Race","email":"`+code+`@example.test","rut":"`+code+`-4","profileCode":"`+code+`"}`)
				}
			}
			remove := func() *httptest.ResponseRecorder {
				return identityHTTP(app, httptest.NewRequest(http.MethodDelete, "/iam/perfiles/"+code, nil), "")
			}
			assertError := func(res *httptest.ResponseRecorder, status int, code string) {
				t.Helper()
				var payload envelope
				if res.Code != status || json.Unmarshal(res.Body.Bytes(), &payload) != nil ||
					payload.Data != nil || payload.Error == nil || payload.Error.Code != code {
					t.Fatalf("HTTP %d %s", res.Code, res.Body)
				}
			}
			var winner *httptest.ResponseRecorder
			if assignmentFirst {
				interceptRefreshCommit(t, app, func() { winner = assign() })
				assertError(remove(), 500, "INTERNAL_ERROR")
				assertError(remove(), 409, "PROFILE_HAS_USERS")
			} else {
				interceptRefreshCommit(t, app, func() { winner = remove() })
				assertError(assign(), 400, "VALIDATION_ERROR")
				if winner == nil || winner.Body.String() != `{"data":{"deleted":true}}` {
					t.Fatal("se esperaba la confirmación de borrado")
				}
				assertError(assign(), 400, "VALIDATION_ERROR")
			}
			if winner == nil || winner.Code != http.StatusOK {
				t.Fatalf("la primera transacción debía confirmarse: %v", winner)
			}
			assertRow := func(pk, sk string, exists bool) {
				t.Helper()
				_, err := getIdentityItem(ctx, app, pk, sk)
				if (exists && err != nil) || (!exists && !errors.Is(err, errIdentityItemMissing)) {
					t.Fatalf("%s/%s, existe=%t: %v", pk, sk, exists, err)
				}
			}
			assertRow(profile.PK, profile.SK, assignmentFirst)
			assertRow("USER#"+code, "IDENTITY", assignmentFirst)
			assertRow("USERS", "USER#"+code, assignmentFirst)
			assertRow("LOGIN#"+domain.NormalizeLogin(code+"@example.test"), "IDENTITY", assignmentFirst)
			assertRow("LOGIN#"+domain.NormalizeLogin(code+"-4"), "IDENTITY", assignmentFirst)
			assertRow(userProfilesPK, "UPL#USR#"+strings.ToLower(code)+"@example.test#"+appPK+"#PFL#"+code, assignmentFirst)
			if assignmentFirst {
				var user, projection domain.User
				if err := get(ctx, app, "USER#"+code, "IDENTITY", &user); err != nil || !reflect.DeepEqual(user.MFA, mfa) {
					t.Fatalf("se esperaba conservar el factor TOTP: %v", err)
				}
				if err := get(ctx, app, "USERS", "USER#"+code, &projection); err != nil || projection.MFA != nil {
					t.Fatalf("la proyección debe omitir el factor TOTP: %v", err)
				}
			}
		})
	}
}

func TestRefreshIntegrationAdminCatalog(t *testing.T) {
	for _, tc := range []struct {
		name    string
		allowed int
		padding string
	}{
		{name: "catálogo representativo", allowed: 32},
		{name: "catálogo paginado con revisión", allowed: 60, padding: strings.Repeat("x", 16*1024)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMFAHarness(t, "optional")
			h.app.RefreshEnabled = true
			h.app.PasskeyOrigins = []string{testHubOrigin}
			u := h.seedUser("catalog-admin", "catalog-admin@example.test", "ADMIN")
			seed := func(item any) {
				t.Helper()
				if err := put(h.ctx, h.app, item); err != nil {
					t.Fatal(err)
				}
			}
			seed(domain.Profile{PK: profilePermissionsPK, SK: "PFL#ADMIN#METADATA", Code: "ADMIN", Active: true})
			for i := range 110 {
				code := fmt.Sprintf("MODULE-%03d", i)
				sk := appPK + "#LV1#" + code
				seed(struct {
					domain.Module
					Padding string `dynamodbav:"testPadding"`
				}{domain.Module{PK: appPK, SK: sk, Code: code, Active: true, Order: i}, tc.padding})
				if i >= 110-tc.allowed {
					seed(domain.Permission{PK: profilePermissionsPK, SK: "PFL#ADMIN#" + sk, ModuleCode: code, Allowances: []string{"r"}})
				}
			}
			assertPermissions := func(res *httptest.ResponseRecorder, count int) {
				t.Helper()
				var payload struct {
					Data struct {
						Permissions []permissionView `json:"permissions"`
					} `json:"data"`
				}
				if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
					t.Fatal(err)
				}
				permissions := payload.Data.Permissions
				if len(permissions) != count {
					t.Fatalf("se esperaban %d permisos, se recibieron %d", count, len(permissions))
				}
				for i, permission := range permissions {
					if permission.Module.Code != fmt.Sprintf("MODULE-%03d", 110-tc.allowed+i) || !slices.Equal(permission.Allowances, []string{"r"}) {
						t.Fatalf("permiso inesperado en la posición %d: %+v", i, permission)
					}
				}
			}

			req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
			req.Header.Set("Origin", testHubOrigin)
			req.Header.Set("X-Identity-Refresh", "1")
			body, _ := json.Marshal(map[string]string{"login": u.Email, "password": testPassword})
			res := identityHTTP(h.app, req, string(body))
			cookie, csrf := readRefreshHTTP(t, res)
			assertPermissions(res, tc.allowed)

			if tc.padding != "" {
				interceptRefreshCommit(t, h.app, func() {
					seed(domain.Module{PK: appPK, SK: appPK + "#LV1#MODULE-109", Code: "MODULE-109", Active: false})
				})
				requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie), http.StatusServiceUnavailable)
				res = refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie)
				readRefreshHTTP(t, res)
				assertPermissions(res, tc.allowed-1)

				// Un catálogo que supera el límite requiere una revisión válida.
				if err := deleteItem(h.ctx, h.app, permissionRevisionPK, permissionRevisionSK); err != nil {
					t.Fatal(err)
				}
				requireRefreshDenial(t, identityHTTP(h.app, req, string(body)), http.StatusServiceUnavailable)
				return
			}

			res = refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie)
			readRefreshHTTP(t, res)
			assertPermissions(res, tc.allowed)
		})
	}
}

func TestRefreshIntegrationWithPaymentIAMScript(t *testing.T) {
	endpoint := os.Getenv("MFA_DYNAMODB_LOCAL_ENDPOINT")
	if endpoint == "" {
		t.Skip("MFA_DYNAMODB_LOCAL_ENDPOINT no está definido")
	}
	if !regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]+$`).MatchString(endpoint) {
		t.Fatal("el script de prueba requiere un endpoint HTTP en 127.0.0.1 con puerto explícito")
	}
	awsCLI, err := exec.LookPath("aws")
	if err != nil {
		t.Fatal(err)
	}
	h := newMFAHarness(t, "optional")
	h.app.RefreshEnabled = true
	h.app.PasskeyOrigins = []string{testHubOrigin}
	u := h.seedUser("script-test", "script@example.test", "ADMIN")
	const moduleSK = appPK + "#LV1#ADM#LV2#CONFIGURATION"
	const permissionSK = "PFL#ADMIN#" + moduleSK
	admin := domain.Permission{PK: profilePermissionsPK, SK: permissionSK, ModuleCode: "CONFIGURATION", ParentCode: "ADM", Allowances: []string{"r"}}
	for _, item := range []any{
		domain.Profile{PK: profilePermissionsPK, SK: "PFL#ADMIN#METADATA", Code: "ADMIN", Active: true},
		domain.Module{PK: appPK, SK: appPK + "#LV1#ADM", Code: "ADM", Level: "LV1", Active: true},
		domain.Permission{PK: profilePermissionsPK, SK: "PFL#ADMIN#" + appPK + "#LV1#ADM", ModuleCode: "ADM", Allowances: []string{"r"}},
		admin,
		domain.Module{PK: appPK, SK: moduleSK, Code: "CONFIGURATION", Level: "LV2", ParentCode: "ADM", Active: true, Endpoints: []string{"/existing"}},
	} {
		if err := put(h.ctx, h.app, item); err != nil {
			t.Fatal(err)
		}
	}

	// Solo se simula el descubrimiento de la tabla. La CLI ejecuta las operaciones
	// DynamoDB reales. La primera escritura permite inyectar una carrera.
	dir := t.TempDir()
	wrapper := `#!/bin/bash
set -euo pipefail
if [[ "$1 $2" == "cloudformation describe-stacks" ]]; then
  printf '%s\n' "$TEST_TABLE"
  exit 0
fi
[[ "$1" == dynamodb ]]
args=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --profile) shift 2 ;;
    *) args+=("$1"); shift ;;
  esac
done
if [[ "${args[1]}" == transact-write-items && ! -e "$TEST_RACE_MARKER" ]]; then
  if [[ "$TEST_RACE" == delete-admin ]]; then
    "$TEST_AWS" --endpoint-url "$TEST_ENDPOINT" dynamodb delete-item \
      --region us-east-1 --table-name "$TEST_TABLE" --key "$TEST_ADMIN_KEY"
  else
    "$TEST_AWS" --endpoint-url "$TEST_ENDPOINT" "${args[@]}"
  fi
  touch "$TEST_RACE_MARKER"
fi
exec "$TEST_AWS" --endpoint-url "$TEST_ENDPOINT" "${args[@]}"
`
	if err := os.WriteFile(filepath.Join(dir, "aws"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	script := "../../../scripts/configure-payment-master-access-iam-dev.sh"
	req := httptest.NewRequest(http.MethodPost, "/auth/login", nil)
	req.Header.Set("Origin", testHubOrigin)
	req.Header.Set("X-Identity-Refresh", "1")
	body, _ := json.Marshal(map[string]string{"login": u.Email, "password": testPassword})
	cookie, csrf := readRefreshHTTP(t, identityHTTP(h.app, req, string(body)))

	type permissionRevision struct {
		Revision int `dynamodbav:"revision"`
	}
	var before permissionRevision
	if err := get(h.ctx, h.app, permissionRevisionPK, permissionRevisionSK, &before); err != nil {
		t.Fatal(err)
	}

	adminKey, err := json.Marshal(map[string]map[string]string{
		"pk": {"S": profilePermissionsPK}, "sk": {"S": permissionSK},
	})
	if err != nil {
		t.Fatal(err)
	}
	runScript := func(race string) (string, error) {
		cmd := exec.Command("/bin/bash", script)
		cmd.Env = []string{
			"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"TEST_TABLE=" + h.app.Table,
			"TEST_ENDPOINT=" + endpoint,
			"TEST_AWS=" + awsCLI,
			"TEST_RACE=" + race,
			"TEST_RACE_MARKER=" + filepath.Join(dir, race),
			"TEST_ADMIN_KEY=" + string(adminKey),
			"AWS_MAX_ATTEMPTS=1",
			"AWS_CONFIG_FILE=/dev/null",
			"AWS_SHARED_CREDENTIALS_FILE=/dev/null",
			"AWS_ACCESS_KEY_ID=x",
			"AWS_SECRET_ACCESS_KEY=x",
			"AWS_EC2_METADATA_DISABLED=true",
		}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if out, err := runScript("delete-admin"); err == nil || !strings.Contains(out, "permiso ADMIN existente") {
		t.Fatalf("se esperaba un error al eliminar ADMIN concurrentemente: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "delete-admin")); err != nil {
		t.Fatal(err)
	}
	var module domain.Module
	var after permissionRevision
	if err := get(h.ctx, h.app, appPK, moduleSK, &module); err != nil {
		t.Fatal(err)
	}
	if err := get(h.ctx, h.app, permissionRevisionPK, permissionRevisionSK, &after); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(module.Endpoints, []string{"/existing"}) || after.Revision != before.Revision {
		t.Fatalf("rollback incompleto: endpoints=%v revisión inicial=%d final=%d",
			module.Endpoints, before.Revision, after.Revision)
	}
	if err := put(h.ctx, h.app, admin); err != nil {
		t.Fatal(err)
	}
	if err := get(h.ctx, h.app, permissionRevisionPK, permissionRevisionSK, &before); err != nil {
		t.Fatal(err)
	}

	interceptRefreshCommit(t, h.app, func() {
		if out, err := runScript("winner"); err != nil {
			t.Fatalf("script de acceso maestro contra DynamoDB Local: %v\n%s", err, out)
		}
	})

	requireRefreshDenial(t, refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie), http.StatusServiceUnavailable)
	var permission domain.Permission
	if err := get(h.ctx, h.app, appPK, moduleSK, &module); err != nil {
		t.Fatal(err)
	}
	if err := get(h.ctx, h.app, profilePermissionsPK, permissionSK, &permission); err != nil {
		t.Fatal(err)
	}
	if err := get(h.ctx, h.app, permissionRevisionPK, permissionRevisionSK, &after); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(module.Endpoints, []string{"/existing", "/configuracion/acceso-maestro"}) ||
		!slices.Equal(permission.Allowances, []string{"c", "r", "u", "d"}) || after.Revision != before.Revision+1 {
		t.Fatalf("estado tras el conflicto: endpoints=%v permisos=%v revisión inicial=%d final=%d; se esperaba un aumento de 1",
			module.Endpoints, permission.Allowances, before.Revision, after.Revision)
	}
	res := refreshHTTP(h.app, testRenewPath, testHubOrigin, csrf, cookie)
	readRefreshHTTP(t, res)
	var payload struct {
		Data struct {
			Permissions []permissionView `json:"permissions"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(payload.Data.Permissions, func(view permissionView) bool {
		return view.Module.Code == "CONFIGURATION" &&
			slices.Equal(view.Module.Endpoints, module.Endpoints) &&
			slices.Equal(view.Allowances, permission.Allowances)
	}) {
		t.Fatalf("HTTP %d sin el permiso CONFIGURATION actualizado", res.Code)
	}
}

func TestIAMScriptCancellation(t *testing.T) {
	dir := t.TempDir()
	// El doble nunca invoca AWS. El contador registra solo la escritura que falla.
	wrapper := `#!/bin/bash
set -eu
[[ "$AWS_PAGER" == "" ]]
for arg in "$@"; do [[ "$arg" != --no-cli-pager ]] || exit 90; done
case "$1 $2" in
  "cloudformation describe-stacks") echo test-table ;;
  "dynamodb transact-get-items")
    [[ "$AWS_MAX_ATTEMPTS" == 1 ]]
    echo read >> "${TEST_WRITES}.reads"
    printf '%s\n' "$4" > "${TEST_WRITES}.projection"
    if [[ -n "${TEST_READ_ERROR:-}" ]]; then
      printf '%s\n' "$TEST_READ_ERROR" >&2
      exit 255
    fi
    echo '{"Responses":[{},{}]}' ;;
  "dynamodb get-item")
    case "$TEST_SCRIPT" in
      payment-master-access) echo '{"Item":{"pk":{"S":"test"}}}' ;;
      *) if [[ -f "$TEST_WRITES" ]]; then echo 1; else echo 0; fi ;;
    esac ;;
  "dynamodb transact-write-items")
    # Catálogo ejecuta una transacción inicial independiente.
    if [[ "$TEST_SCRIPT" == service-catalog && ! -e "$TEST_SEED" ]]; then
      touch "$TEST_SEED"
    else
      [[ "$AWS_MAX_ATTEMPTS" == 1 ]]
      if [[ ! -e "$TEST_WRITES" ]]; then
        echo write >> "$TEST_WRITES"
        printf '%s\n' "$TEST_ERROR" >&2
        exit 255
      fi
      echo write >> "$TEST_WRITES"
    fi ;;
  *) exit 91 ;;
esac
`
	for name, content := range map[string]string{"aws": wrapper, "sleep": "#!/bin/bash\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, script := range []struct {
		name, accepted, empty, invalid string
		writes                         int
	}{
		{"meet", "ConditionalCheckFailed, None, None", "None, None, None", "ConditionalCheckFailed, ValidationError, None", 2},
		{"meeting-hosts", "ConditionalCheckFailed, None", "None, None", "ConditionalCheckFailed, ValidationError", 1},
		{"payment-master-access", "ConditionalCheckFailed, None, None", "None, None, None", "ConditionalCheckFailed, None, ValidationError", 2},
		{"service-catalog", "ConditionalCheckFailed, None", "None, None", "ConditionalCheckFailed, ValidationError", 1},
	} {
		for _, cli := range []struct{ name, prefix, suffix string }{
			{"v1", "", ""},
			{"v2", "", " (reached max retries: 0)"},
			{"v2-error-prefix", "aws: [ERROR]: ", ""},
			{"leading-whitespace", "\n \t\naws: [ERROR]: ", ""},
		} {
			diagnostic := func(reasons string) string {
				return cli.prefix + "An error occurred (TransactionCanceledException) when calling the TransactWriteItems operation" +
					cli.suffix + ": Transaction cancelled, please refer cancellation reasons for specific reasons [" + reasons + "]"
			}
			for _, tc := range []struct {
				name, message string
				writes        int
				ok            bool
			}{
				{"conditional", diagnostic(script.accepted), script.writes, true},
				{"unrelated-prefix", "warning\n" + diagnostic(script.accepted), 1, false},
				{"all-none", diagnostic(script.empty), 1, false},
				{"validation", diagnostic(script.invalid), 1, false},
				{"wrong-operation", strings.Replace(diagnostic(script.accepted), "TransactWriteItems", "GetItem", 1), 1, false},
				{"wrong-message", strings.Replace(diagnostic(script.accepted), "Transaction cancelled", "Unexpected failure", 1), 1, false},
				{"wrong-count", diagnostic(script.accepted + ", None"), 1, false},
			} {
				t.Run(script.name+"/"+cli.name+"/"+tc.name, func(t *testing.T) {
					state := t.TempDir()
					file := "configure-" + script.name + "-iam-dev.sh"
					cmd := exec.Command("/bin/bash", filepath.Join("../../../scripts", file))
					writesPath := filepath.Join(state, "writes")
					cmd.Env = []string{
						"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
						"TEST_SCRIPT=" + script.name,
						"TEST_WRITES=" + writesPath,
						"TEST_SEED=" + filepath.Join(state, "seed"),
						"TEST_ERROR=" + tc.message,
					}
					out, err := cmd.CombinedOutput()
					if (err == nil) != tc.ok || (!tc.ok && !strings.Contains(string(out), strings.TrimSpace(tc.message))) {
						t.Fatalf("resultado inesperado: %v\n%s", err, out)
					}
					writes, err := os.ReadFile(writesPath)
					if err != nil || strings.Count(string(writes), "write\n") != tc.writes {
						t.Fatalf("se esperaban %d escrituras, se obtuvo %q (%v)", tc.writes, writes, err)
					}
				})
			}
		}
	}
	for _, tc := range []struct {
		name, diagnostic string
		reads            int
	}{
		{"direct-conflict", "\nAn error occurred (TransactionConflictException) when calling the TransactGetItems operation: ongoing transaction", 3},
		{"positional-conflict", "\n aws: [ERROR]: An error occurred (TransactionCanceledException) when calling the TransactGetItems operation (reached max retries: 0): Transaction cancelled, please refer cancellation reasons for specific reasons [None, TransactionConflict]", 3},
		{"validation", "An error occurred (TransactionCanceledException) when calling the TransactGetItems operation: Transaction cancelled, please refer cancellation reasons for specific reasons [TransactionConflict, ValidationError]", 1},
		{"access-denied", "An error occurred (AccessDeniedException) when calling the TransactGetItems operation: denied", 1},
	} {
		t.Run("meet/read/"+tc.name, func(t *testing.T) {
			writesPath := filepath.Join(t.TempDir(), "writes")
			cmd := exec.Command("/bin/bash", "../../../scripts/configure-meet-iam-dev.sh")
			cmd.Env = []string{
				"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"TEST_WRITES=" + writesPath,
				"TEST_READ_ERROR=" + tc.diagnostic,
			}
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 255 || !strings.Contains(string(out), tc.diagnostic) {
				t.Fatalf("error de lectura inesperado: %v, %s", err, out)
			}
			reads, err := os.ReadFile(writesPath + ".reads")
			if err != nil || strings.Count(string(reads), "read\n") != tc.reads {
				t.Fatalf("se esperaban %d lecturas, se obtuvo %q (%v)", tc.reads, reads, err)
			}
			if _, err := os.Stat(writesPath); !os.IsNotExist(err) {
				t.Fatalf("el error de lectura debía impedir la escritura: %v", err)
			}
			projection, err := os.ReadFile(writesPath + ".projection")
			if err != nil {
				t.Fatal(err)
			}
			var items []struct {
				Get struct {
					ProjectionExpression     string
					ExpressionAttributeNames map[string]string
				}
			}
			if err := json.Unmarshal(projection, &items); err != nil || len(items) != 2 {
				t.Fatalf("lectura proyectada inválida: %s (%v)", projection, err)
			}
			expected := [][]string{
				{"active", "category", "code", "endpoints", "icon", "level", "order", "parentCode", "path", "pk", "title"},
				{"allowances", "moduleCode", "parentCode", "pk"},
			}
			for i, item := range items {
				var fields []string
				for _, alias := range strings.Split(item.Get.ProjectionExpression, ", ") {
					fields = append(fields, item.Get.ExpressionAttributeNames[alias])
				}
				slices.Sort(fields)
				if !slices.Equal(fields, expected[i]) {
					t.Fatalf("proyección %d: %v", i, fields)
				}
			}
		})
	}
}

type refreshRevocationStub struct {
	refreshCatalogStub
	deleted *dynamodb.DeleteItemInput
}

func (d *refreshRevocationStub) DeleteItem(_ context.Context, input *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	pk := input.Key["pk"].(*types.AttributeValueMemberS).Value
	sk := input.Key["sk"].(*types.AttributeValueMemberS).Value
	delete(d.items, pk+"/"+sk)
	d.deleted = input
	return &dynamodb.DeleteItemOutput{}, nil
}

func TestRefreshConflictHTTP(t *testing.T) {
	id, token, csrf := refreshDigest("id"), refreshDigest("token"), refreshDigest("csrf")
	for _, consumed := range []bool{false, true} {
		t.Run(fmt.Sprintf("consumed=%t", consumed), func(t *testing.T) {
			u := domain.User{ID: "admin", ProfileCode: "ADMIN", Active: true}
			app := &App{Table: "users", RefreshEnabled: true, PasskeyOrigins: []string{testHubOrigin}}
			app.secretOnce.Do(func() { app.secret = "secreto-jwt-de-prueba-secreto-jwt-de-prueba" })
			s := refreshSession{
				PK: "AUTH_REFRESH#" + refreshDigest(id), SK: "SESSION", UserID: u.ID,
				Authority: refreshAuthority(app, u), TokenHash: refreshDigest(token), CSRFHash: refreshDigest(csrf),
				Origin: testHubOrigin, ExpiresAt: time.Now().Add(time.Hour).Unix(),
			}
			items := make(map[string]map[string]types.AttributeValue)
			for key, value := range map[string]any{
				s.PK + "/SESSION":                            s,
				"USER#admin/IDENTITY":                        u,
				profilePermissionsPK + "/PFL#ADMIN#METADATA": domain.Profile{Code: "ADMIN", Active: true},
			} {
				item, err := attributevalue.MarshalMap(value)
				if err != nil {
					t.Fatal(err)
				}
				items[key] = item
			}
			db := &refreshRevocationStub{refreshCatalogStub: refreshCatalogStub{
				items: items,
				refreshQueryStub: refreshQueryStub{query: func(*dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
					return &dynamodb.QueryOutput{}, nil
				}},
			}}
			spentSK := "SPENT#" + s.TokenHash
			hook := &refreshCommitHook{identityDynamoDB: db, commitError: &types.TransactionConflictException{}}
			hook.afterRead = func(input *dynamodb.GetItemInput) {
				if !reflect.DeepEqual(input.Key, identityKey(s.PK, spentSK)) {
					return
				}
				if !aws.ToBool(input.ConsistentRead) {
					t.Fatal("se esperaba lectura consistente")
				}
				if consumed {
					items[s.PK+"/"+spentSK] = map[string]types.AttributeValue{
						"csrfHash":  &types.AttributeValueMemberS{Value: s.CSRFHash},
						"expiresAt": numberValue(s.ExpiresAt),
					}
				}
			}
			app.DDB = hook
			status, code := 503, "REFRESH_UNAVAILABLE"
			if consumed {
				status, code = 401, "REFRESH_INVALID"
			}
			res := refreshHTTP(app, testRenewPath, testHubOrigin, csrf, &http.Cookie{Name: refreshCookieName, Value: id + "." + token})
			requireRefreshDenial(t, res, status)
			var payload envelope
			if json.Unmarshal(res.Body.Bytes(), &payload) != nil || payload.Data != nil ||
				payload.Error == nil || payload.Error.Code != code || hook.commitError != nil {
				t.Fatalf("respuesta de conflicto: %s", res.Body)
			}
			if consumed && (db.deleted == nil || !reflect.DeepEqual(db.deleted.Key, identityKey(s.PK, s.SK))) ||
				!consumed && db.deleted != nil {
				t.Fatal("revocación incompatible con la evidencia de consumo")
			}
		})
	}
}

func TestRefreshReplayDeleteConflictHTTP(t *testing.T) {
	id, token, csrf := refreshDigest("id"), refreshDigest("old"), refreshDigest("old-csrf")
	next, nextCSRF := refreshDigest("next"), refreshDigest("next-csrf")
	for _, conflicts := range []int{1, 4} {
		t.Run(fmt.Sprintf("conflicts=%d", conflicts), func(t *testing.T) {
			session := refreshSession{
				PK: "AUTH_REFRESH#" + refreshDigest(id), SK: "SESSION",
				TokenHash: refreshDigest(next), CSRFHash: refreshDigest(nextCSRF),
				Origin: testHubOrigin, ExpiresAt: time.Now().Add(time.Hour).Unix(),
			}
			item, err := attributevalue.MarshalMap(session)
			if err != nil {
				t.Fatal(err)
			}
			spentKey := session.PK + "/SPENT#" + refreshDigest(token)
			sessionKey := session.PK + "/SESSION"
			db := &refreshRevocationStub{refreshCatalogStub: refreshCatalogStub{
				items: map[string]map[string]types.AttributeValue{
					sessionKey: item,
					spentKey: {
						"csrfHash":  &types.AttributeValueMemberS{Value: refreshDigest(csrf)},
						"expiresAt": numberValue(session.ExpiresAt),
					},
				},
			}}
			hook := &refreshCommitHook{identityDynamoDB: db, deleteConflicts: conflicts}
			hook.afterRead = func(in *dynamodb.GetItemInput) {
				if !aws.ToBool(in.ConsistentRead) {
					t.Fatal("la reconciliación debe usar lectura consistente")
				}
			}
			app := &App{DDB: hook, Table: "test-table", RefreshEnabled: true, PasskeyOrigins: []string{testHubOrigin}}
			cookie := &http.Cookie{Name: refreshCookieName, Value: id + "." + token}
			status := http.StatusUnauthorized
			if conflicts == 4 {
				status = http.StatusServiceUnavailable
			}
			requireRefreshDenial(t, refreshHTTP(app, testRenewPath, testHubOrigin, csrf, cookie), status)
			if hook.deleteConflicts != 0 || db.items[spentKey] == nil {
				t.Fatal("el borrado debe reintentarse de forma acotada y conservar la prueba")
			}
			if conflicts == 4 {
				if !reflect.DeepEqual(db.items[sessionKey], item) {
					t.Fatal("el conflicto persistente alteró la familia")
				}
				return
			}
			if db.items[sessionKey] != nil {
				t.Fatal("la familia sigue persistida")
			}
			successor := &http.Cookie{Name: refreshCookieName, Value: id + "." + next}
			requireRefreshDenial(t, refreshHTTP(app, testRenewPath, testHubOrigin, nextCSRF, successor), http.StatusUnauthorized)
		})
	}
}

func TestRefreshHTTPRevocation(t *testing.T) {
	id, token, csrf := refreshDigest("id"), refreshDigest("token"), refreshDigest("csrf")
	session := refreshSession{
		PK: "AUTH_REFRESH#" + refreshDigest(id), SK: "SESSION",
		TokenHash: refreshDigest(token), CSRFHash: refreshDigest(csrf),
		Origin: testHubOrigin, ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}
	item, err := attributevalue.MarshalMap(session)
	if err != nil {
		t.Fatal(err)
	}
	db := &refreshRevocationStub{refreshCatalogStub: refreshCatalogStub{
		items: map[string]map[string]types.AttributeValue{session.PK + "/" + session.SK: item},
	}}
	app := &App{DDB: db, Table: "test-table", RefreshEnabled: true, PasskeyOrigins: []string{testHubOrigin}}
	res := refreshHTTP(app, testRevokePath, testHubOrigin, csrf, &http.Cookie{Name: refreshCookieName, Value: id + "." + token})
	if res.Code != http.StatusNoContent || res.Body.Len() != 0 || res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("revocación: HTTP %d, encabezados %v, cuerpo %q", res.Code, res.Header(), res.Body)
	}
	cookies := res.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("se esperaba una cookie de borrado, se obtuvieron %d", len(cookies))
	}
	c := cookies[0]
	if c.Name != refreshCookieName || c.Value != "" || c.MaxAge != -1 || c.Path != refreshPath ||
		c.Domain != "" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteNoneMode {
		t.Fatal("atributos de borrado de cookie incorrectos")
	}
	if db.deleted == nil || !reflect.DeepEqual(db.deleted.Key, identityKey(session.PK, session.SK)) ||
		aws.ToString(db.deleted.ConditionExpression) != "tokenHash = :previous AND expiresAt > :now" {
		t.Fatal("la revocación debe borrar solo la sesión autenticada con una condición de vigencia")
	}
}

func TestUserEditConcurrentSecurityHTTP(t *testing.T) {
	db := &profileAssignmentDB{refreshCatalogStub: refreshCatalogStub{items: make(map[string]map[string]types.AttributeValue)}}
	checkUserEditConcurrentSecurityHTTP(t, &App{DDB: db, Table: "test-table"}, false)
}

func TestUserEditConcurrentSecurityIntegrationHTTP(t *testing.T) {
	h := newMFAHarness(t, "optional")
	checkUserEditConcurrentSecurityHTTP(t, h.app, true)
}

func checkUserEditConcurrentSecurityHTTP(t *testing.T, app *App, realStore bool) {
	t.Helper()
	ctx := context.Background()
	baseDB := app.DDB
	for _, tc := range []struct {
		method string
		reset  bool
	}{
		{http.MethodPatch, true},
		{http.MethodPut, false},
		{http.MethodPost, true},
	} {
		t.Run(tc.method, func(t *testing.T) {
			app.DDB = baseDB
			t.Cleanup(func() { app.DDB = baseDB })
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			id := strings.ToLower(tc.method)
			u := domain.User{
				PK: "USER#" + id, SK: "IDENTITY", ID: id, Name: "Anterior",
				Email: id + "@example.test", RUT: id + "-9", ProfileCode: "OPE", Active: true,
				CreatedAt: "2020-01-01T00:00:00Z", PasswordHash: "anterior", PasskeyCount: 2,
				MFA: &domain.UserMFA{TOTP: &domain.TOTPFactor{SecretEnc: "fixture", LastStep: 42}},
			}
			check(put(ctx, app, u))
			check(put(ctx, app, domain.Profile{PK: "PROFILES", SK: "PROFILE#OPE", Code: "OPE"}))
			concurrent := u
			concurrent.PasswordHash = "posterior"
			concurrent.PasswordResetHash = "pendiente"
			concurrent.PasskeyCount = 1
			if tc.reset {
				concurrent.MFA, concurrent.PasskeyCount = nil, 0
			}
			interceptRefreshCommit(t, app, func() {
				if realStore {
					if tc.reset {
						check(removeMFA(ctx, app, id))
						check(removeAllPasskeys(ctx, app, id))
					} else {
						adjustPasskeyCount(ctx, app, id, -1)
					}
					_, err := app.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
						TableName: &app.Table, Key: userKey(id),
						UpdateExpression: aws.String("SET passwordHash = :hash, passwordResetHash = :reset"),
						ExpressionAttributeValues: map[string]types.AttributeValue{
							":hash":  &types.AttributeValueMemberS{Value: concurrent.PasswordHash},
							":reset": &types.AttributeValueMemberS{Value: concurrent.PasswordResetHash},
						},
					})
					check(err)
				} else {
					check(put(ctx, app, concurrent))
				}
			})
			path := "/iam/usuarios/" + id
			body := `{"name":"Editado","active":false}`
			if tc.method == http.MethodPost {
				path = "/iam/usuarios"
				body = fmt.Sprintf(`{"id":%q,"name":"Editado","email":%q,"rut":%q,"profileCode":"OPE","active":false}`, id, u.Email, u.RUT)
			}
			res := identityHTTP(app, httptest.NewRequest(tc.method, path, nil), body)
			want := fmt.Sprintf(`{"data":{"id":%q,"name":"Editado","email":%q,"rut":%q,"profileCode":"OPE","active":false,"createdAt":"2020-01-01T00:00:00Z"}}`, id, u.Email, u.RUT)
			if res.Code != http.StatusOK || res.Header().Get("Content-Type") != "application/json" || res.Body.String() != want {
				t.Fatalf("contrato de edición: HTTP %d %s", res.Code, res.Body)
			}
			var stored domain.User
			check(get(ctx, app, u.PK, u.SK, &stored))
			concurrent.Name, concurrent.Active = "Editado", false
			if !reflect.DeepEqual(stored, concurrent) {
				t.Fatal("la edición perdió cambios de seguridad concurrentes")
			}
			var projection domain.User
			check(get(ctx, app, "USERS", u.PK, &projection))
			if projection.Name != stored.Name || projection.Active != stored.Active ||
				projection.MFA != nil || projection.PasskeyCount != 0 || projection.PasswordHash != "" || projection.PasswordResetHash != "" {
				t.Fatal("proyección administrativa incorrecta")
			}
		})
	}
}
