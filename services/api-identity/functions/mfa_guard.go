package functions

import (
	"context"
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
)

func userKey(userID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: "USER#" + userID}, "sk": &types.AttributeValueMemberS{Value: "IDENTITY"}}
}

// isLocked indica si la cuenta está en bloqueo temporal.
func isLocked(u domain.User, now time.Time) bool { return u.LockedUntil > now.Unix() }

// registerAuthFailure suma un intento fallido de forma atómica y bloquea la cuenta al llegar al límite.
// Devuelve true cuando este intento activó el bloqueo.
func registerAuthFailure(ctx context.Context, a *App, userID string) bool {
	out, err := a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &a.Table,
		Key:                       userKey(userID),
		UpdateExpression:          aws.String("ADD failedLogins :one"),
		ConditionExpression:       aws.String("attribute_exists(pk)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":one": &types.AttributeValueMemberN{Value: "1"}},
		ReturnValues:              types.ReturnValueUpdatedNew,
	})
	if err != nil {
		return false
	}
	var failures int
	if attributevalue.Unmarshal(out.Attributes["failedLogins"], &failures) != nil || failures < authMaxFailures {
		return false
	}
	_, err = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:        &a.Table,
		Key:              userKey(userID),
		UpdateExpression: aws.String("SET lockedUntil = :until, failedLogins = :zero"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":until": &types.AttributeValueMemberN{Value: fmt.Sprint(time.Now().Add(authLockDuration).Unix())},
			":zero":  &types.AttributeValueMemberN{Value: "0"},
		},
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
		UpdateExpression:    aws.String("REMOVE failedLogins, lockedUntil"),
		ConditionExpression: aws.String("attribute_exists(pk)"),
	})
}
