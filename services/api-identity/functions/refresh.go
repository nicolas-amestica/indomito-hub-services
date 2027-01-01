package functions

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

const (
	refreshPath               = "/auth/sesion"
	refreshCookieName         = "__Secure-identity-refresh"
	refreshLifetime           = 24 * time.Hour
	refreshConfirmationWindow = 2 * time.Minute
	refreshPending            = "PENDING"
	refreshActive             = "ACTIVE"
)

type refreshOperation int

const (
	refreshRenew refreshOperation = iota
	refreshRevoke
	refreshConfirm
)

type refreshSession struct {
	Status    string `dynamodbav:"status,omitempty"`
	ConfirmBy int64  `dynamodbav:"confirmBy,omitempty"`
	PK        string `dynamodbav:"pk"`
	SK        string `dynamodbav:"sk"`
	UserID    string `dynamodbav:"userId"`
	Origin    string `dynamodbav:"origin"`
	Authority string `dynamodbav:"authority"`
	Passkey   string `dynamodbav:"passkey,omitempty"`
	TokenHash string `dynamodbav:"tokenHash"`
	CSRFHash  string `dynamodbav:"csrfHash"`
	ExpiresAt int64  `dynamodbav:"expiresAt"`
}

func refreshDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func refreshAuthority(a *App, u domain.User) string {
	totp := ""
	if u.MFAEnabled() {
		totp = u.MFA.TOTP.SecretEnc
	}
	raw, _ := json.Marshal([]any{u.ID, u.CreatedAt, u.PasswordHash, u.ProfileCode, totp, u.PasskeyCount, a.mfaRequired()})
	return refreshDigest(string(raw))
}

func refreshHeader(req events.APIGatewayV2HTTPRequest, name string) string {
	var value string
	found := false
	for key, header := range req.Headers {
		if strings.EqualFold(key, name) {
			if found {
				return ""
			}
			value, found = header, true
		}
	}
	return value
}

func refreshPasswordProof(req events.APIGatewayV2HTTPRequest, u domain.User) string {
	return refreshDigest(refreshHeader(req, "Origin") + "\x00" + u.PasswordHash)
}

func refreshOrigin(a *App, req events.APIGatewayV2HTTPRequest) string {
	origin := refreshHeader(req, "Origin")
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || origin != "https://"+u.Host || strings.Contains(u.Host, ",") {
		return ""
	}
	for _, allowed := range a.PasskeyOrigins {
		if origin == allowed {
			return origin
		}
	}
	return ""
}

func wantsRefresh(a *App, req events.APIGatewayV2HTTPRequest) bool {
	mode := refreshHeader(req, "X-Identity-Refresh")
	return a.RefreshEnabled && (mode == "1" || mode == "2")
}

func refreshRejected() (events.APIGatewayV2HTTPResponse, error) {
	return fail(http.StatusUnauthorized, "REFRESH_INVALID", "La sesión de renovación no está vigente")
}

func refreshForbidden() (events.APIGatewayV2HTTPResponse, error) {
	return fail(http.StatusForbidden, "REFRESH_FORBIDDEN", "La solicitud de sesión no está autorizada")
}

func refreshUnavailable() (events.APIGatewayV2HTTPResponse, error) {
	res, err := fail(http.StatusServiceUnavailable, "REFRESH_UNAVAILABLE", "No fue posible gestionar la sesión de renovación")
	res.Headers["cache-control"] = "no-store"
	return res, err
}

func refreshCookie(value string, expiresAt int64) string {
	cookie := http.Cookie{Name: refreshCookieName, Value: value, Path: refreshPath, HttpOnly: true, Secure: true, SameSite: http.SameSiteNoneMode, Expires: time.Unix(expiresAt, 0).UTC()}
	if value == "" {
		cookie.MaxAge = -1
	}
	return cookie.String()
}

func refreshResponse(data map[string]any, cookie, csrf string) (events.APIGatewayV2HTTPResponse, error) {
	data["csrfToken"] = csrf
	body, err := json.Marshal(envelope{Data: data})
	if err != nil {
		return events.APIGatewayV2HTTPResponse{}, err
	}
	return events.APIGatewayV2HTTPResponse{
		StatusCode: http.StatusOK,
		Headers:    map[string]string{"content-type": "application/json", "cache-control": "no-store"},
		Cookies:    []string{cookie},
		Body:       string(body),
	}, nil
}

