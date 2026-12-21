package collection

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"ind-hub-api-gox-sls-pri-gh/libs/paymentaccess"
	domain "ind-hub-api-gox-sls-pri-gh/services/api-payment/domain/collection"
)

// cashDB extends the shared transactional fake with the Update action and the
// voided guard used only by cash flows. Existing fakes stay untouched.
type cashDB struct{ *transactionDB }

func (d cashDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	var rest, updates []types.TransactWriteItem
	d.mu.Lock()
	for _, w := range in.TransactItems {
		switch {
		case w.Update != nil:
			old := d.items[itemKey(w.Update.Key)]
			if flag, ok := old["voided"].(*types.AttributeValueMemberBOOL); old == nil || (ok && flag.Value) {
				d.mu.Unlock()
				return nil, &types.TransactionCanceledException{}
			}
			updates = append(updates, w)
		case w.ConditionCheck != nil && *w.ConditionCheck.ConditionExpression == "attribute_not_exists(voided) OR voided = :false":
			if flag, ok := d.items[itemKey(w.ConditionCheck.Key)]["voided"].(*types.AttributeValueMemberBOOL); ok && flag.Value {
				d.mu.Unlock()
				return nil, &types.TransactionCanceledException{}
			}
		default:
			rest = append(rest, w)
		}
	}
	d.mu.Unlock()
	out, err := d.transactionDB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: rest}, opts...)
	if err != nil {
		return out, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, w := range updates {
		row := d.items[itemKey(w.Update.Key)]
		row["voided"] = w.Update.ExpressionAttributeValues[":true"]
		row["voidedAt"] = w.Update.ExpressionAttributeValues[":at"]
		row["voidReason"] = w.Update.ExpressionAttributeValues[":reason"]
	}
	return out, nil
}

var cashNow = time.Date(2027, 2, 10, 15, 0, 0, 0, time.UTC)

func cashAccount(mode string) domain.Account {
	return domain.Account{ID: approvedID, TripID: approvedID, ParticipantID: approvedID, PaymentMode: mode, InstitutionName: "Colegio Prueba", Course: "4A", Season: "2027", Version: 1, Active: true, DepositAgreed: 100000, Installments: []domain.Installment{{ID: "0001", DueDate: "2027-01-31", Original: 70000}, {ID: "0002", DueDate: "2027-02-28", Original: 60000}}}
}

func cashFixture(t *testing.T, mode string) (AccountOperationsApp, cashDB) {
	t.Helper()
	db := cashDB{&transactionDB{items: map[string]map[string]types.AttributeValue{}}}
	account := cashAccount(mode)
	for _, row := range []record{{PK: "ACCOUNT#" + approvedID, SK: "META", Version: 1, Account: &account}, {PK: "TRIP#" + approvedID, SK: "META", Status: "ACTIVE", RosterSchemaVersion: 1}, {PK: "TRIP#" + approvedID, SK: "MEMBER#" + approvedID, AccountID: approvedID, TripID: approvedID, Version: 1, Roster: &RosterProjection{AccountID: approvedID, ParticipantID: approvedID, Active: true, Version: 1}}} {
		raw, err := attributevalue.MarshalMap(row)
		if err != nil {
			t.Fatal(err)
		}
		db.items[itemKey(raw)] = raw
	}
	return AccountOperationsApp{Accounts: Service{DB: db, Table: "payments"}, Now: func() time.Time { return cashNow }}, db
}

func cashRequest(body map[string]any) events.APIGatewayV2HTTPRequest {
	raw, _ := json.Marshal(body)
	return events.APIGatewayV2HTTPRequest{Body: string(raw), PathParameters: map[string]string{"id": approvedID}, RequestContext: events.APIGatewayV2HTTPRequestContext{HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: "POST"}, Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{"userId": "operator", "paymentAccess": "admin"}}}}
}

