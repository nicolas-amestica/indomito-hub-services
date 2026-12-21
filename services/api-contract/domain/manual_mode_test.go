package domain

import (
	"strings"
	"testing"
)

func TestManualPaymentModeCalculatesLikeGroup(t *testing.T) {
	manual, group := validContent(), validContent()
	manual.PaymentMode, group.PaymentMode = PaymentModeManual, PaymentModeGroup
	manual.Payments.Installments.Quantity, group.Payments.Installments.Quantity = 3, 3
	NormalizePayments(&manual)
	NormalizePayments(&group)
	if manual.Payments != group.Payments {
		t.Fatalf("MANUAL must calculate like GROUP\nmanual: %#v\ngroup: %#v", manual.Payments, group.Payments)
	}
	if manual.PaymentMode != PaymentModeManual {
		t.Fatalf("mode rewritten: %q", manual.PaymentMode)
	}
	if manual.Payments.Installments.GroupInstallmentValue == 0 || manual.Payments.Installments.IndividualInstallmentValue == 0 {
		t.Fatal("MANUAL must keep informative installment values")
	}
	valid := validContent()
	valid.PaymentMode = PaymentModeManual
	if err := NormalizeDates(&valid, nil); err != nil {
		t.Fatal(err)
	}
	if err := ValidateContent(valid); err != nil {
		t.Fatal(err)
	}
}

func TestPaymentModeDefaultsAndRejections(t *testing.T) {
	legacy := validContent()
	if legacy.EffectivePaymentMode() != PaymentModeIndividual {
		t.Fatal("missing mode must remain INDIVIDUAL")
	}
	NormalizePayments(&legacy)
	if legacy.PaymentMode != PaymentModeIndividual {
		t.Fatalf("normalized mode = %q", legacy.PaymentMode)
	}
	unknown := validContent()
	unknown.PaymentMode = "CASH"
	if err := ValidateContent(unknown); err == nil || !strings.Contains(err.Error(), "MANUAL") {
		t.Fatalf("unknown mode must be rejected: %v", err)
	}
	for _, mode := range []PaymentMode{PaymentModeIndividual, PaymentModeGroup} {
		c := validContent()
		c.PaymentMode = mode
		if err := NormalizeDates(&c, nil); err != nil {
			t.Fatal(err)
		}
		if err := ValidateContent(c); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
}

func TestTemplateRevisionAcceptsManual(t *testing.T) {
	revision := TemplateRevision{Type: TemplateTypeServiceContract, PaymentMode: PaymentModeManual, Clauses: []TemplateClause{{ID: "c1", Order: 1, Title: "PRIMERO:", Content: "Texto {{payments.bankAccount.email}}"}}}
	if err := ValidateTemplateRevision(revision); err != nil {
		t.Fatal(err)
	}
	revision.PaymentMode = "OTHER"
	if err := ValidateTemplateRevision(revision); err == nil {
		t.Fatal("unknown template mode accepted")
	}
	if TemplateHeadSK(PaymentModeManual) != "HEAD#MANUAL" {
		t.Fatal("unexpected head key")
	}
}
