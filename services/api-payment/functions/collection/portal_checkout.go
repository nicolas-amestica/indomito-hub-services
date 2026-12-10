package collection

import (
	"context"
	"encoding/json"
	"errors"
	"net/mail"
	"strings"
	"time"

	domain "ind-hub-api-gox-sls-pri-gh/services/api-payment/domain/collection"
	"ind-hub-api-gox-sls-pri-gh/services/api-payment/providers"

	"github.com/aws/aws-lambda-go/events"
	"github.com/oklog/ulid/v2"
)

// PortalApp coordina acciones de una cuenta autorizada sin recibir importes del navegador.
type PortalApp struct {
	Accounts        Service
	Gateway         CheckoutGateway
	URLs            CheckoutURLs
	Now             func() time.Time
	CheckoutEnabled bool
	Stage           string
	PaymentMode     string
	Recaptcha       interface {
		Assess(context.Context, string, string, string, string) error
	}
}

// PortalAttempt excluye correo, referencias bancarias y datos internos de la cuenta.
type PortalAttempt struct {
	ID                           string `json:"id"`
	Status                       string `json:"status"`
	InstallmentNumber            int    `json:"installmentNumber,omitempty"`
	PaymentURL                   string `json:"paymentUrl,omitempty"`
	ReceiptReady                 bool   `json:"receiptReady,omitempty"`
	ReceiptStatus                string `json:"receiptStatus,omitempty"`
	ReceiptDeliveryStatus        string `json:"receiptDeliveryStatus,omitempty"`
	ReceiptRecoveryAvailable     bool   `json:"receiptRecoveryAvailable,omitempty"`
	TaxDocumentStatus            string `json:"taxDocumentStatus,omitempty"`
	TaxDocumentDeliveryStatus    string `json:"taxDocumentDeliveryStatus,omitempty"`
	TaxDocumentRecoveryAvailable bool   `json:"taxDocumentRecoveryAvailable,omitempty"`
	LastCheckedAt                string `json:"lastCheckedAt,omitempty"`
}

func portalResponse(status int, data any) events.APIGatewayV2HTTPResponse {
	body, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return webhookResponse(503)
	}
	return events.APIGatewayV2HTTPResponse{StatusCode: status, Body: string(body), Headers: map[string]string{"content-type": "application/json", "cache-control": "no-store", "referrer-policy": "no-referrer"}}
}
func portalFailure(status int) events.APIGatewayV2HTTPResponse {
	return portalResponse(status, map[string]string{"error": "No fue posible procesar la solicitud. Consulta el estado antes de volver a intentar."})
}

func portalFailureCode(status int, code string) events.APIGatewayV2HTTPResponse {
	return portalResponse(status, map[string]string{"error": code})
}

func validPortalID(id string) bool {
	parsed, err := ulid.ParseStrict(id)
	return err == nil && parsed.String() == id
}