func cashBody(operation, command string, version int64, extra map[string]any) map[string]any {
	body := map[string]any{"commandId": paymentOperationID(command), "version": version, "operation": operation, "reason": "Pago recibido en oficina", "amount": 0, "effectiveDate": "2027-02-09", "emails": []string{"Padre@Example.com", "madre@example.com"}}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func cashReceiptID(command string) string {
	return paymentOperationID("admin:" + approvedID + ":" + paymentOperationID(command))
}

func run(t *testing.T, a AccountOperationsApp, body map[string]any) events.APIGatewayV2HTTPResponse {
	t.Helper()
	response, err := a.Handle(context.Background(), cashRequest(body))
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestCashInstallmentCreatesReceiptTaxRequestAndDeliveries(t *testing.T) {
	a, _ := cashFixture(t, domain.PaymentModeManual)
	if response := run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c1", 1, map[string]any{"reference": "RECIBO-0001"})); response.StatusCode != 200 {
		t.Fatalf("cash installment: %d %s", response.StatusCode, response.Body)
	}
	account, _ := a.Accounts.GetAccount(context.Background(), approvedID)
	if account.Installments[0].Paid != 70000 || account.Version != 2 {
		t.Fatalf("installment not paid: %+v", account)
	}
	receiptID := cashReceiptID("c1")
	receipt, err := a.Accounts.read(context.Background(), "RECEIPT#"+receiptID, "META")
	if err != nil || receipt.ReceiptEmail != "padre@example.com" || receipt.Event.Reference != "cash:RECIBO-0001" || receipt.Event.PaymentMode != domain.PaymentModeManual || receipt.Event.InstitutionName != "Colegio Prueba" || receipt.Event.Course != "4A" || receipt.Event.Season != "2027" || receipt.Event.Entries[0].Account != "CASH" {
		t.Fatalf("receipt record wrong: %+v %v", receipt, err)
	}
	if _, err = a.Accounts.read(context.Background(), "JOB#"+cashNow.Format(time.DateOnly), "PENDING#"+receiptID); err != nil {
		t.Fatal("missing receipt job")
	}
	deliveryID := paymentOperationID("receipt-initial:" + receiptID + ":madre@example.com")
	delivery, err := a.Accounts.read(context.Background(), "RECEIPT#"+receiptID, "DELIVERY#"+deliveryID)
	if err != nil || delivery.ReceiptEmail != "madre@example.com" || delivery.Status != "PENDING_DOCUMENT" {
		t.Fatalf("missing extra delivery: %+v %v", delivery, err)
	}
	if _, err = a.Accounts.read(context.Background(), "JOB#"+cashNow.Format(time.DateOnly), "PENDING#"+deliveryID); err != nil {
		t.Fatal("missing delivery job")
	}
	tax, err := a.Accounts.read(context.Background(), "TAX_REQUEST#"+receiptID, "META")
	if err != nil || tax.TaxRequest == nil || tax.TaxRequest.PaymentMethod != "CASH" || tax.TaxRequest.Status != taxStatusPending || tax.TaxRequest.GrossAmount != 70000 || tax.TaxRequest.Items[0].Description != "Cuota N.º 1 · Colegio Prueba · 4A · 2027" {
		t.Fatalf("tax request wrong: %+v %v", tax.TaxRequest, err)
	}
	queue, err := a.Accounts.read(context.Background(), "TAX_QUEUE#PENDING", tax.TaxRequest.RequestedAt.UTC().Format(time.RFC3339Nano)+"#"+receiptID)
	if err != nil || queue.Status != taxStatusPending {
		t.Fatal("pending cash request must be listed as manual, never READY (the worker only reacts to READY)")
	}
	if _, err = a.Accounts.read(context.Background(), "TRIP#"+approvedID, "CASH#2027-02-09#"+paymentOperationID("admin:"+approvedID+":"+paymentOperationID("c1"))); err != nil {
		t.Fatal("cash movement not projected for treasury")
	}
}

func TestCashOperationsAreIdempotentAndVersioned(t *testing.T) {
	a, db := cashFixture(t, domain.PaymentModeManual)
	body := cashBody("RECORD_CASH_INSTALLMENT", "c1", 1, nil)
	for range 2 {
		if response := run(t, a, body); response.StatusCode != 200 {
			t.Fatalf("status %d %s", response.StatusCode, response.Body)
		}
	}
	if db.commits != 1 {
		t.Fatalf("replay committed %d times", db.commits)
	}
	if response := run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c2", 1, nil)); response.StatusCode != 409 {
		t.Fatalf("stale version accepted: %d", response.StatusCode)
	}
	different := cashBody("RECORD_CASH_INSTALLMENT", "c1", 1, map[string]any{"effectiveDate": "2027-02-08"})
	if response := run(t, a, different); response.StatusCode != 409 {
		t.Fatalf("command reuse with other input accepted: %d", response.StatusCode)
	}
	if response := run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c3", 2, map[string]any{"reference": "auto-x1"})); response.StatusCode != 200 {
		t.Fatal("second installment failed")
	}
	if response := run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c4", 3, nil)); response.StatusCode != 409 {
		t.Fatalf("overpayment accepted: %d", response.StatusCode)
	}
}

