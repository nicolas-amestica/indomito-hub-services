package collection

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"ind-hub-api-gox-sls-pri-gh/bootstrap"
	domain "ind-hub-api-gox-sls-pri-gh/services/api-payment/domain/collection"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

func checkoutEnabledFromEnvironment() (bool, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PAYMENTS_CHECKOUT_ENABLED"))) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, errors.New("configuración de checkout inválida")
	}
}

func portalCheckoutHandler(ctx context.Context, req events.APIGatewayV2HTTPRequest, mode string) (events.APIGatewayV2HTTPResponse, error) {
	expectedAccess := "passenger"
	if mode == domain.PaymentModeGroup {
		expectedAccess = "group"
	}
	if req.RequestContext.Authorizer == nil || req.RequestContext.Authorizer.Lambda["paymentAccess"] != expectedAccess {
		return portalFailure(403), nil
	}
	checkoutEnabled, configErr := checkoutEnabledFromEnvironment()
	if configErr != nil {
		return portalFailureCode(503, "PAYMENT_CHECKOUT_CONFIGURATION_INVALID"), nil
	}
	app, err := getWebhookApp(ctx)
	if err != nil {
		return portalFailure(503), nil
	}
	gateway, ok := app.Verifier.(CheckoutGateway)
	if !ok {
		return portalFailure(503), nil
	}
	base, portalBase := strings.TrimRight(os.Getenv("PAYMENTS_BASE_URL"), "/"), strings.TrimRight(os.Getenv("PAYMENTS_PORTAL_URL"), "/")
	if !secureCheckoutURL(base) || !secureCheckoutURL(portalBase) {
		return portalFailure(503), nil
	}
	recaptcha, err := getRecaptcha(ctx)
	if err != nil {
		return portalFailure(503), nil
	}
	stage, err := currentStage()
	if err != nil {
		return portalFailure(503), nil
	}
	portal := PortalApp{Accounts: app.Accounts, Gateway: gateway, Recaptcha: recaptcha, Now: time.Now, CheckoutEnabled: checkoutEnabled, Stage: stage, PaymentMode: mode, URLs: CheckoutURLs{Return: portalBase + "/retorno", Cancel: portalBase + "/cancelado", Notify: base + "/pagos/cuotas/khipu/notificaciones"}}
	return portal.HandleCheckout(ctx, req), nil
}

func portalReadHandler(ctx context.Context, req events.APIGatewayV2HTTPRequest, mode string, attempt bool) (events.APIGatewayV2HTTPResponse, error) {
	expectedAccess := "passenger"
	if mode == domain.PaymentModeGroup {
		expectedAccess = "group"
	}
	if req.RequestContext.Authorizer == nil || req.RequestContext.Authorizer.Lambda["paymentAccess"] != expectedAccess {
		return portalFailure(403), nil
	}
	if _, stageErr := currentStage(); stageErr != nil || os.Getenv("PAYMENTS_TABLE_NAME") == "" {
		return portalFailure(503), nil
	}
	cfg, err := bootstrap.LoadAWSConfig(ctx, bootstrap.LoadConfig())
	if err != nil {
		return portalFailure(503), nil
	}
	portal := PortalApp{Accounts: Service{DB: dynamodb.NewFromConfig(cfg), Table: os.Getenv("PAYMENTS_TABLE_NAME")}, Now: time.Now, CheckoutEnabled: strings.EqualFold(strings.TrimSpace(os.Getenv("PAYMENTS_CHECKOUT_ENABLED")), "true"), PaymentMode: mode}
	if attempt {
		return portal.HandleAttempt(ctx, req), nil
	}
	return portal.HandleAccount(ctx, req), nil
}

func PortalCheckoutHandler(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	return portalCheckoutHandler(ctx, req, domain.PaymentModeIndividual)
}
func PortalAttemptHandler(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	return portalReadHandler(ctx, req, domain.PaymentModeIndividual, true)
}
func PortalAccountHandler(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	return portalReadHandler(ctx, req, domain.PaymentModeIndividual, false)
}
func GroupPortalCheckoutHandler(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	return portalCheckoutHandler(ctx, req, domain.PaymentModeGroup)
}
func GroupPortalAttemptHandler(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	return portalReadHandler(ctx, req, domain.PaymentModeGroup, true)
}
func GroupPortalAccountHandler(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	return portalReadHandler(ctx, req, domain.PaymentModeGroup, false)
}