// HandleCheckout valida sesión y correo, reserva y crea un único checkout.
func (a PortalApp) HandleCheckout(ctx context.Context, req events.APIGatewayV2HTTPRequest) events.APIGatewayV2HTTPResponse {
	if req.RequestContext.HTTP.Method != "POST" {
		return portalFailure(405)
	}
	if a.Now == nil || a.Gateway == nil {
		return portalFailure(503)
	}
	var body struct {
		Email          string `json:"email"`
		RecaptchaToken string `json:"recaptchaToken"`
	}
	if len(req.Body) > 12*1024 || decodeAdmin(req, &body) != nil {
		return portalFailure(400)
	}
	address, err := mail.ParseAddress(body.Email)
	_, domainPart, _ := strings.Cut(body.Email, "@")
	if err != nil || address.Address != body.Email || len(body.Email) > 254 || !strings.Contains(domainPart, ".") {
		return portalFailure(400)
	}
	requestID := ""
	for k, v := range req.Headers {
		if strings.EqualFold(k, "Idempotency-Key") {
			if requestID != "" {
				return portalFailure(400)
			}
			requestID = v
		}
	}
	if !validPortalID(requestID) {
		return portalFailure(400)
	}
	if a.Recaptcha == nil {
		return portalFailure(503)
	}
	if captchaErr := a.Recaptcha.Assess(ctx, body.RecaptchaToken, "khipu_checkout", req.RequestContext.HTTP.SourceIP, req.Headers["user-agent"]); captchaErr != nil {
		var assessmentErr *providers.RecaptchaAssessmentError
		if errors.As(captchaErr, &assessmentErr) {
			return portalFailureCode(403, "PAYMENT_SECURITY_REJECTED")
		}
		return portalFailureCode(503, "PAYMENT_SECURITY_UNAVAILABLE")
	}
	account, err := a.Accounts.portalAccount(ctx, req, a.PaymentMode)
	if err != nil {
		return portalFailure(403)
	}
	if (a.PaymentMode != "" && account.EffectivePaymentMode() != a.PaymentMode) || !account.Active || account.Free {
		return portalFailure(409)
	}
	sessionID, _ := req.RequestContext.Authorizer.Lambda["paymentSessionId"].(string)
	if !validPortalID(sessionID) {
		return portalFailure(403)
	}
	id := paymentOperationID("checkout:" + account.ID + ":" + requestID)
	stored, err := a.Accounts.read(ctx, "ATTEMPT#"+id, "META")
	if errors.Is(err, ErrNotFound) {
		// La bandera solo impide crear reservas nuevas. Los intentos ya persistidos
		// siguen disponibles para consulta, conciliación y repetición idempotente.
		if !a.CheckoutEnabled {
			return portalFailureCode(409, "PAYMENT_CHECKOUT_DISABLED")
		}
		audit := domain.Audit{CommandID: id, Actor: "passenger:" + account.ID, Reason: "Solicitud de pago de cuota completa", RecordedAt: a.Now().UTC()}
		_, reserveErr := a.Accounts.ReserveCheckout(ctx, account.ID, account.Version, audit, id, sessionID, body.Email)
		if reserveErr != nil && !errors.Is(reserveErr, domain.ErrConflict) && !errors.Is(reserveErr, ErrReplayMismatch) {
			return portalFailure(503)
		}
		// Recupera el resultado reservado, incluido un comando concurrente idéntico.
		stored, err = a.Accounts.read(ctx, "ATTEMPT#"+id, "META")
	}
	if err != nil {
		return portalFailure(409)
	}
	if stored.Attempt == nil || stored.Attempt.AccountID != account.ID || stored.Attempt.Email != body.Email {
		return portalFailure(409)
	}
	// Una repetición después de confirmación no inicia el cobro de la cuota siguiente.
	if current, readErr := a.attemptView(ctx, account, id); readErr == nil {
		switch current.Status {
		case "CONFIRMED", "REVIEW_REQUIRED", "PROVIDER_REVIEW_REQUIRED", "UNPAID_FINAL", "REVERSED":
			return portalResponse(200, current)
		}
	}
	if account.RequiresPaymentReview() {
		return portalFailure(409)
	}
	_, err = a.Accounts.CreateCheckout(ctx, a.Gateway, a.Stage, account.ID, id, "passenger:"+account.ID, a.URLs, a.Now())
	if err != nil {
		if errors.Is(err, ErrDispatchUncertain) {
			return portalResponse(202, PortalAttempt{ID: id, Status: "RECONCILIATION_REQUIRED"})
		}
		return portalFailure(503)
	}
	account, err = a.Accounts.GetAccount(ctx, account.ID)
	if err != nil {
		return portalFailure(503)
	}
	current, err := a.attemptView(ctx, account, id)
	if err != nil {
		return portalFailure(503)
	}
	return portalResponse(200, current)
}

// HandleAccount refresca la lista de cuotas usando exclusivamente la cuenta de la sesión breve.
func (a PortalApp) HandleAccount(ctx context.Context, req events.APIGatewayV2HTTPRequest) events.APIGatewayV2HTTPResponse {
	if req.RequestContext.HTTP.Method != "GET" {
		return portalFailure(405)
	}
	account, err := a.Accounts.portalAccount(ctx, req, a.PaymentMode)
	if err != nil || (a.PaymentMode != "" && account.EffectivePaymentMode() != a.PaymentMode) {
		return portalFailure(403)
	}
	return portalResponse(200, publicAccountView(account, a.CheckoutEnabled))
}

