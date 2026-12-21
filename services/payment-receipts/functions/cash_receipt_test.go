package functions

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

const (
	testDeliveryA = "01ARZ3NDEKTSV4RRFFQ69G5FAA"
	testDeliveryB = "01ARZ3NDEKTSV4RRFFQ69G5FAB"
)

func cashRow(mutate func(*receiptRow)) receiptRow {
	return regressionRow("PAYMENT_RECEIVED", 4, func(r *receiptRow) {
		r.ReceiptEmail = "payer@example.test"
		r.Event.PaymentMode = "MANUAL"
		r.Event.Reference = "cash:01ARZ3NDEKTSV4RRFFQ69G5FAV"
		r.Event.InstitutionName, r.Event.Course, r.Event.Season = "Colegio Indómito", "4 medio A", "Temporada 2027"
		r.Event.Entries = []financialEntry{{Account: "CASH", Amount: 150000}, {Account: "CUSTOMER_FUNDS", Amount: -150000}}
		if mutate != nil {
			mutate(r)
		}
	})
}

func TestCashReceiptModelAndRender(t *testing.T) {
	t.Setenv("APP_STAGE", "prd")
	t.Setenv("RECEIPT_VERIFICATION_URL", "https://pagos.dev.girasindomito.cl/verificar-comprobante")
	model, err := buildReceiptModel(cashRow(nil))
	if err != nil || !model.Cash {
		t.Fatalf("cash=%v err=%v", model.Cash, err)
	}
	cash, err := renderReceipt(model)
	if err != nil || !bytes.HasPrefix(cash.Bytes, []byte("%PDF")) {
		t.Fatalf("render: %v", err)
	}
	// The same event without the cash prefix renders as before: the legend is exclusive to cash:.
	other := cashRow(func(r *receiptRow) { r.Event.Reference = "bank:ref-1" })
	otherModel, err := buildReceiptModel(other)
	if err != nil || otherModel.Cash {
		t.Fatalf("bank reference must not be cash: %v", err)
	}
	bank, err := renderReceipt(otherModel)
	if err != nil {
		t.Fatal(err)
	}
	if bank.SHA256 == cash.SHA256 {
		t.Fatal("cash receipt must differ from non-cash receipt")
	}
	noRef := cashRow(func(r *receiptRow) { r.Event.Reference = "" })
	noRefModel, _ := buildReceiptModel(noRef)
	plain, _ := renderReceipt(noRefModel)
	if plain.SHA256 != bank.SHA256 {
		t.Fatal("non-cash references must not influence the render")
	}
}

func TestCashReceiptRequiresManualCashEntries(t *testing.T) {
	t.Setenv("RECEIPT_VERIFICATION_URL", "https://pagos.dev.girasindomito.cl/verificar-comprobante")
	for name, mutate := range map[string]func(*receiptRow){
		"wrong mode":   func(r *receiptRow) { r.Event.PaymentMode = "GROUP" },
		"no cash line": func(r *receiptRow) { r.Event.Entries = []financialEntry{{Account: "BANK", Amount: 150000}} },
		"credit cash":  func(r *receiptRow) { r.Event.Entries[0].Amount = -150000 },
		"wrong type":   func(r *receiptRow) { r.Event.Type = "PAYMENT_REQUIRES_REVIEW" },
	} {
		if _, err := buildReceiptModel(cashRow(mutate)); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if _, err := buildReceiptModel(cashRow(func(r *receiptRow) { r.Event.Type = "DEPOSIT_RECEIVED" })); err != nil {
		t.Fatalf("deposit rejected: %v", err)
	}
}

func TestCashMailMessageIsClearAndMentionsNoBoletaOrPortal(t *testing.T) {
	t.Setenv("APP_STAGE", "prd")
	t.Setenv("RECEIPT_VERIFICATION_URL", "https://pagos.dev.girasindomito.cl/verificar-comprobante")
	model, err := buildReceiptModel(cashRow(nil))
	if err != nil {
		t.Fatal(err)
	}
	message, err := buildMailMessage("Giras Indomito <no-reply@girasindomito.cl>", "family@example.test", model, testDeliveryA, []byte("pdf"))
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if _, err = message.WriteTo(&output); err != nil {
		t.Fatal(err)
	}
	raw := output.String()
	if !strings.Contains(raw, "comprobante de pago en efectivo") {
		t.Fatal("subject must identify the cash receipt")
	}
	lower := strings.ToLower(raw)
	for _, forbidden := range []string{"khipu", "consulta el portal", "boleta adjunta"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("unexpected %q", forbidden)
		}
	}
}

// deliveryStore is an in-memory store that tracks one DELIVERY# row per recipient.
type deliveryStore struct {
	rows    map[string]*receiptRow
	sent    map[string]int
	failed  map[string]int
	jobDone map[string]string
}

