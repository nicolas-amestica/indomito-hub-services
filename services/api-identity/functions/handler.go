package functions

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/lambdautil"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

var codeRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,31}$`)

type envelope struct {
	Data  any       `json:"data,omitempty"`
	Error *apiError `json:"error,omitempty"`
}
type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func response(status int, data any) (events.APIGatewayV2HTTPResponse, error) {
	b, _ := json.Marshal(envelope{Data: data})
	return events.APIGatewayV2HTTPResponse{StatusCode: status, Headers: map[string]string{"content-type": "application/json"}, Body: string(b)}, nil
}
func fail(status int, code, msg string) (events.APIGatewayV2HTTPResponse, error) {
	b, _ := json.Marshal(envelope{Error: &apiError{code, msg}})
	return events.APIGatewayV2HTTPResponse{StatusCode: status, Headers: map[string]string{"content-type": "application/json"}, Body: string(b)}, nil
}
func Handle(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, e := GetApp(ctx)
	if e != nil {
		return fail(500, "CONFIGURATION_ERROR", "No fue posible iniciar el servicio")
	}
	return handleIdentity(ctx, app, req)
}

func handleIdentity(ctx context.Context, app *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	method := req.RequestContext.HTTP.Method
	path := req.RawPath
	switch {
	case app.RefreshEnabled && method == "POST" && path == refreshPath+"/renovacion":
		return manageRefresh(ctx, app, req, refreshRenew)
	case app.RefreshEnabled && method == "POST" && path == refreshPath+"/confirmacion":
		return manageRefresh(ctx, app, req, refreshConfirm)
	case app.RefreshEnabled && method == "POST" && path == refreshPath+"/revocacion":
		return manageRefresh(ctx, app, req, refreshRevoke)
	case method == "POST" && path == "/auth/login":
		return login(ctx, app, req)
	case method == "POST" && path == "/auth/mfa/passkey/opciones":
		return passkeyLoginOptions(ctx, app, req)
	case method == "GET" && path == "/auth/cuenta/passkeys":
		return listPasskeys(ctx, app, req)
	case method == "POST" && path == "/auth/cuenta/passkeys/registro/inicio":
		return startPasskeyRegistration(ctx, app, req)
	case method == "POST" && path == "/auth/cuenta/passkeys/registro/fin":
		return finishPasskeyRegistration(ctx, app, req)
	case method == "POST" && path == "/auth/cuenta/passkeys/eliminacion":
		return deletePasskey(ctx, app, req)
	case method == "POST" && path == "/auth/mfa/verificar":
		return verifyMFA(ctx, app, req)
	case method == "GET" && path == "/auth/cuenta/mfa":
		return getMFAStatus(ctx, app, req)
	case method == "POST" && path == "/auth/cuenta/mfa/inicio":
		return startMFASetup(ctx, app, req)
	case method == "POST" && path == "/auth/cuenta/mfa/confirmacion":
		return confirmMFASetup(ctx, app, req)
	case method == "POST" && path == "/auth/cuenta/mfa/codigos-recuperacion":
		return regenerateRecoveryCodes(ctx, app, req)
	case method == "POST" && path == "/auth/cuenta/mfa/desactivacion":
		return disableMFA(ctx, app, req)
	case method == "POST" && strings.HasPrefix(path, "/iam/usuarios/") && strings.HasSuffix(path, "/mfa/reinicio"):
		return resetUserMFA(ctx, app, req)
	case method == "POST" && path == "/auth/recuperar-clave":
		return requestPasswordReset(ctx, app, req)
	case method == "POST" && path == "/auth/restablecer-clave":
		return resetPassword(ctx, app, req)
	case method == "GET" && path == "/auth/permisos":
		return permissions(ctx, app, req)
	case method == "GET" && path == "/auth/foto-perfil":
		return getProfilePhoto(ctx, app, req)
	case method == "PUT" && path == "/auth/foto-perfil":
		return putProfilePhoto(ctx, app, req)
	case method == "DELETE" && path == "/auth/foto-perfil":
		return deleteProfilePhoto(ctx, app, req)
	case method == "GET" && path == "/iam/usuarios":
		return listUsers(ctx, app)
	case method == "POST" && path == "/iam/usuarios":
		return saveUser(ctx, app, req)
	case (method == "PUT" || method == "PATCH") && strings.HasPrefix(path, "/iam/usuarios/"):
		return updateUser(ctx, app, req)
	case method == "DELETE" && strings.HasPrefix(path, "/iam/usuarios/"):
		return deleteUser(ctx, app, req)
	case method == "GET" && path == "/iam/perfiles":
		return listProfiles(ctx, app)
	case method == "GET" && strings.HasPrefix(path, "/iam/perfiles/") && strings.HasSuffix(path, "/permisos"):
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) != 4 || !codeRE.MatchString(parts[2]) {
			return fail(400, "VALIDATION_ERROR", "Perfil inválido")
		}
		items, err := profilePermissions(ctx, app, parts[2])
		if err != nil {
			return fail(500, "INTERNAL_ERROR", "No fue posible cargar permisos")
		}
		return response(200, items)
	case method == "POST" && path == "/iam/perfiles":
		return createProfile(ctx, app, req)
	case method == "PUT" && strings.HasPrefix(path, "/iam/perfiles/") && !strings.HasSuffix(path, "/permisos"):
		return updateProfile(ctx, app, req)
	case method == "DELETE" && strings.HasPrefix(path, "/iam/perfiles/"):
		return deleteProfile(ctx, app, req)
	case method == "GET" && path == "/iam/modulos":
		return listModules(ctx, app)
	case method == "POST" && path == "/iam/modulos":
		return createModule(ctx, app, req)
	case method == "PUT" && strings.HasPrefix(path, "/iam/modulos/"):
		return updateModule(ctx, app, req)
	case method == "DELETE" && strings.HasPrefix(path, "/iam/modulos/"):
		return deleteModule(ctx, app, req)
	case method == "PUT" && strings.HasPrefix(path, "/iam/perfiles/") && strings.HasSuffix(path, "/permisos"):
		return savePermissions(ctx, app, req)
	default:
		return fail(404, "NOT_FOUND", "Ruta no encontrada")
	}
}

var errIdentityItemMissing = errors.New("not found")

func get(ctx context.Context, a *App, pk, sk string, out any) error {
	item, err := getIdentityItem(ctx, a, pk, sk)
	if err != nil {
		return err
	}
	return attributevalue.UnmarshalMap(item, out)
}

func getIdentityItem(ctx context.Context, a *App, pk, sk string) (map[string]types.AttributeValue, error) {
	r, err := a.DDB.GetItem(ctx, &dynamodb.GetItemInput{TableName: &a.Table, Key: identityKey(pk, sk), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return nil, err
	}
	if len(r.Item) == 0 {
		return nil, errIdentityItemMissing
	}
	return r.Item, nil
}

func identityKey(pk, sk string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: pk}, "sk": &types.AttributeValueMemberS{Value: sk}}
}

func put(ctx context.Context, a *App, v any) error {
	m, e := attributevalue.MarshalMap(v)
	if e != nil {
		return e
	}
	if pk, ok := m["pk"].(*types.AttributeValueMemberS); ok && isPermissionRow(pk.Value) {
		return writePermissionRow(ctx, a, types.TransactWriteItem{Put: &types.Put{TableName: &a.Table, Item: m}})
	}
	_, e = a.DDB.PutItem(ctx, &dynamodb.PutItemInput{TableName: &a.Table, Item: m})
	return e
}
func query(ctx context.Context, a *App, pk string) ([]map[string]types.AttributeValue, error) {
	r, e := a.DDB.Query(ctx, &dynamodb.QueryInput{TableName: &a.Table, KeyConditionExpression: aws.String("pk = :pk"), ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: pk}}})
	if e != nil {
		return nil, e
	}
	return r.Items, nil
}
func login(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	if wantsRefresh(a, req) && refreshOrigin(a, req) == "" {
		return refreshForbidden()
	}
	var in struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}
	if json.Unmarshal([]byte(req.Body), &in) != nil || len(in.Login) > 254 || len(in.Password) < 8 || len(in.Password) > 128 {
		return fail(400, "VALIDATION_ERROR", "Credenciales inválidas")
	}
	var alias domain.LoginAlias
	if get(ctx, a, "LOGIN#"+domain.NormalizeLogin(in.Login), "IDENTITY", &alias) != nil {
		return fail(401, "INVALID_CREDENTIALS", "Usuario o clave incorrectos")
	}
	var u domain.User
	if get(ctx, a, "USER#"+alias.UserID, "IDENTITY", &u) != nil || !u.Active {
		return fail(401, "INVALID_CREDENTIALS", "Usuario o clave incorrectos")
	}
	u = pruneStaleAuthState(ctx, a, u, time.Now())
	if isLocked(u, time.Now()) {
		return tooManyAttempts()
	}
	if !verifyPassword(u.PasswordHash, in.Password) {
		if registerAuthFailure(ctx, a, u.ID) {
			return tooManyAttempts()
		}
		return fail(401, "INVALID_CREDENTIALS", "Usuario o clave incorrectos")
	}
	if passwordHashNeedsUpgrade(u.PasswordHash) {
		if upgraded, err := protectPassword(in.Password); err == nil {
			_, updateErr := a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
				TableName:                 &a.Table,
				Key:                       map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: "USER#" + u.ID}, "sk": &types.AttributeValueMemberS{Value: "IDENTITY"}},
				UpdateExpression:          aws.String("SET passwordHash = :newHash"),
				ConditionExpression:       aws.String("passwordHash = :oldHash"),
				ExpressionAttributeValues: map[string]types.AttributeValue{":newHash": &types.AttributeValueMemberS{Value: upgraded}, ":oldHash": &types.AttributeValueMemberS{Value: u.PasswordHash}},
			})
			if updateErr == nil {
				u.PasswordHash = upgraded
			}
		}
	}
	// Con un segundo factor pendiente no se emite sesión ni se reinicia el contador de fallas:
	// reiniciarlo con solo acertar la clave permitiría adivinar el código sin límite.
	step, err := beginMFAStep(ctx, a, req, u)
	if err != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible iniciar la sesión")
	}
	if step != nil {
		return response(200, step)
	}
	clearAuthFailures(ctx, a, u.ID)
	return openIdentitySession(ctx, a, req, u, nil, "")
}

// sessionData arma la respuesta de una sesión abierta: token firmado, usuario y permisos efectivos.
func sessionData(ctx context.Context, a *App, u domain.User) (map[string]any, error) {
	return sessionDataWithPermissions(ctx, a, u, profilePermissions)
}

func sessionDataWithPermissions(ctx context.Context, a *App, u domain.User, load func(context.Context, *App, string) ([]permissionView, error)) (map[string]any, error) {
	type permissionsResult struct {
		permissions []permissionView
		err         error
	}
	permissionsCh := make(chan permissionsResult, 1)
	secretCh := make(chan struct {
		value string
		err   error
	}, 1)
	go func() {
		permissions, err := load(ctx, a, u.ProfileCode)
		permissionsCh <- permissionsResult{permissions: permissions, err: err}
	}()
	go func() {
		value, err := a.jwtSecret(ctx)
		secretCh <- struct {
			value string
			err   error
		}{value: value, err: err}
	}()
	permissions := <-permissionsCh
	secret := <-secretCh
	if permissions.err != nil {
		return nil, fmt.Errorf("cargar permisos: %w", permissions.err)
	}
	if secret.err != nil {
		return nil, secret.err
	}
	u.ProfilePhoto, _ = loadProfilePhoto(ctx, a, u.ID)
	effective := effectivePermissions(permissions.permissions)
	token := signToken(u, effective, secret.value)
	return map[string]any{"token": token, "expiresIn": 28800, "user": u, "permissions": effective, "security": securityOf(u)}, nil
}
func signToken(u domain.User, ps []permissionView, secret string) string {
	now := time.Now().Unix()
	eps := []string{}
	access := []map[string]any{}
	allow := map[string]bool{}
	for _, p := range ps {
		eps = append(eps, p.Module.Endpoints...)
		for _, endpoint := range p.Module.Endpoints {
			access = append(access, map[string]any{"endpoint": endpoint, "allowances": strings.Join(p.Allowances, "")})
		}
		for _, x := range p.Allowances {
			allow[x] = true
		}
	}
	crud := ""
	for _, x := range []string{"c", "r", "u", "d"} {
		if allow[x] {
			crud += x
		}
	}
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	body, _ := json.Marshal(map[string]any{"body": map[string]any{"allowances": crud, "username": u.Email, "userId": u.ID, "email": u.Email, "rut": u.RUT, "profileCode": u.ProfileCode, "endpoints": eps, "access": access}, "iat": now, "exp": now + 28800})
	payload := base64.RawURLEncoding.EncodeToString(body)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(header + "." + payload))
	return header + "." + payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

type permissionView struct {
	Module     domain.Module `json:"module"`
	Allowances []string      `json:"allowances"`
}

// effectivePermissions aplica la jerarquía de Axity: un LV2 solo es accesible
// cuando su LV1 tiene lectura. Los permisos del hijo se conservan en DynamoDB
// para la administración, pero no llegan al menú ni al authorizer.
func effectivePermissions(raw []permissionView) []permissionView {
	readableParents := map[string]bool{}
	for _, permission := range raw {
		if permission.Module.Level != "LV2" && containsAllowance(permission.Allowances, "r") {
			readableParents[permission.Module.Code] = true
		}
	}
	out := make([]permissionView, 0, len(raw))
	for _, permission := range raw {
		if permission.Module.Level == "LV2" && !readableParents[permission.Module.ParentCode] {
			continue
		}
		// COM is a navigation parent without mutable resources of its own. CRUD
		// belongs to its children (for example INBOX), so never expose synthetic
		// create/update/delete permissions for the parent to clients or authorizers.
		if permission.Module.Code == "COM" && permission.Module.Level != "LV2" {
			permission.Allowances = []string{"r"}
		}
		out = append(out, permission)
	}
	return out
}

func containsAllowance(allowances []string, expected string) bool {
	for _, allowance := range allowances {
		if allowance == expected {
			return true
		}
	}
	return false
}

func profilePermissions(ctx context.Context, a *App, code string) ([]permissionView, error) {
	return loadProfilePermissions(ctx, a, code, nil)
}

func loadProfilePermissions(ctx context.Context, a *App, code string, snapshots *[]types.TransactWriteItem) ([]permissionView, error) {
	read := func(pk, prefix string) ([]map[string]types.AttributeValue, error) {
		if snapshots != nil {
			return readRefreshPermissionRows(ctx, a, pk, prefix)
		}
		if prefix != "" {
			return queryPrefix(ctx, a, pk, prefix)
		}
		return query(ctx, a, pk)
	}
	permissionPK := profilePermissionsPK
	items, err := read(permissionPK, "PFL#"+code+"#"+appPK+"#LV1#")
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		permissionPK = "PROFILE#" + code
		items, err = read(permissionPK, "")
		if err != nil {
			return nil, err
		}
	}
	moduleItems, err := read(appPK, "")
	if err != nil {
		return nil, err
	}
	var modules []domain.Module
	if err := attributevalue.UnmarshalListOfMaps(moduleItems, &modules); err != nil {
		return nil, err
	}
	out := []permissionView{}
	checkedModules := make(map[int]bool)
	for _, it := range items {
		if snapshots != nil {
			if err := appendPermissionSnapshot(a, snapshots, permissionPK, it, "moduleCode", "allowances"); err != nil {
				return nil, err
			}
		}
		var p domain.Permission
		if attributevalue.UnmarshalMap(it, &p) != nil {
			continue
		}
		for i, m := range modules {
			if m.Code != p.ModuleCode {
				continue
			}
			if snapshots != nil && !checkedModules[i] {
				if err := appendPermissionSnapshot(a, snapshots, appPK, moduleItems[i], refreshModuleFields...); err != nil {
					return nil, err
				}
				checkedModules[i] = true
			}
			if m.Active {
				out = append(out, permissionView{m, p.Allowances})
				break
			}
		}
		if len(modules) == 0 {
			var m domain.Module
			sk := "MODULE#" + p.ModuleCode
			if snapshots == nil {
				err = get(ctx, a, "MODULES", sk, &m)
			} else {
				err = readRefreshLegacyModule(ctx, a, snapshots, sk, &m)
				if err != nil && !errors.Is(err, errIdentityItemMissing) {
					return nil, err
				}
			}
			if err == nil && m.Active {
				out = append(out, permissionView{m, p.Allowances})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Module.Order < out[j].Module.Order })
	return out, nil
}

func permissions(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	id, e := lambdautil.UserIDFromContext(req)
	if e != nil {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	var u domain.User
	if get(ctx, a, "USER#"+id, "IDENTITY", &u) != nil || !u.Active {
		return fail(401, "UNAUTHORIZED", "Sesión inválida")
	}
	p, e := profilePermissions(ctx, a, u.ProfileCode)
	if e != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible cargar permisos")
	}
	effective := effectivePermissions(p)
	secret, e := a.jwtSecret(ctx)
	if e != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible renovar la sesión")
	}
	u.ProfilePhoto, _ = loadProfilePhoto(ctx, a, u.ID)
	return response(200, map[string]any{"token": signToken(u, effective, secret), "expiresIn": 28800, "user": u, "permissions": effective, "security": securityOf(u)})
}
func listPartition(ctx context.Context, a *App, pk string, kind any) (events.APIGatewayV2HTTPResponse, error) {
	items, e := query(ctx, a, pk)
	if e != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible listar")
	}
	switch kind.(type) {
	case domain.User:
		var out []domain.User
		if e := attributevalue.UnmarshalListOfMaps(items, &out); e != nil {
			return fail(500, "INTERNAL_ERROR", "No fue posible leer usuarios")
		}
		return response(200, out)
	case domain.Profile:
		var out []domain.Profile
		if e := attributevalue.UnmarshalListOfMaps(items, &out); e != nil {
			return fail(500, "INTERNAL_ERROR", "No fue posible leer perfiles")
		}
		return response(200, out)
	default:
		var out []domain.Module
		if e := attributevalue.UnmarshalListOfMaps(items, &out); e != nil {
			return fail(500, "INTERNAL_ERROR", "No fue posible leer módulos")
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Order < out[j].Order })
		return response(200, out)
	}
}
func saveUser(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	return saveUserWithSnapshot(ctx, a, req, nil, domain.User{})
}

func saveUserWithSnapshot(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest, item map[string]types.AttributeValue, existing domain.User) (events.APIGatewayV2HTTPResponse, error) {
	var in struct {
		ID, Name, Email, RUT, Password, ProfileCode string
		Active                                      *bool
	}
	if json.Unmarshal([]byte(req.Body), &in) != nil || in.Name == "" || !strings.Contains(in.Email, "@") || in.RUT == "" || !codeRE.MatchString(in.ProfileCode) {
		return fail(400, "VALIDATION_ERROR", "Datos de usuario inválidos")
	}
	if in.ID == "" {
		in.ID = fmt.Sprintf("%d", time.Now().UnixMilli())
	} else if item == nil {
		var err error
		item, err = getIdentityItem(ctx, a, "USER#"+in.ID, "IDENTITY")
		if err == nil {
			err = attributevalue.UnmarshalMap(item, &existing)
		}
		if err != nil && !errors.Is(err, errIdentityItemMissing) {
			return fail(500, "INTERNAL_ERROR", "No fue posible guardar")
		}
	}
	hash := existing.PasswordHash
	if in.Password != "" {
		if len(in.Password) < 10 {
			return fail(400, "VALIDATION_ERROR", "La clave debe tener al menos 10 caracteres")
		}
		b, e := protectPassword(in.Password)
		if e != nil {
			return fail(500, "INTERNAL_ERROR", "No fue posible proteger la clave")
		}
		hash = b
	}
	if hash == "" {
		return fail(400, "VALIDATION_ERROR", "La clave es obligatoria")
	}
	active := true
	if in.Active != nil {
		active = *in.Active
	}
	createdAt := existing.CreatedAt
	if item == nil {
		createdAt = time.Now().UTC().Format(time.RFC3339)
	}
	u := domain.User{PK: "USER#" + in.ID, SK: "IDENTITY", ID: in.ID, Name: strings.TrimSpace(in.Name), Email: strings.ToLower(strings.TrimSpace(in.Email)), RUT: strings.TrimSpace(in.RUT), PasswordHash: hash, ProfileCode: in.ProfileCode, Active: active, CreatedAt: createdAt}
	if err := writeUserAssignment(ctx, a, item, existing, u, in.Password != ""); err != nil {
		if errors.Is(err, errIdentityItemMissing) {
			return fail(400, "VALIDATION_ERROR", "El perfil no existe")
		}
		return fail(500, "INTERNAL_ERROR", "No fue posible guardar")
	}
	return response(200, u)
}

func userAssignmentKey(u domain.User) string {
	return "UPL#USR#" + u.Email + "#" + appPK + "#PFL#" + u.ProfileCode
}

func writeUserAssignment(ctx context.Context, a *App, item map[string]types.AttributeValue, existing, u domain.User, changePassword bool) error {
	pk, sk := profilePermissionsPK, "PFL#"+u.ProfileCode+"#METADATA"
	_, err := getIdentityItem(ctx, a, pk, sk)
	if errors.Is(err, errIdentityItemMissing) {
		pk, sk = "PROFILES", "PROFILE#"+u.ProfileCode
		_, err = getIdentityItem(ctx, a, pk, sk)
	}
	if err != nil {
		return err
	}
	writes := []types.TransactWriteItem{
		{ConditionCheck: &types.ConditionCheck{
			TableName: &a.Table, Key: identityKey(pk, sk), ConditionExpression: aws.String("attribute_exists(pk)"),
		}},
		{Update: permissionRevisionUpdate(a)},
	}

	identity, err := attributevalue.MarshalMap(u)
	if err != nil {
		return err
	}
	if item == nil {
		writes = append(writes, types.TransactWriteItem{Put: &types.Put{
			TableName: &a.Table, Item: identity, ConditionExpression: aws.String("attribute_not_exists(pk)"),
		}})
	} else {
		fields := []string{"id", "name", "email", "rut", "profileCode", "active"}
		if changePassword {
			fields = append(fields, "passwordHash")
		}
		check := refreshSnapshot(a, u.PK, u.SK, item, fields...).ConditionCheck
		values := check.ExpressionAttributeValues
		if values == nil {
			values = make(map[string]types.AttributeValue)
		}
		sets := make([]string, 0, len(fields))
		for i, field := range fields {
			value := fmt.Sprintf(":new%d", i)
			values[value] = identity[field]
			sets = append(sets, fmt.Sprintf("#f%d = %s", i, value))
		}
		writes = append(writes, types.TransactWriteItem{Update: &types.Update{
			TableName: &a.Table, Key: check.Key, ConditionExpression: check.ConditionExpression,
			ExpressionAttributeNames: check.ExpressionAttributeNames, ExpressionAttributeValues: values,
			UpdateExpression: aws.String("SET " + strings.Join(sets, ", ")),
		}})
	}

	projection := u
	projection.PK = "USERS"
	projection.SK = "USER#" + u.ID
	projection.PasswordHash = ""
	// La proyección es de lectura pública para IAM: nunca debe llevar factores ni bloqueos.
	projection.MFA = nil
	projection.PasskeyCount = 0
	projection.FailedLogins = 0
	projection.FailedLoginsAt = 0
	projection.LockedUntil = 0
	assignment := map[string]any{
		"pk": userProfilesPK, "sk": userAssignmentKey(u), "id": u.ProfileCode, "email": u.Email,
		"documentId": u.RUT, "profileCode": u.ProfileCode,
		"assignedAt": time.Now().UTC().Format(time.RFC3339), "isActive": u.Active,
	}
	rows := []any{projection, assignment}
	email, rut := domain.NormalizeLogin(u.Email), domain.NormalizeLogin(u.RUT)
	rows = append(rows, domain.LoginAlias{PK: "LOGIN#" + email, SK: "IDENTITY", UserID: u.ID})
	if rut != email {
		rows = append(rows, domain.LoginAlias{PK: "LOGIN#" + rut, SK: "IDENTITY", UserID: u.ID})
	}
	for _, row := range rows {
		item, err := attributevalue.MarshalMap(row)
		if err != nil {
			return err
		}
		writes = append(writes, types.TransactWriteItem{Put: &types.Put{TableName: &a.Table, Item: item}})
	}
	remove := func(pk, sk string) {
		writes = append(writes, types.TransactWriteItem{Delete: &types.Delete{TableName: &a.Table, Key: identityKey(pk, sk)}})
	}
	if item != nil {
		oldEmail, oldRUT := domain.NormalizeLogin(existing.Email), domain.NormalizeLogin(existing.RUT)
		if oldEmail != email && oldEmail != rut {
			remove("LOGIN#"+oldEmail, "IDENTITY")
		}
		if oldRUT != oldEmail && oldRUT != email && oldRUT != rut {
			remove("LOGIN#"+oldRUT, "IDENTITY")
		}
		if userAssignmentKey(existing) != userAssignmentKey(u) {
			remove(userProfilesPK, userAssignmentKey(existing))
		}
	}
	_, err = a.DDB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: writes})
	if transactionConditionFailedAt(err, 0) {
		return errIdentityItemMissing
	}
	return err
}

func saveProfile(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	var p domain.Profile
	if json.Unmarshal([]byte(req.Body), &p) != nil || !codeRE.MatchString(p.Code) || p.Title == "" {
		return fail(400, "VALIDATION_ERROR", "Perfil inválido")
	}
	p.PK = "PROFILES"
	p.SK = "PROFILE#" + p.Code
	if e := put(ctx, a, p); e != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible guardar el perfil")
	}
	return response(200, p)
}
func saveModule(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	var m domain.Module
	if json.Unmarshal([]byte(req.Body), &m) != nil || !codeRE.MatchString(m.Code) || m.Title == "" || !strings.HasPrefix(m.Path, "/") {
		return fail(400, "VALIDATION_ERROR", "Módulo inválido")
	}
	for _, e := range m.Endpoints {
		if !strings.HasPrefix(e, "/") {
			return fail(400, "VALIDATION_ERROR", "Endpoint inválido")
		}
	}
	m.PK = "MODULES"
	m.SK = "MODULE#" + m.Code
	if e := put(ctx, a, m); e != nil {
		return fail(500, "INTERNAL_ERROR", "No fue posible guardar el módulo")
	}
	return response(200, m)
}
func savePermissions(ctx context.Context, a *App, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	parts := strings.Split(strings.Trim(req.RawPath, "/"), "/")
	if len(parts) != 4 || !codeRE.MatchString(parts[2]) {
		return fail(400, "VALIDATION_ERROR", "Perfil inválido")
	}
	var items []struct {
		ModuleCode string   `json:"moduleCode"`
		ParentCode string   `json:"parentCode"`
		Allowances []string `json:"allowances"`
	}
	if json.Unmarshal([]byte(req.Body), &items) != nil {
		return fail(400, "VALIDATION_ERROR", "Permisos inválidos")
	}
	for _, x := range items {
		if !codeRE.MatchString(x.ModuleCode) {
			return fail(400, "VALIDATION_ERROR", "Módulo inválido")
		}
		for _, v := range x.Allowances {
			if !strings.Contains("crud", v) {
				return fail(400, "VALIDATION_ERROR", "Permiso inválido")
			}
		}
		parent := x.ParentCode
		if parent == "" {
			parent = x.ModuleCode
		}
		sk := "PFL#" + parts[2] + "#" + appPK + "#LV1#" + parent
		if x.ParentCode != "" {
			sk += "#LV2#" + x.ModuleCode
		}
		if e := put(ctx, a, domain.Permission{PK: profilePermissionsPK, SK: sk, ModuleCode: x.ModuleCode, ParentCode: x.ParentCode, Allowances: x.Allowances}); e != nil {
			return fail(500, "INTERNAL_ERROR", "No fue posible guardar los permisos")
		}
	}
	return response(http.StatusOK, items)
}
