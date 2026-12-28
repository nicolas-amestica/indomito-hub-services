package functions

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

const (
	// authMaxFailures es la cantidad de intentos fallidos (clave o código MFA) que activa el bloqueo.
	authMaxFailures = 5
	// authLockDuration es el tiempo que la cuenta rechaza nuevos intentos tras el bloqueo.
	authLockDuration = 10 * time.Minute
	// authFailureWindow es el tiempo que un fallo cuenta para el bloqueo. Pasada la ventana el contador
	// empieza de cero, de modo que fallos esporádicos de semanas distintas nunca se acumulan.
	authFailureWindow = 15 * time.Minute
)

func userKey(userID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: "USER#" + userID}, "sk": &types.AttributeValueMemberS{Value: "IDENTITY"}}
}

func numberValue(n int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: fmt.Sprint(n)}
}

// isLocked indica si la cuenta está en bloqueo temporal.
func isLocked(u domain.User, now time.Time) bool { return u.LockedUntil > now.Unix() }

// registerAuthFailure suma un intento fallido de forma atómica dentro de la ventana y bloquea la cuenta
// al llegar al límite. Devuelve true cuando este intento activó el bloqueo.
//
// Los atributos viven en el ítem del usuario y no pueden llevar TTL (DynamoDB borraría la cuenta entera),
// por eso la vigencia se resuelve con la ventana y con pruneStaleAuthState.
func registerAuthFailure(ctx context.Context, a *App, userID string) bool {
	now := time.Now()
	out, err := a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &a.Table,
		Key:                 userKey(userID),
		UpdateExpression:    aws.String("ADD failedLogins :one SET failedLoginsAt = :now"),
		ConditionExpression: aws.String("attribute_exists(pk) AND attribute_exists(failedLoginsAt) AND failedLoginsAt >= :cutoff"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":one": numberValue(1), ":now": numberValue(now.Unix()), ":cutoff": numberValue(now.Add(-authFailureWindow).Unix()),
		},
		ReturnValues: types.ReturnValueUpdatedNew,
	})
	var staleWindow *types.ConditionalCheckFailedException
	if errors.As(err, &staleWindow) {
		// Sin fallos previos o con la ventana vencida: el contador reinicia en uno.
		out, err = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
			TableName:                 &a.Table,
			Key:                       userKey(userID),
			UpdateExpression:          aws.String("SET failedLogins = :one, failedLoginsAt = :now"),
			ConditionExpression:       aws.String("attribute_exists(pk)"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":one": numberValue(1), ":now": numberValue(now.Unix())},
			ReturnValues:              types.ReturnValueUpdatedNew,
		})
	}
	if err != nil {
		return false
	}
	var failures int
	if attributevalue.Unmarshal(out.Attributes["failedLogins"], &failures) != nil || failures < authMaxFailures {
		return false
	}
	_, err = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &a.Table,
		Key:                       userKey(userID),
		UpdateExpression:          aws.String("SET lockedUntil = :until REMOVE failedLogins, failedLoginsAt"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":until": numberValue(now.Add(authLockDuration).Unix())},
	})
	if err != nil {
		return false
	}
	log.Printf("auth event=account_locked userId=%s", userID)
	return true
}

// clearAuthFailures borra el contador y el bloqueo tras una autenticación completa.
func clearAuthFailures(ctx context.Context, a *App, userID string) {
	_, _ = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &a.Table,
		Key:                 userKey(userID),
		UpdateExpression:    aws.String("REMOVE failedLogins, failedLoginsAt, lockedUntil"),
		ConditionExpression: aws.String("attribute_exists(pk)"),
	})
}

// staleAuthState describe qué parte del estado de seguridad del usuario ya venció.
type staleAuthState struct {
	lock, failures, pending bool
}

func (s staleAuthState) any() bool { return s.lock || s.failures || s.pending }