// refreshSnapshot vincula las lecturas consistentes al commit de la sesión.
func refreshSnapshot(a *App, pk, sk string, item map[string]types.AttributeValue, fields ...string) types.TransactWriteItem {
	check := &types.ConditionCheck{TableName: &a.Table, Key: identityKey(pk, sk)}
	expression := "attribute_not_exists(pk)"
	if item != nil {
		expression = "attribute_exists(pk)"
		check.ExpressionAttributeNames = make(map[string]string)
		values := make(map[string]types.AttributeValue)
		for i, field := range fields {
			suffix := strconv.Itoa(i)
			name, value := "#f"+suffix, ":v"+suffix
			check.ExpressionAttributeNames[name] = field
			if v, ok := item[field]; ok {
				values[value] = v
				expression += " AND " + name + " = " + value
			} else {
				expression += " AND attribute_not_exists(" + name + ")"
			}
		}
		if len(values) > 0 {
			check.ExpressionAttributeValues = values
		}
	}
	check.ConditionExpression = &expression
	return types.TransactWriteItem{ConditionCheck: check}
}

func readRefreshAuthority(ctx context.Context, a *App, s refreshSession) (domain.User, []types.TransactWriteItem, error) {
	var u domain.User
	userPK := "USER#" + s.UserID
	item, err := getIdentityItem(ctx, a, userPK, "IDENTITY")
	if err != nil {
		return u, nil, err
	}
	if err := attributevalue.UnmarshalMap(item, &u); err != nil {
		return u, nil, err
	}
	if !u.Active || isLocked(u, time.Now()) || s.Authority != refreshAuthority(a, u) {
		return u, nil, errIdentityItemMissing
	}
	checks := []types.TransactWriteItem{refreshSnapshot(a, userPK, "IDENTITY", item,
		"id", "active", "lockedUntil", "createdAt", "passwordHash", "profileCode", "mfa", "passkeyCount", "email", "rut")}
	pk, sk := profilePermissionsPK, "PFL#"+u.ProfileCode+"#METADATA"
	item, err = getIdentityItem(ctx, a, pk, sk)
	if errors.Is(err, errIdentityItemMissing) {
		checks = append(checks, refreshSnapshot(a, pk, sk, nil))
		pk, sk = "PROFILES", "PROFILE#"+u.ProfileCode
		item, err = getIdentityItem(ctx, a, pk, sk)
	}
	if err != nil {
		return u, nil, err
	}
	var p domain.Profile
	if err := attributevalue.UnmarshalMap(item, &p); err != nil {
		return u, nil, err
	}
	if !p.Active || p.Code != u.ProfileCode {
		return u, nil, errIdentityItemMissing
	}
	checks = append(checks, refreshSnapshot(a, pk, sk, item, "active", "code"))
	if s.Passkey != "" {
		pk := passkeyPK(u.ID)
		item, err := getIdentityItem(ctx, a, pk, s.Passkey)
		if err != nil {
			return u, nil, err
		}
		checks = append(checks, refreshSnapshot(a, pk, s.Passkey, item, "credential"))
	}
	return u, checks, nil
}

// openIdentitySession añade renovación solo después de completar el ingreso existente.
func openIdentitySession(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest, u domain.User, extras map[string]any, passkey string) (events.APIGatewayV2HTTPResponse, error) {
	if !wantsRefresh(a, req) {
		data, err := sessionData(ctx, a, u)
		if err != nil {
			return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la sesión")
		}
		for k, v := range extras {
			data[k] = v
		}
		return response(http.StatusOK, data)
	}
	origin := refreshOrigin(a, req)
	if origin == "" {
		return refreshForbidden()
	}
	id, err := newChallengeID()
	if err != nil {
		return refreshUnavailable()
	}
	token, err := newChallengeID()
	if err != nil {
		return refreshUnavailable()
	}
	csrf, err := newChallengeID()
	if err != nil {
		return refreshUnavailable()
	}
	s := refreshSession{
		PK: "AUTH_REFRESH#" + refreshDigest(id), SK: "SESSION", UserID: u.ID,
		Origin: origin, Authority: refreshAuthority(a, u), Passkey: passkey,
		TokenHash: refreshDigest(token), CSRFHash: refreshDigest(csrf),
		ExpiresAt: time.Now().Add(refreshLifetime).Unix(),
	}
	if refreshHeader(req, "X-Identity-Refresh") == "2" {
		s.Status = refreshPending
	}
	current, checks, err := readRefreshAuthority(ctx, a, s)
	if err != nil {
		return refreshWriteError(err)
	}
	// La respuesta se construye con la misma identidad que se protege al escribir.
	session, err := refreshSessionData(ctx, a, current, &checks, 1)
	if err != nil {
		return refreshUnavailable()
	}
	for k, v := range extras {
		session[k] = v
	}
	if s.Status == refreshPending {
		s.ConfirmBy = time.Now().Add(refreshConfirmationWindow).Unix()
		session["refreshConfirmBy"] = s.ConfirmBy
	}
	item, err := attributevalue.MarshalMap(s)
	if err != nil {
		return refreshUnavailable()
	}
	checks = append(checks, types.TransactWriteItem{Put: &types.Put{
		TableName: &a.Table, Item: item, ConditionExpression: aws.String("attribute_not_exists(pk)"),
	}})
	if len(checks) > 100 {
		return refreshUnavailable()
	}
	prepared, err := refreshResponse(session, refreshCookie(id+"."+token, s.ExpiresAt), csrf)
	if err != nil {
		return refreshUnavailable()
	}
	if _, err := a.DDB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: checks}); err != nil {
		if permissionRevisionChanged(err, checks) {
			return refreshUnavailable()
		}
		return refreshWriteError(err)
	}
	return prepared, nil
}