func (a PortalApp) attemptView(ctx context.Context, account domain.Account, id string) (PortalAttempt, error) {
	r, err := a.Accounts.read(ctx, "ATTEMPT#"+id, "META")
	if err != nil {
		return PortalAttempt{}, err
	}
	if r.Attempt == nil || r.Attempt.AccountID != account.ID || r.Attempt.ID != id {
		return PortalAttempt{}, ErrNotFound
	}
	view := PortalAttempt{ID: id, Status: "RECONCILIATION_REQUIRED", InstallmentNumber: r.Attempt.InstallmentNumber}
	resolution, resolutionErr := a.Accounts.read(ctx, "ATTEMPT#"+id, "RESOLUTION")
	if resolutionErr == nil {
		if resolution.AccountID != account.ID || resolution.Event == nil || resolution.Event.AttemptID != id {
			return PortalAttempt{}, ErrNotFound
		}
		switch resolution.Event.Type {
		case "PAYMENT_ATTEMPT_RESOLVED_UNPAID":
			view.Status = "UNPAID_FINAL"
		case "PAYMENT_REVERSED_BY_PROVIDER":
			view.Status = "REVERSED"
		default:
			return PortalAttempt{}, ErrReplayMismatch
		}
		return view, nil
	}
	if !errors.Is(resolutionErr, ErrNotFound) {
		return PortalAttempt{}, resolutionErr
	}
	outcome, outcomeErr := a.Accounts.read(ctx, "ATTEMPT#"+id, "OUTCOME")
	if outcomeErr == nil {
		if outcome.AccountID != account.ID || outcome.Event == nil || outcome.Event.AccountID != account.ID || outcome.Event.AttemptID != id {
			return PortalAttempt{}, ErrNotFound
		}
		switch outcome.Event.Type {
		case "PAYMENT_RECEIVED":
			view.Status = "CONFIRMED"
			a.addDocumentStates(ctx, account.ID, id, outcome.Event, &view)
		case "PAYMENT_REQUIRES_REVIEW":
			view.Status = "REVIEW_REQUIRED"
		default:
			return PortalAttempt{}, ErrReplayMismatch
		}
		return view, nil
	}
	if !errors.Is(outcomeErr, ErrNotFound) {
		return PortalAttempt{}, outcomeErr
	}
	providerState, providerStateErr := a.Accounts.read(ctx, "ATTEMPT#"+id, "PROVIDER_STATUS")
	if providerStateErr == nil {
		if providerState.AccountID != account.ID || providerState.AttemptID != id || providerState.Status == "" {
			return PortalAttempt{}, ErrReplayMismatch
		}
		view.Status = providerState.Status
		if providerState.CheckedAt > 0 {
			view.LastCheckedAt = time.Unix(providerState.CheckedAt, 0).UTC().Format(time.RFC3339)
		}
	} else if !errors.Is(providerStateErr, ErrNotFound) {
		return PortalAttempt{}, providerStateErr
	}
	checkout, err := a.Accounts.read(ctx, "ATTEMPT#"+id, "CHECKOUT")
	if errors.Is(err, ErrNotFound) {
		return view, nil
	}
	if err != nil {
		return PortalAttempt{}, err
	}
	if checkout.AccountID != account.ID || checkout.Checkout == nil {
		return PortalAttempt{}, ErrNotFound
	}
	ref := "khipu:" + checkout.Checkout.PaymentID
	c, err := a.Accounts.confirmedPayment(ctx, paymentOperationID(ref), account.ID, ref)
	if err == nil {
		view.Status = "CONFIRMED"
		if c.Event.Type == "PAYMENT_REQUIRES_REVIEW" {
			view.Status = "REVIEW_REQUIRED"
		} else {
			a.addDocumentStates(ctx, account.ID, id, &c.Event, &view)
		}
		return view, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return PortalAttempt{}, err
	}
	if view.Status == "RECONCILIATION_REQUIRED" && account.Active && !account.RequiresPaymentReview() && account.OpenAttemptID == id && checkout.Checkout.ExpiresAt.After(a.Now()) {
		view.Status = "PENDING_PAYMENT"
		view.PaymentURL = checkout.Checkout.PaymentURL
	}
	return view, nil
}

