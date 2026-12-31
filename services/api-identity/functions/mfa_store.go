package functions

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

// Las actualizaciones de MFA son parciales y condicionales a propósito: reescribir el mapa completo
// con una copia leída antes podría revertir el último paso TOTP aceptado y reabrir la repetición de códigos.

// advanceTOTPStep registra el paso aceptado solo si es posterior al guardado. Es la defensa contra
// reutilizar un código, incluso con dos solicitudes simultáneas.
func advanceTOTPStep(ctx context.Context, a *App, userID string, step int64) bool {
	_, err := a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:           &a.Table,
		Key:                 userKey(userID),
		UpdateExpression:    aws.String("SET #m.#t.#l = :step"),
		ConditionExpression: aws.String("attribute_exists(#m.#t.#s) AND (attribute_not_exists(#m.#t.#l) OR #m.#t.#l < :step)"),
		ExpressionAttributeNames: map[string]string{
			"#m": "mfa", "#t": "totp", "#l": "lastStep", "#s": "secretEnc",
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{":step": &types.AttributeValueMemberN{Value: fmt.Sprint(step)}},
	})
	return err == nil
}

// replaceRecoveryHashes cambia la lista de códigos solo si no cambió desde que se leyó.
func replaceRecoveryHashes(ctx context.Context, a *App, userID string, old, next []string) bool {
	oldValue, err := attributevalue.Marshal(old)
	if err != nil {
		return false
	}
	nextValue, err := attributevalue.Marshal(next)
	if err != nil {
		return false
	}
	_, err = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &a.Table,
		Key:                       userKey(userID),
		UpdateExpression:          aws.String("SET #m.#r = :next"),
		ConditionExpression:       aws.String("#m.#r = :old"),
		ExpressionAttributeNames:  map[string]string{"#m": "mfa", "#r": "recoveryHashes"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":next": nextValue, ":old": oldValue},
	})
	return err == nil
}

// setRecoveryHashes reemplaza la lista de códigos de un usuario con MFA activo.
func setRecoveryHashes(ctx context.Context, a *App, userID string, hashes []string) error {
	value, err := attributevalue.Marshal(hashes)
	if err != nil {
		return err
	}
	_, err = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &a.Table,
		Key:                       userKey(userID),
		UpdateExpression:          aws.String("SET #m.#r = :hashes"),
		ConditionExpression:       aws.String("attribute_exists(#m.#t.#s)"),
		ExpressionAttributeNames:  map[string]string{"#m": "mfa", "#r": "recoveryHashes", "#t": "totp", "#s": "secretEnc"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":hashes": value},
	})
	return err
}

// savePendingTOTP guarda el secreto de una activación o cambio sin tocar el factor vigente.
func savePendingTOTP(ctx context.Context, a *App, u domain.User, sealed string) error {
	expires := time.Now().Add(pendingSetupLifetime).Unix()
	if u.MFAEnabled() {
		_, err := a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
			TableName:                &a.Table,
			Key:                      userKey(u.ID),
			UpdateExpression:         aws.String("SET #m.#t.#p = :secret, #m.#t.#e = :expires"),
			ConditionExpression:      aws.String("attribute_exists(#m.#t.#s)"),
			ExpressionAttributeNames: map[string]string{"#m": "mfa", "#t": "totp", "#p": "pendingSecretEnc", "#e": "pendingExpiresAt", "#s": "secretEnc"},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":secret":  &types.AttributeValueMemberS{Value: sealed},
				":expires": &types.AttributeValueMemberN{Value: fmt.Sprint(expires)},
			},
		})
		return err
	}
	value, err := attributevalue.Marshal(domain.UserMFA{TOTP: &domain.TOTPFactor{PendingSecretEnc: sealed, PendingExpiresAt: expires}})
	if err != nil {
		return err
	}
	_, err = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &a.Table,
		Key:                       userKey(u.ID),
		UpdateExpression:          aws.String("SET #m = :mfa"),
		ConditionExpression:       aws.String("attribute_exists(pk) AND (attribute_not_exists(#m) OR attribute_not_exists(#m.#t.#s))"),
		ExpressionAttributeNames:  map[string]string{"#m": "mfa", "#t": "totp", "#s": "secretEnc"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":mfa": value},
	})
	return err
}

// activateTOTP deja el factor confirmado y los códigos de recuperación. Sirve para activar y para cambiar de dispositivo.
func activateTOTP(ctx context.Context, a *App, userID, sealed string, step int64, recoveryHashes []string) error {
	value, err := attributevalue.Marshal(domain.UserMFA{
		TOTP:           &domain.TOTPFactor{SecretEnc: sealed, EnrolledAt: time.Now().UTC().Format(time.RFC3339), LastStep: step},
		RecoveryHashes: recoveryHashes,
	})
	if err != nil {
		return err
	}
	_, err = a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &a.Table,
		Key:                       userKey(userID),
		UpdateExpression:          aws.String("SET #m = :mfa"),
		ConditionExpression:       aws.String("attribute_exists(pk)"),
		ExpressionAttributeNames:  map[string]string{"#m": "mfa"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":mfa": value},
	})
	return err
}

// completeLoginTOTPSetup consume el desafío y registra el factor con sus códigos en un solo commit.
func completeLoginTOTPSetup(ctx context.Context, a *App, ch mfaChallenge, u domain.User, sealed string, step int64, hashes []string) error {
	value, err := attributevalue.Marshal(domain.UserMFA{
		TOTP:           &domain.TOTPFactor{SecretEnc: sealed, EnrolledAt: time.Now().UTC().Format(time.RFC3339), LastStep: step},
		RecoveryHashes: hashes,
	})
	if err != nil {
		return err
	}
	_, err = a.DDB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Delete: &types.Delete{
			TableName: &a.Table, Key: identityKey(ch.PK, ch.SK),
			ConditionExpression: aws.String("kind = :kind AND userId = :user AND secretEnc = :secret AND expiresAt > :now"),
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":kind":   &types.AttributeValueMemberS{Value: challengeKindSetup},
				":user":   &types.AttributeValueMemberS{Value: u.ID},
				":secret": &types.AttributeValueMemberS{Value: ch.SecretEnc},
				":now":    numberValue(time.Now().Unix()),
			},
		}},
		{Update: &types.Update{
			TableName: &a.Table, Key: userKey(u.ID),
			UpdateExpression:         aws.String("SET #m = :mfa"),
			ConditionExpression:      aws.String("active = :active AND passwordHash = :password AND (attribute_not_exists(#m.#t.#s) OR #m.#t.#s = :empty)"),
			ExpressionAttributeNames: map[string]string{"#m": "mfa", "#t": "totp", "#s": "secretEnc"},
			ExpressionAttributeValues: map[string]types.AttributeValue{
				":mfa":      value,
				":active":   &types.AttributeValueMemberBOOL{Value: true},
				":password": &types.AttributeValueMemberS{Value: u.PasswordHash},
				":empty":    &types.AttributeValueMemberS{Value: ""},
			},
		}},
	}})
	return err
}

// removeMFA elimina todos los factores y el bloqueo de la cuenta.
func removeMFA(ctx context.Context, a *App, userID string) error {
	_, err := a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                &a.Table,
		Key:                      userKey(userID),
		UpdateExpression:         aws.String("REMOVE #m, failedLogins, lockedUntil"),
		ConditionExpression:      aws.String("attribute_exists(pk)"),
		ExpressionAttributeNames: map[string]string{"#m": "mfa"},
	})
	return err
}