func validRefreshValue(value string) bool {
	if len(value) != challengeIDLength {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil
}

func readRefreshCookie(req events.APIGatewayV2HTTPRequest) (id, token string) {
	headers := req.Cookies
	if len(headers) == 0 {
		headers = []string{refreshHeader(req, "Cookie")}
	}
	r := http.Request{Header: http.Header{"Cookie": headers}}
	cookies := r.CookiesNamed(refreshCookieName)
	if len(cookies) != 1 {
		return "", ""
	}
	id, token, _ = strings.Cut(cookies[0].Value, ".")
	if !validRefreshValue(id) || !validRefreshValue(token) {
		return "", ""
	}
	return id, token
}

func manageRefresh(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest, operation refreshOperation) (res events.APIGatewayV2HTTPResponse, err error) {
	defer func() {
		if res.Headers == nil {
			res.Headers = make(map[string]string)
		}
		res.Headers["cache-control"] = "no-store"
	}()
	origin := refreshOrigin(a, req)
	csrf := refreshHeader(req, "X-CSRF-Token")
	if origin == "" || !validRefreshValue(csrf) {
		return refreshForbidden()
	}
	id, token := readRefreshCookie(req)
	if id == "" {
		return refreshRejected()
	}
	tokenHash := refreshDigest(token)
	var s refreshSession
	err = get(ctx, a, "AUTH_REFRESH#"+refreshDigest(id), "SESSION", &s)
	if errors.Is(err, errIdentityItemMissing) {
		return refreshRejected()
	}
	if err != nil {
		return refreshUnavailable()
	}
	if s.ExpiresAt <= time.Now().Unix() {
		return refreshRejected()
	}
	if s.Origin != origin {
		return refreshForbidden()
	}
	csrfHash := refreshDigest(csrf)
	if subtle.ConstantTimeCompare([]byte(s.TokenHash), []byte(tokenHash)) != 1 {
		if operation == refreshConfirm {
			return refreshRejected()
		}
		return rejectRefreshReplay(ctx, a, s, tokenHash, csrfHash, false)
	}
	if subtle.ConstantTimeCompare([]byte(s.CSRFHash), []byte(csrfHash)) != 1 {
		return refreshForbidden()
	}
	key := identityKey(s.PK, s.SK)
	condition := aws.String("tokenHash = :previous AND expiresAt > :now")
	values := map[string]types.AttributeValue{":previous": &types.AttributeValueMemberS{Value: tokenHash}}
	if operation == refreshConfirm {
		return confirmRefresh(ctx, a, s, tokenHash, csrfHash)
	}
	if operation == refreshRevoke {
		values[":now"] = numberValue(time.Now().Unix())
		_, err := a.DDB.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &a.Table, Key: key, ConditionExpression: condition, ExpressionAttributeValues: values})
		if refreshTransactionConflict(err) {
			return rejectRefreshReplay(ctx, a, s, tokenHash, csrfHash, true)
		}
		if refreshConditionFailed(err) {
			return rejectRefreshReplay(ctx, a, s, tokenHash, csrfHash, false)
		}
		if err != nil {
			return refreshUnavailable()
		}
		return events.APIGatewayV2HTTPResponse{StatusCode: http.StatusNoContent, Cookies: []string{refreshCookie("", 0)}}, nil
	}
	if s.Status != "" && s.Status != refreshActive {
		return refreshRejected()
	}
	condition = aws.String(*condition + " AND (attribute_not_exists(#status) OR #status = :active)")
	values[":active"] = &types.AttributeValueMemberS{Value: refreshActive}
	u, checks, err := readRefreshAuthority(ctx, a, s)
	if err != nil {
		return refreshWriteError(err)
	}
	data, err := refreshSessionData(ctx, a, u, &checks, 2)
	if err != nil {
		return refreshUnavailable()
	}
	next, err := newChallengeID()
	if err != nil {
		return refreshUnavailable()
	}
	nextCSRF, err := newChallengeID()
	if err != nil {
		return refreshUnavailable()
	}
	values[":now"] = numberValue(time.Now().Unix())
	values[":next"] = &types.AttributeValueMemberS{Value: refreshDigest(next)}
	values[":csrf"] = &types.AttributeValueMemberS{Value: refreshDigest(nextCSRF)}
	update := "SET tokenHash = :next, csrfHash = :csrf"
	if s.Status == refreshActive {
		update += ", #status = :pending, confirmBy = :confirmBy"
		values[":pending"] = &types.AttributeValueMemberS{Value: refreshPending}
		confirmBy := time.Now().Add(refreshConfirmationWindow).Unix()
		if s.ExpiresAt < confirmBy {
			confirmBy = s.ExpiresAt
		}
		values[":confirmBy"] = numberValue(confirmBy)
		data["refreshConfirmBy"] = confirmBy
	}
	spent := identityKey(s.PK, "SPENT#"+tokenHash)
	spent["csrfHash"] = &types.AttributeValueMemberS{Value: csrfHash}
	spent["expiresAt"] = numberValue(s.ExpiresAt)
	checks = append(checks,
		types.TransactWriteItem{Update: &types.Update{
			TableName: &a.Table, Key: key, ConditionExpression: condition, ExpressionAttributeValues: values,
			ExpressionAttributeNames: map[string]string{"#status": "status"},
			UpdateExpression:         aws.String(update),
		}},
		types.TransactWriteItem{Put: &types.Put{
			TableName: &a.Table, Item: spent, ConditionExpression: aws.String("attribute_not_exists(pk)"),
		}},
	)
	if len(checks) > 100 {
		return refreshUnavailable()
	}
	prepared, err := refreshResponse(data, refreshCookie(id+"."+next, s.ExpiresAt), nextCSRF)
	if err != nil {
		return refreshUnavailable()
	}
	_, err = a.DDB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: checks})
	// El Update y el marcador ocupan las últimas dos posiciones de la transacción.
	if transactionConditionFailedAt(err, len(checks)-2) || transactionConditionFailedAt(err, len(checks)-1) {
		return rejectRefreshReplay(ctx, a, s, tokenHash, csrfHash, false)
	}
	if refreshTransactionConflict(err) {
		return rejectRefreshReplay(ctx, a, s, tokenHash, csrfHash, true)
	}
	if permissionRevisionChanged(err, checks) {
		return refreshUnavailable()
	}
	if err != nil {
		return refreshWriteError(err)
	}
	return prepared, nil
}