func (a PortalApp) addDocumentStates(ctx context.Context, accountID, attemptID string, event *domain.Event, view *PortalAttempt) {
	if view == nil || event == nil || event.Type != "PAYMENT_RECEIVED" || event.AccountID != accountID || event.AttemptID != attemptID || !strings.HasPrefix(event.Reference, "khipu:") {
		return
	}
	receiptID := paymentOperationID(event.Reference)
	view.ReceiptStatus = "PREPARING"
	view.ReceiptDeliveryStatus = "PENDING"
	receipt, receiptErr := a.Accounts.read(ctx, "RECEIPT#"+receiptID, "META")
	if receiptErr == nil && receipt.Event != nil && receipt.Event.Type == "PAYMENT_RECEIVED" {
		view.ReceiptReady = validReceiptDocument(receipt, accountID, receiptID, attemptID)
		if view.ReceiptReady {
			view.ReceiptStatus = "AVAILABLE"
		}
		switch receipt.Status {
		case "SENT":
			view.ReceiptDeliveryStatus = "SMTP_ACCEPTED"
		case "DELIVERY_RETRY":
			view.ReceiptDeliveryStatus = "FAILED_RETRYING"
			view.ReceiptRecoveryAvailable = true
		case "DELIVERY_FAILED":
			view.ReceiptDeliveryStatus = "FAILED"
			view.ReceiptRecoveryAvailable = true
		case "DOCUMENT_READY":
			if receipt.DeliveryMode == "DOCUMENT_ONLY" {
				view.ReceiptDeliveryStatus = "NOT_REQUESTED"
			}
		case "PENDING_DOCUMENT", "":
			// Estado compatible con registros anteriores y trabajos aún pendientes.
		default:
			view.ReceiptDeliveryStatus = "UNKNOWN"
			view.ReceiptRecoveryAvailable = true
		}
	}

	view.TaxDocumentStatus = "PREPARING"
	tax, taxErr := a.Accounts.read(ctx, "TAX_REQUEST#"+receiptID, "META")
	if taxErr != nil || tax.TaxRequest == nil {
		return
	}
	request := tax.TaxRequest
	switch request.Status {
	case taxStatusReady, taxStatusIssuing, taxStatusPending:
		view.TaxDocumentStatus = "PREPARING"
	case taxStatusSubmitted:
		view.TaxDocumentStatus = "SUBMITTED"
	case taxStatusAccepted:
		view.TaxDocumentStatus = "ACCEPTED"
	case taxStatusAcceptedRepair:
		view.TaxDocumentStatus = "ACCEPTED_WITH_REPAIRS"
	case taxStatusRejected:
		if request.ReissuedBy != "" {
			view.TaxDocumentStatus = "REISSUE_PENDING"
		} else {
			view.TaxDocumentStatus = "REJECTED"
		}
		view.TaxDocumentRecoveryAvailable = true
	default:
		view.TaxDocumentStatus = "UNKNOWN"
		view.TaxDocumentRecoveryAvailable = true
	}
	if request.DeliveryStatus != "" {
		view.TaxDocumentDeliveryStatus = request.DeliveryStatus
	}
	if request.DeliveryStatus == "FAILED" || request.DeliveryStatus == "FAILED_RETRYING" || request.DeliveryStatus == "UNKNOWN" {
		view.TaxDocumentRecoveryAvailable = true
	}
}

// HandleAttempt consulta solo intentos pertenecientes a la cuenta autorizada.
func (a PortalApp) HandleAttempt(ctx context.Context, req events.APIGatewayV2HTTPRequest) events.APIGatewayV2HTTPResponse {
	if req.RequestContext.HTTP.Method != "GET" {
		return portalFailure(405)
	}
	if a.Now == nil {
		return portalFailure(503)
	}
	id := req.PathParameters["id"]
	if !validPortalID(id) {
		return portalFailure(404)
	}
	account, err := a.Accounts.portalAccount(ctx, req, a.PaymentMode)
	if err != nil || (a.PaymentMode != "" && account.EffectivePaymentMode() != a.PaymentMode) {
		return portalFailure(403)
	}
	view, err := a.attemptView(ctx, account, id)
	if errors.Is(err, ErrNotFound) {
		return portalFailure(404)
	}
	if err != nil {
		return portalFailure(503)
	}
	return portalResponse(200, view)
}
