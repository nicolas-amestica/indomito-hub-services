package collection

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	domain "ind-hub-api-gox-sls-pri-gh/services/api-payment/domain/collection"
)

const (
	paymentMethodCash = "CASH"
	maxCashEmails     = 5
	// taxStatusCancelled marks a pending cash tax request whose payment was voided before any tax document existed.
	taxStatusCancelled = "CANCELLED"
)

var (
	// ErrCashVoidTaxBlocked indicates the tax document already left the pending state, so the payment cannot be voided.
	ErrCashVoidTaxBlocked = errors.New("la boleta asociada ya fue emitida o registrada")
	// ErrCashAlreadyVoided indicates the cash receipt was voided before.
	ErrCashAlreadyVoided = errors.New("el pago en efectivo ya fue anulado")
)

// paymentMethodOf returns the payment method label derived from a movement reference.
func paymentMethodOf(reference string) string {
	if domain.IsCashReference(reference) {
		return paymentMethodCash
	}
	return ""
}

// normalizeEmails validates, trims and lowercases recipients. When strict is set,
// duplicates are rejected; otherwise they are silently collapsed preserving order.
func normalizeEmails(raw []string, strict bool) ([]string, bool) {
	if len(raw) < 1 || len(raw) > maxCashEmails {
		return nil, false
	}
	seen := map[string]bool{}
	result := make([]string, 0, len(raw))
	for _, value := range raw {
		value = strings.ToLower(strings.TrimSpace(value))
		address, err := mail.ParseAddress(value)
		if err != nil || address.Address != value || len(value) > 254 {
			return nil, false
		}
		if seen[value] {
			if strict {
				return nil, false
			}
			continue
		}
		seen[value] = true
		result = append(result, value)
	}
	return result, true
}

// validOperationDate accepts a past or current date in the America/Santiago calendar.
func validOperationDate(now time.Time, value string) (bool, error) {
	date, err := time.Parse(time.DateOnly, value)
	zone, zoneErr := time.LoadLocation("America/Santiago")
	if zoneErr != nil {
		return false, zoneErr
	}
	return err == nil && date.Format(time.DateOnly) <= now.In(zone).Format(time.DateOnly), nil
}

// newCashSalesReceiptRequest builds the tax request for a cash payment. It is created
// pending manual issuance: the automatic worker only reacts to READY requests.
func newCashSalesReceiptRequest(receiptID string, event domain.Event) TaxDocumentRequest {
	request := newManualSalesReceiptRequest(receiptID, event)
	request.PaymentMethod = paymentMethodCash
	request.Status = taxStatusPending
	if event.Type == "DEPOSIT_RECEIVED" {
		description := fmt.Sprintf("Abono inicial · %s · %s · %s", strings.TrimSpace(event.InstitutionName), strings.TrimSpace(event.Course), strings.TrimSpace(event.Season))
		if strings.TrimSpace(event.InstitutionName) == "" && strings.TrimSpace(event.Course) == "" && strings.TrimSpace(event.Season) == "" {
			reference := event.TripID
			if len(reference) > 8 {
				reference = reference[len(reference)-8:]
			}
			description = fmt.Sprintf("Abono inicial Contrato terminado en %s", reference)
		}
		request.Items = []TaxDocumentItem{{Description: description, Quantity: 1, UnitPrice: event.Amount}}
	}
	return request
}

// cashCommandRecords returns the tax request and additional recipient deliveries
// persisted atomically with a cash payment. Other commands yield no rows.
func cashCommandRecords(command Command, event domain.Event) ([]record, error) {
	if !domain.IsCashReference(command.Reference) || command.ReceiptID == "" || (event.Type != "PAYMENT_RECEIVED" && event.Type != "DEPOSIT_RECEIVED") {
		return nil, nil
	}
	if len(command.CashEmails) > maxCashEmails-1 {
		return nil, domain.ErrInvalid
	}
	tax := newCashSalesReceiptRequest(command.ReceiptID, event)
	rows := []record{
		{PK: "TAX_REQUEST#" + tax.RequestID, SK: "META", TaxRequest: &tax, Status: tax.Status, AccountID: tax.AccountID, TripID: tax.TripID},
		{PK: "TAX_QUEUE#PENDING", SK: tax.RequestedAt.UTC().Format(time.RFC3339Nano) + "#" + tax.RequestID, TaxRequest: &tax, Status: tax.Status, AccountID: tax.AccountID, TripID: tax.TripID},
	}
	date := event.RecordedAt.UTC().Format(time.DateOnly)
	for _, email := range command.CashEmails {
		deliveryID := paymentOperationID("receipt-initial:" + command.ReceiptID + ":" + email)
		hash, err := fingerprint(Command{ID: deliveryID, AccountID: event.AccountID, ReceiptID: command.ReceiptID, Payload: email})
		if err != nil {
			return nil, err
		}
		stored := event
		rows = append(rows,
			record{PK: "RECEIPT#" + command.ReceiptID, SK: "DELIVERY#" + deliveryID, DeliveryID: deliveryID, ReceiptID: command.ReceiptID, AccountID: event.AccountID, ReceiptEmail: email, Fingerprint: hash, RequestedBy: "admin:" + event.Actor, Event: &stored, DocumentVersion: currentReceiptDocumentVersion, Status: "PENDING_DOCUMENT"},
			record{PK: "JOB#" + date, SK: "PENDING#" + deliveryID, DeliveryID: deliveryID, ReceiptID: command.ReceiptID, Status: "PENDING"},
		)
	}
	return rows, nil
}

