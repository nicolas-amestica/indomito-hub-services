package collection

import (
	"ind-hub-api-gox-sls-pri-gh/libs/calendar"
	"testing"
)

func TestManualFinalInstallment(t *testing.T) {
	f := &calendar.FinalInstallment{Amount: 4000000, DueDate: "2026-12-29"}
	dates, err := calendar.InstallmentDates(2025, 12, 10, 14, f)
	if err != nil || dates[12] != "2026-12-10" || dates[13] != f.DueDate {
		t.Fatal(dates, err)
	}
	s := Startup{PaymentMode: PaymentModeManual, ContractID: "c", TripID: "c", ContractVersion: 1, Approved: true, TotalAmount: 13580000, DepositAgreed: 1000000, DueDates: dates, DepartureDate: "2027-01-08", DaysBeforeDeparture: 10, FinalInstallment: f}
	a, err := Start(s)
	if err != nil {
		t.Fatal(err)
	}
	for i, x := range a[0].Installments {
		want := int64(660000)
		if i == 13 {
			want = f.Amount
		}
		if x.Original != want || x.Paid != 0 {
			t.Fatal(i, x)
		}
	}
	for _, mode := range []string{PaymentModeGroup, PaymentModeIndividual} {
		s.PaymentMode = mode
		s.PricePerPayer = s.TotalAmount
		s.Participants = []Participant{{ID: "p"}}
		if _, err = Start(s); err == nil {
			t.Fatal(mode)
		}
		s.FinalInstallment = nil
		b, err := Start(s)
		if err != nil || b[0].Installments[13].Original != 898571 {
			t.Fatal(mode, err)
		}
		s.FinalInstallment = f
	}
	s.PaymentMode = PaymentModeManual
	s.DaysBeforeDeparture = 11
	if _, err = Start(s); err == nil {
		t.Fatal("late final")
	}
	s.DaysBeforeDeparture = 10
	for _, bad := range []int64{-1, 0, 4000001, 12580000} {
		f.Amount = bad
		if _, err = Start(s); err == nil {
			t.Fatal(bad)
		}
	}
	f.DueDate = dates[12]
	if _, err = calendar.InstallmentDates(2025, 12, 10, 14, f); err == nil {
		t.Fatal("duplicate date")
	}
}
