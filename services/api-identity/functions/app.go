package functions

import (
	"context"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/go-webauthn/webauthn/webauthn"
	"ind-hub-api-gox-sls-pri-gh/bootstrap"
	"ind-hub-api-gox-sls-pri-gh/libs/awsddb"
	"os"
	"strings"
	"sync"
)

type identityDynamoDB interface {
	awsddb.Client
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

type App struct {
	DDB             identityDynamoDB
	SSM             *ssm.Client
	Table           string
	SecretParam     string
	ResetEmailParam string
	ProfilePhotos   profilePhotoStore
	PhotosBucket    string
	// MFAKeyParam es la ruta SSM SecureString de la clave AES-256 que cifra los secretos TOTP.
	MFAKeyParam string
	// MFAPolicy vale "required" u "optional". Cualquier otro valor se trata como "optional".
	MFAPolicy string
	// MFAIssuer es el nombre que la app autenticadora muestra junto a la cuenta.
	MFAIssuer string
	// PasskeyRPID es el dominio al que quedan atadas las llaves de acceso (el host del sitio, sin esquema).
	PasskeyRPID     string
	PasskeyRPName   string
	PasskeyOrigins  []string
	RefreshEnabled  bool
	webAuthnOnce    sync.Once
	webAuthnClient  *webauthn.WebAuthn
	webAuthnInitErr error
	keyCache        mfaKeyCache
	secretOnce      sync.Once
	secret          string
	secretErr       error
}

var once sync.Once
var instance *App
var appErr error

func GetApp(ctx context.Context) (*App, error) {
	once.Do(func() {
		c := bootstrap.LoadConfig()
		a, e := bootstrap.LoadAWSConfig(ctx, c)
		if e != nil {
			appErr = e
			return
		}
		table := os.Getenv("USERS_TABLE_NAME")
		param := os.Getenv("JWT_SIGNING_SECRET_PARAM")
		resetEmailParam := os.Getenv("PASSWORD_RESET_EMAIL_PARAM")
		photosBucket := os.Getenv("PROFILE_PHOTOS_BUCKET_NAME")
		if table == "" || param == "" || resetEmailParam == "" || photosBucket == "" {
			appErr = fmt.Errorf("configuracion de identidad incompleta")
			return
		}
		issuer := strings.TrimSpace(os.Getenv("MFA_ISSUER"))
		if issuer == "" {
			issuer = "Indomito Hub"
		}
		instance = &App{DDB: awsddb.New(a), SSM: ssm.NewFromConfig(a), Table: table, SecretParam: param, ResetEmailParam: resetEmailParam, ProfilePhotos: s3.NewFromConfig(a), PhotosBucket: photosBucket, MFAKeyParam: os.Getenv("MFA_KEY_PARAM"), MFAPolicy: os.Getenv("MFA_POLICY"), MFAIssuer: issuer, PasskeyRPID: strings.TrimSpace(os.Getenv("PASSKEY_RP_ID")), PasskeyRPName: strings.TrimSpace(os.Getenv("PASSKEY_RP_NAME")), PasskeyOrigins: splitList(os.Getenv("PASSKEY_ORIGINS")), RefreshEnabled: os.Getenv("IDENTITY_REFRESH_ENABLED") == "true"}
	})
	return instance, appErr
}

func (a *App) jwtSecret(ctx context.Context) (string, error) {
	a.secretOnce.Do(func() {
		output, err := a.SSM.GetParameter(ctx, &ssm.GetParameterInput{Name: &a.SecretParam, WithDecryption: aws.Bool(true)})
		if err != nil {
			a.secretErr = fmt.Errorf("leer secreto JWT: %w", err)
			return
		}
		if output.Parameter == nil || output.Parameter.Value == nil {
			a.secretErr = fmt.Errorf("leer secreto JWT: parámetro vacío")
			return
		}
		a.secret = *output.Parameter.Value
	})
	return a.secret, a.secretErr
}

func splitList(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