func TestCashDepositRecordsInitialPaymentWithGloss(t *testing.T) {
	a, _ := cashFixture(t, domain.PaymentModeManual)
	if response := run(t, a, cashBody("RECORD_CASH_DEPOSIT", "d1", 1, map[string]any{"amount": 40000})); response.StatusCode != 200 {
		t.Fatalf("deposit: %d %s", response.StatusCode, response.Body)
	}
	account, _ := a.Accounts.GetAccount(context.Background(), approvedID)
	if account.DepositReceived != 40000 {
		t.Fatal("deposit not applied")
	}
	tax, err := a.Accounts.read(context.Background(), "TAX_REQUEST#"+cashReceiptID("d1"), "META")
	if err != nil || tax.TaxRequest.Items[0].Description != "Abono inicial · Colegio Prueba · 4A · 2027" || tax.TaxRequest.GrossAmount != 40000 {
		t.Fatalf("deposit tax request wrong: %+v", tax.TaxRequest)
	}
	for _, amount := range []int{0, 60001} {
		if response := run(t, a, cashBody("RECORD_CASH_DEPOSIT", "d2", 2, map[string]any{"amount": amount})); response.StatusCode < 400 {
			t.Fatalf("amount %d accepted", amount)
		}
	}
}

func TestCashOperationsRejectInvalidInputWithoutEffects(t *testing.T) {
	cases := map[string]map[string]any{
		"duplicate emails": {"emails": []string{"a@example.com", "A@example.com"}},
		"invalid email":    {"emails": []string{"Nombre <a@example.com>"}},
		"no emails":        {"emails": []string{}},
		"six emails":       {"emails": []string{"a@e.co", "b@e.co", "c@e.co", "d@e.co", "e@e.co", "f@e.co"}},
		"future date":      {"effectiveDate": "2027-02-12"},
		"amount defined":   {"amount": 100},
		"short reference":  {"reference": "123"},
		"legacy email":     {"email": "a@example.com"},
		"short reason":     {"reason": "no"},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			a, db := cashFixture(t, domain.PaymentModeManual)
			if response := run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c1", 1, extra)); response.StatusCode != 400 || db.commits != 0 {
				t.Fatalf("accepted: %d %s", response.StatusCode, response.Body)
			}
		})
	}
}

