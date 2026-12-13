package domain

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
)

func TestTemplateRevisionPersistsAndReopensCompleteReview(t *testing.T) {
	clauses := []TemplateClause{{ID: "clause-17", Order: 17, Title: "DÉCIMO SÉPTIMO:", Content: "Saldo {{payments.groupBalance}} en {{payments.installments.quantity}} cuotas."}}
	revision, err := NewTemplateRevision("service-contract", PaymentModeIndividual, clauses, "operator", time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	item := TemplateRevisionItem{PK: TemplatePK(revision.TemplateID), SK: TemplateRevisionSK(revision.ID), Entity: "SERVICE_CONTRACT_TEMPLATE_REVISION", TemplateRevision: revision}
	raw, err := attributevalue.MarshalMap(item)
	if err != nil {
		t.Fatal(err)
	}
	var reopened TemplateRevisionItem
	if err := attributevalue.UnmarshalMap(raw, &reopened); err != nil {
		t.Fatal(err)
	}
	if reopened.ID != revision.ID || reopened.CreatedBy != "operator" || reopened.CreatedAt != "2027-01-02T03:04:05Z" || len(reopened.Clauses) != 1 || reopened.Clauses[0].ID != "clause-17" {
		t.Fatalf("reopened revision differs: %#v", reopened)
	}
}

func TestValidateTemplateRevisionRejectsUnknownAndDuplicateData(t *testing.T) {
	cases := []struct {
		name    string
		clauses []TemplateClause
	}{
		{name: "unknown variable", clauses: []TemplateClause{{ID: "clause-17", Order: 17, Content: "{{payments.secret}}"}}},
		{name: "duplicate id", clauses: []TemplateClause{{ID: "same", Order: 1, Content: "A"}, {ID: "same", Order: 2, Content: "B"}}},
		{name: "duplicate order", clauses: []TemplateClause{{ID: "a", Order: 1, Content: "A"}, {ID: "b", Order: 1, Content: "B"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewTemplateRevision("service-contract", PaymentModeIndividual, tc.clauses, "operator", time.Now())
			if err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestValidateTemplateRevisionRejectsMalformedVariable(t *testing.T) {
	revision := TemplateRevision{Type: TemplateTypeServiceContract, PaymentMode: PaymentModeIndividual, Clauses: []TemplateClause{{ID: "clause-17", Order: 17, Content: "Total {{Payments.totalGroup}}"}}}
	if err := ValidateTemplateRevision(revision); err == nil {
		t.Fatal("se esperaba rechazo de variable malformada")
	}
}