// findStaleAuthState decide, sin tocar la base, qué atributos temporales ya no sirven.
func findStaleAuthState(u domain.User, now time.Time) staleAuthState {
	var stale staleAuthState
	stale.lock = u.LockedUntil != 0 && u.LockedUntil <= now.Unix()
	stale.failures = (u.FailedLogins != 0 || u.FailedLoginsAt != 0) && u.FailedLoginsAt < now.Add(-authFailureWindow).Unix()
	stale.pending = u.MFA != nil && u.MFA.TOTP != nil && u.MFA.TOTP.PendingSecretEnc != "" && u.MFA.TOTP.PendingExpiresAt < now.Unix()
	return stale
}

// pruneStaleAuthState elimina del ítem del usuario los residuos vencidos: bloqueos cumplidos, contadores de
// fallos fuera de ventana y secretos TOTP pendientes expirados. Es best-effort: cada borrado es condicional al
// valor leído, así que no pisa un cambio simultáneo, y un fallo nunca interrumpe la solicitud en curso.
// Devuelve el usuario ya sin esos residuos para que el resto del flujo no los vea.
func pruneStaleAuthState(ctx context.Context, a *App, u domain.User, now time.Time) domain.User {
	stale := findStaleAuthState(u, now)
	if !stale.any() {
		return u
	}
	if stale.lock {
		if a.removeIfUnchanged(ctx, u.ID, "REMOVE lockedUntil", "lockedUntil = :v", nil, numberValue(u.LockedUntil)) {
			u.LockedUntil = 0
		}
	}
	if stale.failures {
		condition, value := failuresCondition(u)
		if a.removeIfUnchanged(ctx, u.ID, "REMOVE failedLogins, failedLoginsAt", condition, nil, value) {
			u.FailedLogins, u.FailedLoginsAt = 0, 0
		}
	}
	if stale.pending {
		pending := u.MFA.TOTP.PendingExpiresAt
		// DynamoDB rechaza nombres de atributo que la expresión no usa, por eso cada caso declara los suyos.
		names := map[string]string{"#m": "mfa", "#t": "totp", "#e": "pendingExpiresAt", "#s": "secretEnc"}
		expression, condition := "REMOVE #m", "#m.#t.#e = :v AND attribute_not_exists(#m.#t.#s)"
		if u.MFAEnabled() {
			// Con factor activo solo se borra el secreto pendiente; el factor y sus códigos quedan intactos.
			names["#p"] = "pendingSecretEnc"
			expression, condition = "REMOVE #m.#t.#p, #m.#t.#e", "#m.#t.#e = :v AND attribute_exists(#m.#t.#s)"
		}
		if a.removeIfUnchanged(ctx, u.ID, expression, condition, names, numberValue(pending)) {
			if u.MFAEnabled() {
				u.MFA.TOTP.PendingSecretEnc, u.MFA.TOTP.PendingExpiresAt = "", 0
			} else {
				u.MFA = nil
			}
		}
	}
	return u
}

// failuresCondition protege la poda: el contador solo se borra si no cambió desde que se leyó.
func failuresCondition(u domain.User) (string, types.AttributeValue) {
	if u.FailedLoginsAt == 0 {
		// Estado previo a la ventana: no hay instante que comparar.
		return "attribute_not_exists(failedLoginsAt)", nil
	}
	return "failedLoginsAt = :v", numberValue(u.FailedLoginsAt)
}

// removeIfUnchanged ejecuta un REMOVE solo si el atributo sigue como se leyó. `value` alimenta :v en la condición
// y es nil cuando la condición no lo usa (DynamoDB rechaza valores sin referencia).
func (a *App) removeIfUnchanged(ctx context.Context, userID, expression, condition string, names map[string]string, value types.AttributeValue) bool {
	var values map[string]types.AttributeValue
	if value != nil {
		values = map[string]types.AttributeValue{":v": value}
	}
	_, err := a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &a.Table,
		Key:                       userKey(userID),
		UpdateExpression:          aws.String(expression),
		ConditionExpression:       aws.String(condition),
		ExpressionAttributeNames:  names,
		ExpressionAttributeValues: values,
	})
	return err == nil
}
