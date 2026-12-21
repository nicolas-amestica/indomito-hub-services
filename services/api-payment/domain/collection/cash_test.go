package collection

import (
	"errors"
	"reflect"
	"testing"
)

func manualStartup() Startup {
	return Startup{PaymentMode: PaymentModeManual, InstitutionName: "Colegio", Course: "4A", Season: "2027", TotalAmount: 300001, TripID: "trip", ContractID: "contract", ContractVersion: 1, Approved: true, PricePerPayer: 100000, DepositAgreed: 100001, FreeCount: 1, Participants: []Participant{{ID: "a"}, {ID: "b", Free: true}}, DueDates: []string{"2027-01-05", "2027-02-05", "2027-03-05"}}
}

func manualAccount(t *testing.T) Account {
	t.Helper()
	accounts, err := Start(manualStartup())
	if err != nil || len(accounts) != 1 {
		t.Fatalf("manual start failed: %v %d", err, len(accounts))
	}
	return accounts[0]
}

func TestManualStartCreatesSingleExactAccount(t *testing.T) {
	account := manualAccount(t)
	var total int64 = account.DepositAgreed
	for _, i := range account.Installments {
		total += i.Original
	}
	if account.ID != "contract" || account.PaymentMode != PaymentModeManual || account.DepositAgreed != 100001 || total != 300001 || account.OpenAttemptID != "" || !account.Active {
		t.Fatalf("manual account diverged: %+v total=%d", account, total)
	}
	if account.Installments[0].Original != 66668 || account.Installments[1].Original != 66666 {
		t.Fatalf("remainder must go to the first installment: %+v", account.Installments)
	}
	withLookup := manualStartup()
	withLookup.LookupKeys = map[string]string{"contract": "RUT#x"}
	if _, err := Start(withLookup); !errors.Is(err, ErrInvalid) {
		t.Fatal("manual accounts must not accept lookup keys")
	}
	manual := account
	manual.OpenAttemptID = "attempt"
	if manual.Validate() == nil {
		t.Fatal("manual account with open attempt accepted")
	}
}

func TestManualRejectsKhipuFlows(t *testing.T) {
	account := manualAccount(t)
	if _, _, err := OpenAttempt(account, audit("open"), "attempt", "a@example.test"); err == nil {
		t.Fatal("OpenAttempt accepted a MANUAL account")
	}
	attempt := Attempt{ID: "attempt", AccountID: account.ID, InstallmentID: account.Installments[0].ID, Amount: 1}
	if _, err := ConfirmPayment(account, audit("confirm"), attempt, 1, "khipu:abcdefghijkl", "2027-01-01", false); err == nil {
		t.Fatal("ConfirmPayment accepted a MANUAL account")
	}
}

func TestCashInstallmentsPayExactBalanceUntilZero(t *testing.T) {
	account := manualAccount(t)
	for index := range account.Installments {
		change, err := RecordCashInstallment(account, audit("cmd"+string(rune('a'+index))), "cash:receipt-"+string(rune('a'+index)), "2027-01-02")
		if err != nil {
			t.Fatal(err)
		}
		want := account.Installments[index].Original
		if change.Event.Type != "PAYMENT_RECEIVED" || change.Event.Amount != want || change.Event.InstallmentNumber != index+1 || change.Event.PaymentMode != PaymentModeManual || change.Event.InstitutionName != "Colegio" {
			t.Fatalf("wrong event: %+v", change.Event)
		}
		if !reflect.DeepEqual(change.Event.Entries, []Entry{{"CASH", want}, {"CUSTOMER_FUNDS", -want}}) {
			t.Fatalf("unbalanced or wrong accounts: %+v", change.Event.Entries)
		}
		account = change.Account
	}
	if account.Position().InstallmentReceivable != 0 {
		t.Fatal("balance must reach zero")
	}
	if _, err := RecordCashInstallment(account, audit("extra"), "cash:receipt-z", "2027-01-02"); !errors.Is(err, ErrConflict) {
		t.Fatalf("overpayment accepted: %v", err)
	}
}