func TestCashAndBankOperationsAreSeparatedByMode(t *testing.T) {
	for _, mode := range []string{domain.PaymentModeIndividual, domain.PaymentModeGroup, ""} {
		a, db := cashFixture(t, mode)
		for _, operation := range []string{"RECORD_CASH_INSTALLMENT", "RECORD_CASH_DEPOSIT"} {
			if response := run(t, a, cashBody(operation, "c"+operation, 1, map[string]any{"amount": map[string]int{"RECORD_CASH_DEPOSIT": 1000}[operation]})); response.StatusCode != 409 || db.commits != 0 {
				t.Fatalf("%q accepted %s: %d", mode, operation, response.StatusCode)
			}
		}
		if response := run(t, a, cashBody("VOID_CASH_PAYMENT", "v", 1, map[string]any{"emails": nil, "effectiveDate": "", "receiptId": approvedID})); response.StatusCode < 400 || db.commits != 0 {
			t.Fatalf("%q accepted void: %d", mode, response.StatusCode)
		}
	}
	// Existing bank operations keep working outside MANUAL and are rejected inside it.
	bank := map[string]any{"commandId": paymentOperationID("bank"), "version": 1, "operation": "MANUAL_INSTALLMENT", "reason": "Transferencia verificada", "amount": 0, "reference": "TRANSFER-1", "effectiveDate": "2027-02-09", "email": "payer@example.com"}
	a, _ := cashFixture(t, domain.PaymentModeIndividual)
	if response := run(t, a, bank); response.StatusCode != 200 {
		t.Fatalf("bank operation regressed: %d %s", response.StatusCode, response.Body)
	}
	a, db := cashFixture(t, domain.PaymentModeManual)
	if response := run(t, a, bank); response.StatusCode != 409 || db.commits != 0 {
		t.Fatalf("bank operation accepted on MANUAL: %d", response.StatusCode)
	}
	bank["operation"], bank["amount"], bank["commandId"] = "RECORD_DEPOSIT", 1000, paymentOperationID("bank2")
	if response := run(t, a, bank); response.StatusCode != 409 || db.commits != 0 {
		t.Fatalf("bank deposit accepted on MANUAL: %d", response.StatusCode)
	}
}

func voidBody(command, receiptID string, version int64) map[string]any {
	return map[string]any{"commandId": paymentOperationID(command), "version": version, "operation": "VOID_CASH_PAYMENT", "reason": "Pago registrado por error", "receiptId": receiptID}
}

func TestVoidCashPaymentReversesAndCancelsPendingTaxRequest(t *testing.T) {
	a, db := cashFixture(t, domain.PaymentModeManual)
	run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c1", 1, nil))
	receiptID := cashReceiptID("c1")
	for range 2 {
		if response := run(t, a, voidBody("v1", receiptID, 2)); response.StatusCode != 200 {
			t.Fatalf("void: %d %s", response.StatusCode, response.Body)
		}
	}
	if db.commits != 2 {
		t.Fatalf("void replay committed again: %d", db.commits)
	}
	account, _ := a.Accounts.GetAccount(context.Background(), approvedID)
	if account.Installments[0].Paid != 0 || account.Version != 3 {
		t.Fatalf("payment not reversed: %+v", account)
	}
	receipt, _ := a.Accounts.read(context.Background(), "RECEIPT#"+receiptID, "META")
	listRow, _ := a.Accounts.read(context.Background(), "ACCOUNT#"+approvedID, "RECEIPT#"+receiptID)
	if !receipt.Voided || receipt.VoidedAt == "" || receipt.VoidReason != "Pago registrado por error" || !listRow.Voided || listRow.PaymentMethod != "CASH" || receipt.DocumentKey != "" {
		t.Fatalf("receipt not marked: %+v", receipt)
	}
	tax, _ := a.Accounts.read(context.Background(), "TAX_REQUEST#"+receiptID, "META")
	if tax.TaxRequest.Status != taxStatusCancelled || tax.Status != taxStatusCancelled {
		t.Fatalf("tax request not cancelled: %+v", tax.TaxRequest)
	}
	if _, err := a.Accounts.read(context.Background(), "TAX_QUEUE#PENDING", tax.TaxRequest.RequestedAt.UTC().Format(time.RFC3339Nano)+"#"+receiptID); !errors.Is(err, ErrNotFound) {
		t.Fatal("cancelled request still queued")
	}
	voidEvent, err := a.Accounts.read(context.Background(), "ACCOUNT#"+approvedID, "EVENT#00000000000000000003")
	if err != nil || voidEvent.Event.Type != domain.EventCashPaymentVoided || voidEvent.Event.Entries[0] != (domain.Entry{Account: "CASH", Amount: -70000}) || voidEvent.Event.Entries[1].Amount != 70000 {
		t.Fatalf("inverse event wrong: %+v", voidEvent.Event)
	}
	if response := run(t, a, voidBody("v2", receiptID, 3)); response.StatusCode != 409 {
		t.Fatalf("second void accepted: %d", response.StatusCode)
	}
	if response := run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c2", 3, map[string]any{"reference": "RECIBO-0002"})); response.StatusCode != 200 {
		t.Fatal("the installment must be payable again after voiding")
	}
}