// confirmRefresh aplica la confirmación solo al par vigente de la generación.
func confirmRefresh(ctx context.Context, a *App, s refreshSession, tokenHash, csrfHash string) (events.APIGatewayV2HTTPResponse, error) {
	values := map[string]types.AttributeValue{
		":token":   &types.AttributeValueMemberS{Value: tokenHash},
		":csrf":    &types.AttributeValueMemberS{Value: csrfHash},
		":origin":  &types.AttributeValueMemberS{Value: s.Origin},
		":pending": &types.AttributeValueMemberS{Value: refreshPending},
		":active":  &types.AttributeValueMemberS{Value: refreshActive},
	}
	for attempt := 0; ; attempt++ {
		values[":now"] = numberValue(time.Now().Unix())
		_, err := a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
			TableName: &a.Table, Key: identityKey(s.PK, s.SK),
			ConditionExpression:       aws.String("tokenHash = :token AND csrfHash = :csrf AND origin = :origin AND expiresAt > :now AND (#status = :active OR (#status = :pending AND confirmBy > :now))"),
			UpdateExpression:          aws.String("SET #status = :active REMOVE confirmBy"),
			ExpressionAttributeNames:  map[string]string{"#status": "status"},
			ExpressionAttributeValues: values,
		})
		if err == nil {
			return events.APIGatewayV2HTTPResponse{StatusCode: http.StatusNoContent}, nil
		}
		if !refreshTransactionConflict(err) || !waitForRefreshConflict(ctx, attempt) {
			return refreshWriteError(err)
		}
	}
}