func TestCashDepositBoundsAndMode(t *testing.T) {
	account := manualAccount(t)
	for _, amount := range []int64{0, -1, 100002} {
		if _, err := RecordCashDeposit(account, audit("bad"), amount, "cash:receipt", "2027-01-02"); err == nil {
			t.Fatalf("deposit %d accepted", amount)
		}
	}
	change, err := RecordCashDeposit(account, audit("deposit"), 60000, "cash:receipt", "2027-01-02")
	if err != nil || change.Account.DepositReceived != 60000 || change.Event.Type != "DEPOSIT_RECEIVED" || change.Event.Entries[0] != (Entry{"CASH", 60000}) {
		t.Fatalf("deposit failed: %+v %v", change, err)
	}
	if _, err = RecordCashDeposit(change.Account, audit("rest"), 40001, "cash:receipt2", "2027-01-02"); err != nil {
		t.Fatal(err)
	}
	if _, err = RecordCashDeposit(change.Account, audit("over"), 40002, "cash:receipt3", "2027-01-02"); err == nil {
		t.Fatal("deposit above pending accepted")
	}
	if _, err = RecordCashDeposit(account, audit("ref"), 1, "bank:receipt", "2027-01-02"); err == nil {
		t.Fatal("non cash reference accepted")
	}
	for _, mode := range []string{PaymentModeIndividual, PaymentModeGroup} {
		other := account
		other.PaymentMode = mode
		if _, err = RecordCashDeposit(other, audit("mode"), 1, "cash:r", "2027-01-02"); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s accepted cash deposit", mode)
		}
		if _, err = RecordCashInstallment(other, audit("mode"), "cash:r", "2027-01-02"); !errors.Is(err, ErrConflict) {
			t.Fatalf("%s accepted cash installment", mode)
		}
	}
}

func TestVoidCashPaymentReversesExactly(t *testing.T) {
	account := manualAccount(t)
	paid, err := RecordCashInstallment(account, audit("pay"), "cash:receipt", "2027-01-02")
	if err != nil {
		t.Fatal(err)
	}
	voided, err := VoidCashPayment(paid.Account, audit("void"), paid.Event, "cash-void:id", "2027-01-03")
	if err != nil {
		t.Fatal(err)
	}
	if voided.Event.Type != EventCashPaymentVoided || voided.Account.Installments[0].Paid != 0 || !reflect.DeepEqual(voided.Event.Entries, []Entry{{"CASH", -paid.Event.Amount}, {"CUSTOMER_FUNDS", paid.Event.Amount}}) {
		t.Fatalf("void did not invert: %+v", voided)
	}
	if _, err = VoidCashPayment(voided.Account, audit("again"), paid.Event, "cash-void:id2", "2027-01-03"); !errors.Is(err, ErrConflict) {
		t.Fatalf("second void must not push Paid negative: %v", err)
	}
	deposit, _ := RecordCashDeposit(account, audit("dep"), 500, "cash:dep", "2027-01-02")
	undone, err := VoidCashPayment(deposit.Account, audit("vdep"), deposit.Event, "cash-void:dep", "2027-01-03")
	if err != nil || undone.Account.DepositReceived != 0 {
		t.Fatalf("deposit void failed: %v", err)
	}
	if _, err = VoidCashPayment(account, audit("bank"), Event{Type: "PAYMENT_RECEIVED", AccountID: account.ID, Amount: 5, Reference: "bank:x"}, "cash-void:x", "2027-01-03"); err == nil {
		t.Fatal("non cash payment voided")
	}
	group := paid.Account
	group.PaymentMode = PaymentModeGroup
	if _, err = VoidCashPayment(group, audit("grp"), paid.Event, "cash-void:g", "2027-01-03"); !errors.Is(err, ErrConflict) {
		t.Fatal("non MANUAL account voided")
	}
}

func TestProjectCashBankOnlyIsUnchangedAndCashIsSeparate(t *testing.T) {
	bank := Event{Audit: audit("bank"), TripID: "trip", EffectiveDate: "2027-01-02", Entries: []Entry{{"BANK", 1000}, {"CUSTOMER_FUNDS", -1000}}}
	out := Event{Audit: audit("out"), TripID: "trip", EffectiveDate: "2027-01-03", Entries: []Entry{{"BANK", -300}, {"SUPPLIER_ADVANCES", 300}}}
	got, err := ProjectCash(50, "2027-01-01", "2027-01-31", "trip", []Event{bank, out})
	if err != nil || got != (CashPeriod{Opening: 50, Inflows: 1000, Outflows: 300, Closing: 750}) {
		t.Fatalf("bank-only projection changed: %+v %v", got, err)
	}
	cash := Event{Audit: audit("cash"), TripID: "trip", EffectiveDate: "2027-01-04", Entries: []Entry{{"CASH", 400}, {"CUSTOMER_FUNDS", -400}}}
	void := Event{Audit: audit("void"), TripID: "trip", EffectiveDate: "2027-01-05", Entries: []Entry{{"CASH", -100}, {"CUSTOMER_FUNDS", 100}}}
	got, err = ProjectCash(50, "2027-01-01", "2027-01-31", "trip", []Event{bank, out, cash, void})
	if err != nil || got != (CashPeriod{Opening: 50, Inflows: 1000, Outflows: 300, CashInflows: 400, CashOutflows: 100, Closing: 1050}) {
		t.Fatalf("cash line wrong: %+v %v", got, err)
	}
	other := cash
	other.Audit = audit("other")
	other.TripID = "other"
	got, _ = ProjectCash(0, "2027-01-01", "2027-01-31", "trip", []Event{other})
	if got.CashInflows != 0 || got.Closing != 0 {
		t.Fatal("other trip leaked into projection")
	}
}