// loadCashVoid verifies that a cash receipt can still be voided and returns its rows.
func (s Service) loadCashVoid(ctx context.Context, accountID, receiptID string) (record, record, error) {
	receipt, err := s.read(ctx, "RECEIPT#"+receiptID, "META")
	if err != nil {
		return record{}, record{}, err
	}
	if receipt.Event == nil || receipt.Event.AccountID != accountID || !domain.IsCashReference(receipt.Event.Reference) || (receipt.Event.Type != "PAYMENT_RECEIVED" && receipt.Event.Type != "DEPOSIT_RECEIVED") {
		return record{}, record{}, ErrNotFound
	}
	if receipt.Voided {
		return record{}, record{}, ErrCashAlreadyVoided
	}
	tax, err := s.read(ctx, "TAX_REQUEST#"+receiptID, "META")
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return record{}, record{}, domain.ErrConflict
		}
		return record{}, record{}, err
	}
	if tax.TaxRequest == nil || tax.TaxRequest.Status != taxStatusPending {
		return record{}, record{}, ErrCashVoidTaxBlocked
	}
	return receipt, tax, nil
}

// cashVoidWrites returns the guarded writes that mark the receipt as voided and cancel
// the pending tax request. They join the account transaction so no partial state is stored.
func (s Service) cashVoidWrites(ctx context.Context, command Command, a domain.Account, c domain.Change) ([]types.TransactWriteItem, error) {
	if command.VoidReceiptID == "" {
		return nil, nil
	}
	if c.Event.Type != domain.EventCashPaymentVoided {
		return nil, domain.ErrInvalid
	}
	_, tax, err := s.loadCashVoid(ctx, a.ID, command.VoidReceiptID)
	if err != nil {
		return nil, err
	}
	voidedAt := c.Event.RecordedAt.UTC().Format(time.RFC3339)
	notVoided := "attribute_exists(pk) AND (attribute_not_exists(voided) OR voided = :false)"
	values := map[string]types.AttributeValue{
		":true":   &types.AttributeValueMemberBOOL{Value: true},
		":false":  &types.AttributeValueMemberBOOL{Value: false},
		":at":     &types.AttributeValueMemberS{Value: voidedAt},
		":reason": &types.AttributeValueMemberS{Value: c.Event.Reason},
	}
	update := func(pk, sk string) types.TransactWriteItem {
		return types.TransactWriteItem{Update: &types.Update{TableName: &s.Table, Key: key(pk, sk), UpdateExpression: aws.String("SET voided = :true, voidedAt = :at, voidReason = :reason"), ConditionExpression: aws.String(notVoided), ExpressionAttributeValues: values}}
	}
	cancelled := *tax.TaxRequest
	cancelled.Status = taxStatusCancelled
	cancelled.CancelledReason = "CASH_PAYMENT_VOIDED"
	cancel, err := s.put(record{PK: tax.PK, SK: tax.SK, TaxRequest: &cancelled, Status: cancelled.Status, AccountID: cancelled.AccountID, TripID: cancelled.TripID}, "#status = :pending", map[string]types.AttributeValue{":pending": &types.AttributeValueMemberS{Value: taxStatusPending}})
	if err != nil {
		return nil, err
	}
	queueSK := tax.TaxRequest.RequestedAt.UTC().Format(time.RFC3339Nano) + "#" + tax.TaxRequest.RequestID
	dequeue := types.TransactWriteItem{Delete: &types.Delete{TableName: &s.Table, Key: key("TAX_QUEUE#PENDING", queueSK), ConditionExpression: aws.String("#status = :pending"), ExpressionAttributeNames: map[string]string{"#status": "status"}, ExpressionAttributeValues: map[string]types.AttributeValue{":pending": &types.AttributeValueMemberS{Value: taxStatusPending}}}}
	return []types.TransactWriteItem{update("RECEIPT#"+command.VoidReceiptID, "META"), update("ACCOUNT#"+a.ID, "RECEIPT#"+command.VoidReceiptID), cancel, dequeue}, nil
}