func (s *deliveryStore) get(_ context.Context, id string) (receiptRow, error) {
	return *s.rows[id], nil
}
func (s *deliveryStore) claim(context.Context, string, string) (bool, error) { return true, nil }
func (s *deliveryStore) documentReady(context.Context, string, string, string, string) error {
	return nil
}
func (s *deliveryStore) sentUpdate(id string) { s.sent[id]++; s.rows[id].Status = statusSent }
func (s *deliveryStore) failed2(id string)    { s.failed[id]++ }
func (s *deliveryStore) finishJob(_ context.Context, _, id, status, _ string) error {
	s.jobDone[id] = status
	return nil
}

// perDeliveryStore binds the shared state to one delivery id at a time.
type perDeliveryStore struct {
	*deliveryStore
	current string
}

func (s perDeliveryStore) sent(_ context.Context, id, _ string) error {
	s.sentUpdate(id)
	return nil
}
func (s perDeliveryStore) failed(_ context.Context, id, _, _ string) error {
	s.failed2(id)
	return nil
}

type recipientMailer struct {
	sent map[string]int
	fail map[string]error
}

func (m *recipientMailer) send(_ context.Context, to string, _ receiptModel, _ string, _ []byte) error {
	if err := m.fail[to]; err != nil {
		return err
	}
	m.sent[to]++
	return nil
}

func TestMultipleDeliveriesAreIndependent(t *testing.T) {
	t.Setenv("APP_STAGE", "prd")
	t.Setenv("RECEIPT_VERIFICATION_URL", "https://pagos.dev.girasindomito.cl/verificar-comprobante")
	shared := &deliveryStore{rows: map[string]*receiptRow{}, sent: map[string]int{}, failed: map[string]int{}, jobDone: map[string]string{}}
	parent := cashRow(nil)
	shared.rows[testReceiptID] = &parent
	for id, email := range map[string]string{testDeliveryA: "a@example.test", testDeliveryB: "b@example.test"} {
		row := cashRow(func(r *receiptRow) { r.DeliveryID, r.ReceiptEmail = id, email })
		shared.rows[id] = &row
	}
	mailer := &recipientMailer{sent: map[string]int{}, fail: map[string]error{"a@example.test": errors.New("SMTP_NOT_ACCEPTED")}}
	deps := dependencies{
		store:         perDeliveryStore{deliveryStore: shared},
		deliveryStore: func(string) receiptStore { return perDeliveryStore{deliveryStore: shared} },
		documents:     &fakeDocuments{},
		mail:          mailer,
	}
	date := "JOB#2026-10-01"
	if _, err := processJob(context.Background(), job{PK: date, SK: "PENDING#" + testDeliveryA, ReceiptID: testReceiptID, DeliveryID: testDeliveryA}, deps); err == nil {
		t.Fatal("failing recipient must report its own error")
	}
	status, err := processJob(context.Background(), job{PK: date, SK: "PENDING#" + testDeliveryB, ReceiptID: testReceiptID, DeliveryID: testDeliveryB}, deps)
	if err != nil || status != statusSent {
		t.Fatalf("second delivery status=%s err=%v", status, err)
	}
	if mailer.sent["b@example.test"] != 1 || mailer.sent["a@example.test"] != 0 || shared.failed[testDeliveryA] != 1 || shared.failed[testDeliveryB] != 0 || shared.sent[testDeliveryB] != 1 {
		t.Fatalf("sent=%v failed=%v", mailer.sent, shared.failed)
	}
}

func TestVoidedReceiptJobEndsWithoutSendingOrFailing(t *testing.T) {
	t.Setenv("APP_STAGE", "prd")
	t.Setenv("RECEIPT_VERIFICATION_URL", "https://pagos.dev.girasindomito.cl/verificar-comprobante")
	voided := cashRow(func(r *receiptRow) { r.Voided = true })
	store := &fakeStore{row: voided, claimed: true}
	docs, mail := &fakeDocuments{}, &fakeMailer{}
	deps := dependencies{store: store, deliveryStore: func(string) receiptStore { return store }, documents: docs, mail: mail}
	date := "JOB#2026-10-01"
	for _, value := range []job{
		{PK: date, SK: "PENDING#" + testReceiptID, ReceiptID: testReceiptID},
		{PK: date, SK: "PENDING#" + testDeliveryA, ReceiptID: testReceiptID, DeliveryID: testDeliveryA},
	} {
		status, err := processJob(context.Background(), value, deps)
		if err != nil || status != statusVoided {
			t.Fatalf("status=%s err=%v", status, err)
		}
	}
	if docs.writes != 0 || mail.sends != 0 || store.failedCount != 0 || store.sentCount != 0 {
		t.Fatalf("writes=%d sends=%d failed=%d", docs.writes, mail.sends, store.failedCount)
	}
}

func TestAllowedFailureCodesUnchanged(t *testing.T) {
	for _, code := range []string{"RECEIPT_EMAIL_MISSING", "IMMUTABLE_RECEIPT_CONFLICT", "SMTP_NOT_ACCEPTED", "DELIVERY_DEPENDENCY_FAILURE"} {
		if !allowedFailure(code) {
			t.Fatalf("%s must stay allowed", code)
		}
	}
	for _, code := range []string{"VOIDED", "password=secret", "INVALID_RECEIPT", ""} {
		if allowedFailure(code) {
			t.Fatalf("%q must not be allowed", code)
		}
	}
}
