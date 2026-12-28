package functions

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const (
	challengeLifetime    = 5 * time.Minute
	challengeMaxAttempts = 5
	challengeKindVerify  = "verify"
	challengeKindSetup   = "setup"
	challengeIDLength    = 43
)

// mfaChallenge es el estado entre la clave correcta y el código MFA. Solo se guarda el hash del
// identificador, de modo que leer la tabla no permite completar un inicio de sesión.
type mfaChallenge struct {
	PK        string `dynamodbav:"pk"`
	SK        string `dynamodbav:"sk"`
	UserID    string `dynamodbav:"userId"`
	Kind      string `dynamodbav:"kind"`
	SecretEnc string `dynamodbav:"secretEnc,omitempty"`
	Attempts  int    `dynamodbav:"attempts"`
	ExpiresAt int64  `dynamodbav:"expiresAt"`
}

var errChallengeInvalid = errors.New("desafío MFA inválido o expirado")

func newChallengeID() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generar desafío: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func challengePK(id string) string {
	sum := sha256.Sum256([]byte(id))
	return "AUTH_CHALLENGE#" + hex.EncodeToString(sum[:])
}

func createChallenge(ctx context.Context, a *App, kind, userID, secretEnc string) (string, error) {
	id, err := newChallengeID()
	if err != nil {
		return "", err
	}
	err = put(ctx, a, mfaChallenge{PK: challengePK(id), SK: "MFA", UserID: userID, Kind: kind, SecretEnc: secretEnc, ExpiresAt: time.Now().Add(challengeLifetime).Unix()})
	return id, err
}

func loadChallenge(ctx context.Context, a *App, id string) (mfaChallenge, error) {
	var ch mfaChallenge
	if len(id) != challengeIDLength || get(ctx, a, challengePK(id), "MFA", &ch) != nil || ch.ExpiresAt < time.Now().Unix() {
		return mfaChallenge{}, errChallengeInvalid
	}
	return ch, nil
}

// bumpChallengeAttempts cuenta el intento de forma atómica y devuelve false al superar el máximo.
func bumpChallengeAttempts(ctx context.Context, a *App, id string) bool {
	_, err := a.DDB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 &a.Table,
		Key:                       map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: challengePK(id)}, "sk": &types.AttributeValueMemberS{Value: "MFA"}},
		UpdateExpression:          aws.String("ADD attempts :one"),
		ConditionExpression:       aws.String("attribute_exists(pk) AND attempts < :limit"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":one": &types.AttributeValueMemberN{Value: "1"}, ":limit": &types.AttributeValueMemberN{Value: fmt.Sprint(challengeMaxAttempts)}},
	})
	return err == nil
}

func deleteChallenge(ctx context.Context, a *App, id string) {
	_ = deleteItem(ctx, a, challengePK(id), "MFA")
}