// cashOperationInput groups validated cash operation fields.
type cashOperationInput struct {
	transition func(domain.Account) (domain.Change, error)
}

// prepareCashRecord validates a RECORD_CASH_* request and configures the command.
// It returns false when the request is malformed.
func (a AccountOperationsApp) prepareCashRecord(body AccountOperationRequest, commandID string, audit domain.Audit, command *Command) (cashOperationInput, bool, error) {
	valid, err := validOperationDate(a.Now(), body.EffectiveDate)
	if err != nil {
		return cashOperationInput{}, false, err
	}
	emails, emailsOK := normalizeEmails(body.Emails, true)
	reference := body.Reference
	if reference == "" {
		reference = "auto-" + commandID
	} else if len(reference) < 5 || len(reference) > 150 || strings.TrimSpace(reference) != reference {
		valid = false
	}
	if !valid || !emailsOK || body.Email != "" || len(body.InstallmentIDs) > 0 || body.BasisPoints != 0 || body.ReceiptID != "" {
		return cashOperationInput{}, false, nil
	}
	command.Reference = domain.CashReferencePrefix + reference
	command.ReceiptID = commandID
	command.ReceiptEmail = emails[0]
	command.CashEmails = emails[1:]
	if body.Operation == "RECORD_CASH_INSTALLMENT" {
		if body.Amount != 0 {
			return cashOperationInput{}, false, nil
		}
		return cashOperationInput{transition: func(current domain.Account) (domain.Change, error) {
			return domain.RecordCashInstallment(current, audit, command.Reference, body.EffectiveDate)
		}}, true, nil
	}
	if body.Amount <= 0 {
		return cashOperationInput{}, false, nil
	}
	return cashOperationInput{transition: func(current domain.Account) (domain.Change, error) {
		return domain.RecordCashDeposit(current, audit, body.Amount, command.Reference, body.EffectiveDate)
	}}, true, nil
}

// prepareCashVoid validates a VOID_CASH_PAYMENT request. Replays skip the state
// checks so that the same commandId answers idempotently after the payment is voided.
func (a AccountOperationsApp) prepareCashVoid(ctx context.Context, accountID string, body AccountOperationRequest, commandID string, audit domain.Audit, command *Command) (cashOperationInput, bool, error) {
	if !validPortalID(body.ReceiptID) || body.Amount != 0 || body.Reference != "" || body.Email != "" || len(body.Emails) > 0 || body.EffectiveDate != "" || len(body.InstallmentIDs) > 0 || body.BasisPoints != 0 {
		return cashOperationInput{}, false, nil
	}
	command.Reference = "cash-void:" + body.ReceiptID
	command.VoidReceiptID = body.ReceiptID
	zone, err := time.LoadLocation("America/Santiago")
	if err != nil {
		return cashOperationInput{}, false, err
	}
	date := a.Now().In(zone).Format(time.DateOnly)
	var original domain.Event
	if _, readErr := a.Accounts.read(ctx, "COMMAND#"+commandID, "META"); readErr != nil {
		if !errors.Is(readErr, ErrNotFound) {
			return cashOperationInput{}, false, readErr
		}
		receipt, _, loadErr := a.Accounts.loadCashVoid(ctx, accountID, body.ReceiptID)
		if loadErr != nil {
			return cashOperationInput{}, false, loadErr
		}
		original = *receipt.Event
	}
	return cashOperationInput{transition: func(current domain.Account) (domain.Change, error) {
		return domain.VoidCashPayment(current, audit, original, command.Reference, date)
	}}, true, nil
}

// cashFailure maps cash-specific conflicts and falls back to the generic mapping.
func cashFailure(req events.APIGatewayV2HTTPRequest, err error) (events.APIGatewayV2HTTPResponse, error) {
	switch {
	case errors.Is(err, ErrCashVoidTaxBlocked):
		return adminFailure(req, 409, "CASH_VOID_TAX_DOCUMENT_ISSUED")
	case errors.Is(err, ErrCashAlreadyVoided):
		return adminFailure(req, 409, "CASH_PAYMENT_ALREADY_VOIDED")
	}
	return domainFailure(req, err)
}
