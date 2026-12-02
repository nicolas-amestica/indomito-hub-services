package collection

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"ind-hub-api-gox-sls-pri-gh/libs/lambdautil"
	domain "ind-hub-api-gox-sls-pri-gh/services/api-payment/domain/collection"
	"ind-hub-api-gox-sls-pri-gh/services/api-payment/providers"
)

type AttemptReconciliationApp struct {
	Accounts  Service
	Inspector PaymentInspector
	Deleter   pendingPaymentDeleter
	Verifier  PaymentVerifier
	Zone      *time.Location
	Now       func() time.Time
}
type AttemptReconciliationRequest struct {
	CommandID              string `json:"commandId"`
	PaymentID              string `json:"paymentId"`
	Reason                 string `json:"reason"`
	DeletePendingPaymentID string `json:"deletePendingPaymentId"`
}

func (a AttemptReconciliationApp) Handle(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	actor, denied := annexAdminIdentity(req)
	if denied != nil {
		return *denied, nil
	}
	attemptID := req.PathParameters["attemptId"]
	if req.RequestContext.HTTP.Method != "POST" || !validPortalID(attemptID) || a.Now == nil || a.Zone == nil || a.Inspector == nil || a.Verifier == nil {
		return adminFailure(req, 400, "INVALID_REQUEST")
	}
	var body AttemptReconciliationRequest
	if decodeAdmin(req, &body) != nil || !validPortalID(body.CommandID) || len(strings.TrimSpace(body.Reason)) < 5 || len(body.Reason) > 500 || (body.PaymentID != "" && !checkoutPaymentID.MatchString(body.PaymentID)) {
		return adminFailure(req, 400, "INVALID_REQUEST")
	}
	commandID := paymentOperationID("attempt-reconciliation:" + attemptID + ":" + body.CommandID)
	recordedAt := a.Now().UTC()
	audit := domain.Audit{CommandID: commandID, Actor: actor, Reason: strings.TrimSpace(body.Reason), RecordedAt: recordedAt}
	if body.DeletePendingPaymentID != "" {
		if a.Deleter == nil || body.PaymentID != "" || !checkoutPaymentID.MatchString(body.DeletePendingPaymentID) {
			return adminFailure(req, 400, "INVALID_REQUEST")
		}
		if err := a.Accounts.deleteExpiredCheckout(ctx, a.Inspector, a.Deleter, attemptID, body.DeletePendingPaymentID, audit, recordedAt); err != nil {
			logDeletionFailure(req, attemptID, "delete_request", err)
			return domainFailure(req, err)
		}
		log.Printf("khipu deletion accepted traceId=%q attemptId=%q", req.RequestContext.RequestID, attemptID)
	}
	state, err := a.Accounts.ReconcileProviderAttempt(ctx, a.Inspector, a.Verifier, attemptID, body.PaymentID, audit, a.Now(), a.Zone)
	if err != nil {
		if body.DeletePendingPaymentID != "" {
			logDeletionFailure(req, attemptID, "verify_after_delete", err)
		}
		return domainFailure(req, err)
	}
	if body.DeletePendingPaymentID == "" && a.Deleter != nil && state.Status == "PENDING" &&
		pendingExpiredForDeletion(state.providerPayment, state.Amount, recordedAt) {
		attempt, _, checkErr := a.Accounts.expiredOpenCheckout(ctx, attemptID, state.PaymentID, recordedAt)
		state.CanDelete = checkErr == nil && attempt.Amount == state.Amount
	}
	return lambdautil.SuccessResponseWithHeaders(200, state, map[string]string{"cache-control": "no-store"})
}

func AttemptReconciliationHandler(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	if _, denied := annexAdminIdentity(req); denied != nil {
		return *denied, nil
	}
	webhook, err := getWebhookApp(ctx)
	if err != nil {
		return adminFailure(req, 502, "PAYMENT_SERVICE_UNAVAILABLE")
	}
	inspector, ok := webhook.Verifier.(PaymentInspector)
	if !ok {
		return adminFailure(req, 502, "PAYMENT_SERVICE_UNAVAILABLE")
	}
	deleter, _ := webhook.Verifier.(pendingPaymentDeleter)
	return (AttemptReconciliationApp{Accounts: webhook.Accounts, Inspector: inspector, Deleter: deleter, Verifier: webhook.Verifier, Zone: webhook.Zone, Now: time.Now}).Handle(ctx, req)
}

func logDeletionFailure(req events.APIGatewayV2HTTPRequest, attemptID, phase string, err error) {
	var providerErr *providers.KhipuError
	switch {
	case errors.As(err, &providerErr):
		log.Printf("khipu deletion failed traceId=%q attemptId=%q phase=%s providerCode=%s providerHTTP=%d",
			req.RequestContext.RequestID, attemptID, phase, providerErr.Code, providerErr.HTTPStatus)
	case errors.Is(err, context.DeadlineExceeded):
		log.Printf("khipu deletion failed traceId=%q attemptId=%q phase=%s cause=deadline",
			req.RequestContext.RequestID, attemptID, phase)
	default:
		log.Printf("khipu deletion failed traceId=%q attemptId=%q phase=%s errorType=%T",
			req.RequestContext.RequestID, attemptID, phase, err)
	}
}