func TestVoidCashPaymentBlockedWhenTaxDocumentLeftPendingState(t *testing.T) {
	for _, status := range []string{taxStatusManualRecorded, taxStatusReady, taxStatusIssuing, taxStatusSubmitted, taxStatusAccepted} {
		t.Run(status, func(t *testing.T) {
			a, db := cashFixture(t, domain.PaymentModeManual)
			run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c1", 1, nil))
			receiptID := cashReceiptID("c1")
			tax, _ := a.Accounts.read(context.Background(), "TAX_REQUEST#"+receiptID, "META")
			tax.TaxRequest.Status, tax.Status = status, status
			raw, _ := attributevalue.MarshalMap(tax)
			db.items[itemKey(raw)] = raw
			commits := db.commits
			if response := run(t, a, voidBody("v1", receiptID, 2)); response.StatusCode != 409 || !strings.Contains(response.Body, "boleta") || db.commits != commits {
				t.Fatalf("void not blocked: %d %s", response.StatusCode, response.Body)
			}
			account, _ := a.Accounts.GetAccount(context.Background(), approvedID)
			receipt, _ := a.Accounts.read(context.Background(), "RECEIPT#"+receiptID, "META")
			if account.Installments[0].Paid != 70000 || receipt.Voided {
				t.Fatal("blocked void had effects")
			}
		})
	}
}

func TestVoidCashPaymentRejectsForeignOrNonCashReceipts(t *testing.T) {
	a, db := cashFixture(t, domain.PaymentModeManual)
	foreign := record{PK: "RECEIPT#" + approvedID, SK: "META", ReceiptID: approvedID, Event: &domain.Event{AccountID: "other", Type: "PAYMENT_RECEIVED", Reference: "cash:abc123", Amount: 5}}
	bank := record{PK: "RECEIPT#" + paymentOperationID("bank"), SK: "META", ReceiptID: paymentOperationID("bank"), Event: &domain.Event{AccountID: approvedID, Type: "PAYMENT_RECEIVED", Reference: "bank:abc123", Amount: 5}}
	for _, row := range []record{foreign, bank} {
		raw, _ := attributevalue.MarshalMap(row)
		db.items[itemKey(raw)] = raw
	}
	for _, id := range []string{approvedID, bank.ReceiptID, paymentOperationID("missing")} {
		if response := run(t, a, voidBody("v", id, 1)); response.StatusCode != 404 || db.commits != 0 {
			t.Fatalf("void of %s: %d", id, response.StatusCode)
		}
	}
}

func cashReceiptWithDocument(t *testing.T, a AccountOperationsApp, db cashDB) (ReceiptsApp, string) {
	t.Helper()
	run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c1", 1, nil))
	receiptID := cashReceiptID("c1")
	row, _ := a.Accounts.read(context.Background(), "RECEIPT#"+receiptID, "META")
	row.DocumentKey = "receipts/" + approvedID + "/" + receiptID + "/v" + "4.pdf"
	row.DocumentSHA256 = strings.Repeat("b", 64)
	row.DocumentVersion = 4
	raw, _ := attributevalue.MarshalMap(row)
	db.items[itemKey(raw)] = raw
	return ReceiptsApp{Accounts: a.Accounts, Now: a.Now}, receiptID
}

func resendRequest(receiptID string, body string) events.APIGatewayV2HTTPRequest {
	return events.APIGatewayV2HTTPRequest{Body: body, PathParameters: map[string]string{"accountId": approvedID, "id": receiptID}, RequestContext: events.APIGatewayV2HTTPRequestContext{HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: "POST"}, Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{"userId": "operator", "paymentAccess": "admin"}}}}
}

