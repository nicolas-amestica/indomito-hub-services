package collection

import "strings"

const (
	// CashAccount is the ledger account debited when staff register a cash payment.
	CashAccount = "CASH"
	// CashReferencePrefix prefixes every reference of a cash movement.
	CashReferencePrefix = "cash:"
	// EventCashPaymentVoided is the inverse event emitted when a cash payment is voided.
	EventCashPaymentVoided = "CASH_PAYMENT_VOIDED"
)

// IsCashReference reports whether a reference belongs to a cash movement.
func IsCashReference(reference string) bool {
	return strings.HasPrefix(reference, CashReferencePrefix) && len(reference) > len(CashReferencePrefix)
}

func cashAccountReady(a Account, reference, date string) bool {
	return a.EffectivePaymentMode() == PaymentModeManual && a.Active && !a.Free && IsCashReference(reference) && validDate(date)
}

// RecordCashInstallment pays the next installment with outstanding balance in full.
// The amount is always defined by the system, never by the operator.
func RecordCashInstallment(a Account, audit Audit, reference, date string) (Change, error) {
	if a.EffectivePaymentMode() != PaymentModeManual {
		return Change{}, ErrConflict
	}
	if !cashAccountReady(a, reference, date) {
		return Change{}, ErrInvalid
	}
	c, err := begin(a, audit, "PAYMENT_RECEIVED")
	if err != nil {
		return Change{}, err
	}
	for index, i := range a.Installments {
		amount := i.Outstanding()
		if amount <= 0 {
			continue
		}
		c.Account.Installments[index].Paid += amount
		c.Event.Amount = amount
		c.Event.Reference = reference
		c.Event.EffectiveDate = date
		c.Event.InstallmentID = i.ID
		c.Event.InstallmentNumber = index + 1
		c.Event.Entries = []Entry{{CashAccount, amount}, {"CUSTOMER_FUNDS", -amount}}
		return finish(c)
	}
	return Change{}, ErrConflict
}

// RecordCashDeposit registers a cash deposit up to the pending agreed deposit.
func RecordCashDeposit(a Account, audit Audit, amount int64, reference, date string) (Change, error) {
	if a.EffectivePaymentMode() != PaymentModeManual {
		return Change{}, ErrConflict
	}
	if !cashAccountReady(a, reference, date) || amount <= 0 || amount > a.DepositAgreed-a.DepositReceived {
		return Change{}, ErrInvalid
	}
	c, err := begin(a, audit, "DEPOSIT_RECEIVED")
	if err != nil {
		return Change{}, err
	}
	c.Account.DepositReceived += amount
	c.Event.Amount = amount
	c.Event.Reference = reference
	c.Event.EffectiveDate = date
	c.Event.Entries = []Entry{{CashAccount, amount}, {"CUSTOMER_FUNDS", -amount}}
	return finish(c)
}

// VoidCashPayment reverses exactly the effect of a previously recorded cash payment or deposit.
// original is the event persisted with the receipt; reference identifies the void itself.
func VoidCashPayment(a Account, audit Audit, original Event, reference, date string) (Change, error) {
	if a.EffectivePaymentMode() != PaymentModeManual {
		return Change{}, ErrConflict
	}
	if !a.Active || !IsCashReference(original.Reference) || original.AccountID != a.ID || original.Amount <= 0 || reference == "" || !validDate(date) {
		return Change{}, ErrInvalid
	}
	c, err := begin(a, audit, EventCashPaymentVoided)
	if err != nil {
		return Change{}, err
	}
	switch original.Type {
	case "PAYMENT_RECEIVED":
		found := false
		for index, i := range a.Installments {
			if i.ID == original.InstallmentID {
				if i.Paid < original.Amount {
					return Change{}, ErrConflict
				}
				c.Account.Installments[index].Paid -= original.Amount
				found = true
				break
			}
		}
		if !found {
			return Change{}, ErrConflict
		}
		c.Event.InstallmentID = original.InstallmentID
		c.Event.InstallmentNumber = original.InstallmentNumber
	case "DEPOSIT_RECEIVED":
		if a.DepositReceived < original.Amount {
			return Change{}, ErrConflict
		}
		c.Account.DepositReceived -= original.Amount
	default:
		return Change{}, ErrInvalid
	}
	c.Event.Amount = original.Amount
	c.Event.Reference = reference
	c.Event.EffectiveDate = date
	c.Event.Entries = []Entry{{CashAccount, -original.Amount}, {"CUSTOMER_FUNDS", original.Amount}}
	if c.Account.Validate() != nil {
		return Change{}, ErrConflict
	}
	return finish(c)
}
