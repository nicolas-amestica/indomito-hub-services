package functions

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"ind-hub-api-gox-sls-pri-gh/libs/pdfbrand"
	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"
)

func TestSeventeenthClauseRendersAmountsDatesAndInstallmentsByMode(t *testing.T) {
	base := domain.Content{Payments: domain.Payments{TotalPassengers: 30, FreePassengers: 2, PricePerPerson: 100000, TotalGroup: 3000000, DownPayment: 500000, GroupBalance: 2500000, Installments: domain.Installments{Quantity: 5, GroupInstallmentValue: 500000, IndividualInstallmentValue: 16667, StartMonth: "01", StartYear: 2027, StartDay: 31}}}
	template := "Pagantes {{payments.totalPassengers}}, liberados {{payments.freePassengers}}, precio {{payments.pricePerPerson}}, total {{payments.totalGroup}}, abono {{payments.downPayment}}, saldo {{payments.groupBalance}}, {{payments.installments.quantity}} cuotas, grupal {{payments.installments.groupValue}}, individual {{payments.installments.individualValue}}, desde {{payments.installments.startDate}}."
	for _, mode := range []domain.PaymentMode{domain.PaymentModeIndividual, domain.PaymentModeGroup} {
		t.Run(string(mode), func(t *testing.T) {
			content := base
			content.PaymentMode = mode
			got, err := renderTemplateClause(template, content)
			if err != nil {
				t.Fatal(err)
			}
			for _, expected := range []string{"30", "2", "$100.000", "$3.000.000", "$500.000", "$2.500.000", "5 cuotas", "$16.667", "31 de enero de 2027"} {
				if !strings.Contains(got, expected) {
					t.Fatalf("%s missing %q: %s", mode, expected, got)
				}
			}
		})
	}
}

func TestComposePDFPathsUseSameHeaderAndFooterRoutineAndCoordinates(t *testing.T) {
	content := domain.Content{PaymentMode: domain.PaymentModeIndividual, Institution: domain.Institution{Name: "Colegio"}, Plan: domain.Plan{Name: "Plan", ServicesIncluded: []domain.Service{{Description: "Transporte"}}}, Passengers: []domain.Passenger{{Names: "Ana", LastNames: "Perez"}}}
	legacyClauses := buildClauses(content)
	storedClauses := make([]domain.TemplateClause, 0, len(legacyClauses))
	for _, item := range legacyClauses {
		storedClauses = append(storedClauses, domain.TemplateClause{ID: domain.NewID(), Order: item.number, Title: item.title, Content: item.text})
	}
	revision := domain.TemplateRevision{ID: domain.NewID(), TemplateID: "service-contract", Type: domain.TemplateTypeServiceContract, PaymentMode: domain.PaymentModeIndividual, Status: domain.TemplateStatusApproved, Version: 1, CreatedBy: "operator", CreatedAt: "2027-01-01T00:00:00Z", Clauses: storedClauses}

	legacyPDF, legacyEvents, err := composePDFWithLayout(content, false, legacyClauses, "")
	if err != nil {
		t.Fatal(err)
	}
	revisionPDF, revisionEvents, err := composePDFRevisionWithLayout(content, revision, false)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(legacyPDF, []byte("%PDF")) || !bytes.HasPrefix(revisionPDF, []byte("%PDF")) {
		t.Fatal("both composition paths must return a PDF")
	}
	legacyStructure := structuralLayoutEvents(legacyEvents)
	revisionStructure := structuralLayoutEvents(revisionEvents)
	if !reflect.DeepEqual(legacyStructure, revisionStructure) {
		t.Fatalf("header/footer layout differs: legacy=%#v revision=%#v", legacyStructure, revisionStructure)
	}
	for _, event := range legacyStructure {
		switch event.Kind {
		case "header":
			if event.Text != "pdfbrand.DrawHeader" || event.X != -8 || event.Y != 0 {
				t.Fatalf("unexpected header routine or coordinates: %#v", event)
			}
		case "footer":
			if event.Text != "pdfbrand.DrawFooter" || event.X != -15 || event.Y != pdfbrand.FooterTop {
				t.Fatalf("unexpected footer routine or coordinates: %#v", event)
			}
		default:
			t.Fatalf("unexpected structural drawing event: %#v", event)
		}
	}
}

func TestComposePDFRevisionPreservesClauseOrderAndPageBreaks(t *testing.T) {
	content := domain.Content{PaymentMode: domain.PaymentModeIndividual, Institution: domain.Institution{Name: "Colegio"}, Plan: domain.Plan{Name: "Plan", ServicesIncluded: []domain.Service{{Description: "Transporte"}}}, Passengers: []domain.Passenger{{Names: "Ana", LastNames: "Perez"}}}
	long := strings.Repeat("Texto contractual extenso para comprobar el salto de página. ", 180)
	revision := domain.TemplateRevision{ID: domain.NewID(), TemplateID: "service-contract", Type: domain.TemplateTypeServiceContract, PaymentMode: domain.PaymentModeIndividual, Status: domain.TemplateStatusApproved, Version: 1, CreatedBy: "operator", CreatedAt: "2027-01-01T00:00:00Z", Clauses: []domain.TemplateClause{{ID: "clause-16", Order: 16, Title: "DÉCIMO SEXTO:", Content: "Servicios incluidos"}, {ID: "clause-17", Order: 17, Title: "DÉCIMO SÉPTIMO:", Content: long}, {ID: "clause-22", Order: 22, Title: "VIGÉSIMO SEGUNDO:", Content: "Nómina"}}}
	pdf, events, err := composePDFRevisionWithLayout(content, revision, true)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF")) || bytes.Count(pdf, []byte("/Type /Page")) < 3 {
		t.Fatalf("expected a valid multipage PDF, got %d bytes and %d page markers", len(pdf), bytes.Count(pdf, []byte("/Type /Page")))
	}
	clausePages := map[string]int{}
	for _, event := range events {
		if event.Kind == "clause" {
			clausePages[event.Text] = event.Page
		}
	}
	if clausePages["DÉCIMO SÉPTIMO:"] == 0 || clausePages["DÉCIMO SEXTO:"] > clausePages["DÉCIMO SÉPTIMO:"] || clausePages["DÉCIMO SÉPTIMO:"] > clausePages["VIGÉSIMO SEGUNDO:"] {
		t.Fatalf("clause ordering/layout events invalid: %#v", clausePages)
	}
}

func structuralLayoutEvents(events []layoutEvent) []layoutEvent {
	result := make([]layoutEvent, 0, len(events))
	for _, event := range events {
		if event.Kind == "header" || event.Kind == "footer" {
			result = append(result, event)
		}
	}
	return result
}