func TestAdminResendSupportsSeveralRecipientsIdempotently(t *testing.T) {
	a, db := cashFixture(t, domain.PaymentModeManual)
	receipts, receiptID := cashReceiptWithDocument(t, a, db)
	command := paymentOperationID("resend")
	body := `{"commandId":"` + command + `","emails":["Uno@Example.com","dos@example.com","uno@example.com"]}`
	response := receipts.HandleAdminResend(context.Background(), resendRequest(receiptID, body))
	var envelope struct {
		Data struct {
			Status      string   `json:"status"`
			DeliveryID  string   `json:"deliveryId"`
			DeliveryIDs []string `json:"deliveryIds"`
		} `json:"data"`
	}
	if response.StatusCode != 202 || json.Unmarshal([]byte(response.Body), &envelope) != nil || envelope.Data.Status != "QUEUED" || len(envelope.Data.DeliveryIDs) != 2 || envelope.Data.DeliveryID != envelope.Data.DeliveryIDs[0] {
		t.Fatalf("bad response: %d %s", response.StatusCode, response.Body)
	}
	delivery, err := receipts.Accounts.read(context.Background(), "RECEIPT#"+receiptID, "DELIVERY#"+envelope.Data.DeliveryIDs[0])
	if err != nil || delivery.ReceiptEmail != "uno@example.com" {
		t.Fatalf("recipient not normalized: %+v %v", delivery, err)
	}
	commits := db.commits
	if replay := receipts.HandleAdminResend(context.Background(), resendRequest(receiptID, body)); replay.StatusCode != 202 || db.commits != commits || replay.Body != response.Body {
		t.Fatalf("replay not idempotent: %d", replay.StatusCode)
	}
	legacy := `{"commandId":"` + paymentOperationID("legacy") + `","email":"legacy@example.com"}`
	if legacyResponse := receipts.HandleAdminResend(context.Background(), resendRequest(receiptID, legacy)); legacyResponse.StatusCode != 202 || !strings.Contains(legacyResponse.Body, "deliveryIds") {
		t.Fatalf("legacy email regressed: %d %s", legacyResponse.StatusCode, legacyResponse.Body)
	}
	for _, bad := range []string{`{"commandId":"` + command + `","email":"a@e.co","emails":["b@e.co"]}`, `{"commandId":"` + command + `","emails":[]}`, `{"commandId":"` + command + `","emails":["a@e.co","b@e.co","c@e.co","d@e.co","e@e.co","f@e.co"]}`, `{"commandId":"` + command + `","emails":["bad"]}`} {
		if rejected := receipts.HandleAdminResend(context.Background(), resendRequest(receiptID, bad)); rejected.StatusCode != 400 {
			t.Fatalf("accepted %s: %d", bad, rejected.StatusCode)
		}
	}
}

func TestAdminResendRejectsVoidedReceipts(t *testing.T) {
	a, db := cashFixture(t, domain.PaymentModeManual)
	receipts, receiptID := cashReceiptWithDocument(t, a, db)
	if response := run(t, a, voidBody("v1", receiptID, 2)); response.StatusCode != 200 {
		t.Fatalf("void: %d %s", response.StatusCode, response.Body)
	}
	commits := db.commits
	for _, body := range []string{`{"commandId":"` + paymentOperationID("r1") + `","emails":["a@example.com"]}`, `{"commandId":"` + paymentOperationID("r2") + `","email":"a@example.com"}`} {
		if response := receipts.HandleAdminResend(context.Background(), resendRequest(receiptID, body)); response.StatusCode != 409 || db.commits != commits {
			t.Fatalf("voided receipt resent: %d", response.StatusCode)
		}
	}
}

func TestReceiptListExposesCashFields(t *testing.T) {
	a, db := cashFixture(t, domain.PaymentModeManual)
	receipts, receiptID := cashReceiptWithDocument(t, a, db)
	run(t, a, voidBody("v1", receiptID, 2))
	request := resendRequest(receiptID, "")
	request.RequestContext.HTTP.Method = "GET"
	request.PathParameters = map[string]string{"accountId": approvedID}
	response := receipts.HandleList(context.Background(), request)
	var page struct {
		Data ReceiptPage `json:"data"`
	}
	if response.StatusCode != 200 || json.Unmarshal([]byte(response.Body), &page) != nil || len(page.Data.Items) != 1 {
		t.Fatalf("list failed: %d %s", response.StatusCode, response.Body)
	}
	item := page.Data.Items[0]
	if !item.Voided || item.VoidedAt == "" || item.PaymentMethod != "CASH" || len(item.Recipients) != 2 || item.Recipients[0].Email != "padre@example.com" || item.Recipients[1].Email != "madre@example.com" {
		t.Fatalf("cash fields missing: %+v", item)
	}
}