// Un marcador es inmutable y se crea en la misma transacción que consume el par.
func rejectRefreshReplay(ctx context.Context, a *App, s refreshSession, tokenHash, csrfHash string, conflict bool) (events.APIGatewayV2HTTPResponse, error) {
	var spent struct {
		CSRFHash  string `dynamodbav:"csrfHash"`
		ExpiresAt int64  `dynamodbav:"expiresAt"`
	}
	var err error
	for attempt := 0; ; attempt++ {
		err = get(ctx, a, s.PK, "SPENT#"+tokenHash, &spent)
		if !conflict || !errors.Is(err, errIdentityItemMissing) {
			break
		}
		// La transacción que compite puede seguir abierta durante la primera lectura.
		if !waitForRefreshConflict(ctx, attempt) {
			return refreshUnavailable()
		}
	}
	if err != nil {
		return refreshWriteError(err)
	}
	now := time.Now().Unix()
	if spent.ExpiresAt <= now {
		return refreshRejected()
	}
	if subtle.ConstantTimeCompare([]byte(spent.CSRFHash), []byte(csrfHash)) != 1 {
		return refreshForbidden()
	}
	key := identityKey(s.PK, s.SK)
	for attempt := 0; ; attempt++ {
		_, err = a.DDB.DeleteItem(ctx, &dynamodb.DeleteItemInput{
			TableName: &a.Table, Key: key,
			ConditionExpression: aws.String("origin = :origin AND expiresAt = :expiry AND expiresAt > :now"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":origin": &types.AttributeValueMemberS{Value: s.Origin},
				":expiry": numberValue(s.ExpiresAt),
				":now":    numberValue(time.Now().Unix()),
			},
		})
		if !refreshTransactionConflict(err) {
			if err != nil {
				return refreshWriteError(err)
			}
			return refreshRejected()
		}

		// El sucesor puede haber rotado o haber sido revocado durante el conflicto.
		// La prueba de replay aplica a toda la familia, incluso tras otra rotación.
		var current refreshSession
		err = get(ctx, a, s.PK, s.SK, &current)
		if errors.Is(err, errIdentityItemMissing) {
			return refreshRejected()
		}
		if err != nil {
			return refreshUnavailable()
		}
		if current.Origin != s.Origin || current.ExpiresAt != s.ExpiresAt || current.ExpiresAt <= time.Now().Unix() {
			return refreshRejected()
		}
		if !waitForRefreshConflict(ctx, attempt) {
			return refreshUnavailable()
		}
	}
}

func waitForRefreshConflict(ctx context.Context, attempt int) bool {
	if attempt >= 3 {
		return false
	}
	timer := time.NewTimer(time.Duration(1<<attempt) * 10 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func transactionConditionFailedAt(err error, index int) bool {
	var canceled *types.TransactionCanceledException
	return errors.As(err, &canceled) && index < len(canceled.CancellationReasons) &&
		aws.ToString(canceled.CancellationReasons[index].Code) == "ConditionalCheckFailed"
}

func refreshTransactionConflict(err error) bool {
	var conflict *types.TransactionConflictException
	if errors.As(err, &conflict) {
		return true
	}
	var canceled *types.TransactionCanceledException
	if errors.As(err, &canceled) {
		for _, reason := range canceled.CancellationReasons {
			if aws.ToString(reason.Code) == "TransactionConflict" {
				return true
			}
		}
	}
	return false
}

func refreshConditionFailed(err error) bool {
	var conditional *types.ConditionalCheckFailedException
	if errors.As(err, &conditional) {
		return true
	}
	var canceled *types.TransactionCanceledException
	if errors.As(err, &canceled) {
		for _, reason := range canceled.CancellationReasons {
			if aws.ToString(reason.Code) == "ConditionalCheckFailed" {
				return true
			}
		}
	}
	return false
}

func refreshWriteError(err error) (events.APIGatewayV2HTTPResponse, error) {
	if errors.Is(err, errIdentityItemMissing) || refreshConditionFailed(err) {
		return refreshRejected()
	}
	return refreshUnavailable()
}