func TestPendingCashTaxRequestIsListedAndRecordableButNotAutomatic(t *testing.T) {
	a, db := cashFixture(t, domain.PaymentModeManual)
	run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c1", 1, nil))
	receiptID := cashReceiptID("c1")
	tax, _ := a.Accounts.read(context.Background(), "TAX_REQUEST#"+receiptID, "META")
	// The automatic worker only issues READY requests; this one must be skipped.
	if tax.TaxRequest.Status == taxStatusReady {
		t.Fatal("cash request would be issued automatically")
	}
	app := TaxDocumentsApp{Accounts: a.Accounts, Now: a.Now}
	request := resendRequest(receiptID, "")
	request.RequestContext.HTTP.Method = "GET"
	request.PathParameters = map[string]string{}
	request.QueryStringParameters = map[string]string{"status": "PENDING"}
	response, err := app.Handle(context.Background(), request)
	if err != nil || response.StatusCode != 200 || !strings.Contains(response.Body, receiptID) || !strings.Contains(response.Body, `"paymentMethod":"CASH"`) {
		t.Fatalf("pending list misses cash request: %d %s", response.StatusCode, response.Body)
	}
	// Explicit SII emission promotes the request to READY (both rows) before issuing.
	issued := ""
	app.IssueNow = func(_ context.Context, id string) error { issued = id; return nil }
	emission := resendRequest(receiptID, "")
	emission.PathParameters = map[string]string{"requestId": receiptID, "action": "emision"}
	response, err = app.Handle(context.Background(), emission)
	if err != nil || response.StatusCode != 200 || issued != receiptID {
		t.Fatalf("emission failed: %d %s", response.StatusCode, response.Body)
	}
	promoted, _ := a.Accounts.read(context.Background(), "TAX_REQUEST#"+receiptID, "META")
	queue, _ := a.Accounts.read(context.Background(), "TAX_QUEUE#PENDING", tax.TaxRequest.RequestedAt.UTC().Format(time.RFC3339Nano)+"#"+receiptID)
	if promoted.TaxRequest.Status != taxStatusReady || queue.Status != taxStatusReady {
		t.Fatalf("promotion incomplete: %s %s", promoted.TaxRequest.Status, queue.Status)
	}
	_ = db
}

func TestKhipuTaxRequestStaysAutomaticAndWithoutCashMethod(t *testing.T) {
	s, db := serviceFixture(t)
	reference := "khipu:abcdefghijkl"
	command := depositCommand("khipu", reference)
	command.Reference, command.ReceiptID = reference, paymentOperationID(reference)
	audit := domain.Audit{CommandID: "khipu", Actor: "system", Reason: "confirmed", RecordedAt: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)}
	attempt := domain.Attempt{ID: "attempt", AccountID: "account", InstallmentID: "0001", InstallmentNumber: 1, Amount: 20000, Email: "a@example.com"}
	account, _ := s.GetAccount(context.Background(), "account")
	account.OpenAttemptID = "attempt"
	raw, _ := attributevalue.MarshalMap(record{PK: "ACCOUNT#account", SK: "META", Version: 1, Account: &account})
	db.items[itemKey(raw)] = raw
	command.ConfirmedAttemptID = "attempt"
	if _, err := s.Apply(context.Background(), command, func(current domain.Account) (domain.Change, error) {
		return domain.ConfirmPayment(current, audit, attempt, 20000, reference, "2026-09-29", false)
	}); err != nil {
		t.Fatal(err)
	}
	tax, err := s.read(context.Background(), "TAX_REQUEST#"+command.ReceiptID, "META")
	if err != nil || tax.TaxRequest.Status != taxStatusReady || tax.TaxRequest.PaymentMethod != "" {
		t.Fatalf("khipu request changed: %+v %v", tax.TaxRequest, err)
	}
	if queue, queueErr := s.read(context.Background(), "TAX_QUEUE#PENDING", tax.TaxRequest.RequestedAt.UTC().Format(time.RFC3339Nano)+"#"+command.ReceiptID); queueErr != nil || queue.Status != taxStatusReady {
		t.Fatal("khipu request must stay READY in the pending queue")
	}
	encoded, _ := json.Marshal(tax.TaxRequest)
	if strings.Contains(string(encoded), "paymentMethod") {
		t.Fatal("paymentMethod leaked into khipu JSON")
	}
}

func TestManualAccountsAreInvisibleToEveryPublicRoute(t *testing.T) {
	ctx := context.Background()
	secret := strings.Repeat("test-only-", 4)
	app := PublicApp{LookupSecret: secret}
	db := cashDB{&transactionDB{items: map[string]map[string]types.AttributeValue{}}}
	account := cashAccount(domain.PaymentModeManual)
	codeKey := "CODE#" + strings.Repeat("a", 64)
	rows := []record{{PK: "ACCOUNT#" + approvedID, SK: "META", Version: 1, Account: &account}, {PK: "TRIP#" + approvedID, SK: "META", Status: "ACTIVE"}, {PK: codeKey, SK: "META", Status: "RESERVED_APPROVED", TripID: approvedID, CodeVersion: 1}}
	for _, row := range rows {
		raw, _ := attributevalue.MarshalMap(row)
		db.items[itemKey(raw)] = raw
	}
	app.Accounts = Service{DB: db, Table: "payments"}
	if _, _, _, err := app.ResolveGroup(ctx, approvedID, "ABC234"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("group lookup resolved MANUAL: %v", err)
	}
	claims := map[string]any{"paymentAccess": "passenger", "paymentAccountId": approvedID, "paymentTripId": approvedID, "paymentSessionId": approvedID, "paymentCodeKey": codeKey}
	request := events.APIGatewayV2HTTPRequest{RequestContext: events.APIGatewayV2HTTPRequestContext{Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: claims}}}
	if _, err := app.Accounts.PassengerAccount(ctx, request); !errors.Is(err, ErrNotFound) {
		t.Fatalf("passenger session reached MANUAL: %v", err)
	}
	group := map[string]any{"paymentAccess": "group", "paymentGroupAccountId": approvedID, "paymentTripId": approvedID, "paymentContractId": approvedID, "paymentSessionId": approvedID, "paymentCodeKey": codeKey, "paymentCodeVersion": "1"}
	request.RequestContext.Authorizer.Lambda = group
	if _, err := app.Accounts.GroupAccount(ctx, request); !errors.Is(err, ErrNotFound) {
		t.Fatalf("group session reached MANUAL: %v", err)
	}
	if _, err := app.Accounts.portalAccount(ctx, request, domain.PaymentModeGroup); !errors.Is(err, ErrNotFound) {
		t.Fatal("portal accepted MANUAL")
	}
	realCode, err := paymentaccess.CodeKey(secret, "ABC234")
	if err != nil {
		t.Fatal(err)
	}
	rutKey, err := paymentaccess.RUTKey(secret, "12.345.678-5")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []record{{PK: realCode, SK: "META", Status: "RESERVED_APPROVED", TripID: approvedID, CodeVersion: 1}, {PK: "TRIP#" + approvedID, SK: rutKey, AccountID: approvedID, TripID: approvedID}} {
		raw, _ := attributevalue.MarshalMap(row)
		db.items[itemKey(raw)] = raw
	}
	if _, err = app.Resolve(ctx, "ABC234", "12.345.678-5"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("individual lookup resolved MANUAL: %v", err)
	}
	if _, _, _, err = app.ResolveGroup(ctx, approvedID, "ABC234"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("group lookup resolved MANUAL with a valid code: %v", err)
	}
	if _, err = app.Accounts.ReserveCheckout(ctx, approvedID, 1, domain.Audit{CommandID: "x", Actor: "s", Reason: "checkout", RecordedAt: cashNow}, paymentOperationID("attempt"), approvedID, "a@example.com"); err == nil {
		t.Fatal("checkout opened for MANUAL")
	}
}
