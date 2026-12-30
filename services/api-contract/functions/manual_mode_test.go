package functions

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"
)

func manualContent() domain.Content {
	c := realisticContent(domain.PaymentModeManual)
	c.Payments.BankAccount.Email = "pagos@example.test"
	return c
}

func TestManualPaymentClauseExactText(t *testing.T) {
	c := manualContent()
	c.Payments.DiscountPercentage = 5
	text := buildClauses(c)[16].text
	want := "La cantidad inicial es de 42 pasajeros pagantes, más 3 pasajeros liberados de pago. El valor total por cada pasajero pagante asciende a $1.250.000, totalizando $52.500.000 para el grupo. Al momento de la firma se efectuará un abono inicial de $4.200.000, quedando un saldo grupal de $48.300.000. Dicho saldo será pagado en 11 cuotas mensuales, cada una por un valor grupal de $4.390.909, equivalentes a una cuota mensual individual de $104.546 por cada pasajero pagante, a contar de " + start(c) + ". " + dueDayNotice(c) + " " + discountNotice(c) + " El viaje debe estar pagado como máximo 45 días antes de la salida. Si el dólar supera $980, el viaje deberá reprogramarse o pagarse la diferencia. El pago se efectuará exclusivamente en efectivo; en caso de pagar con otro medio de pago, la cuota quedará sin efecto del descuento. Enviar comprobante a pagos@example.test."
	if text != want {
		t.Fatalf("got:  %s\nwant: %s", text, want)
	}
	c.Payments.DiscountPercentage = 0
	if strings.Contains(buildClauses(c)[16].text, "descuento de") {
		t.Fatal("discount notice without discount")
	}
}

func start(c domain.Content) string {
	dates, _ := c.Payments.Installments.DueDates()
	return displayDate(dates[0] + "T00:00:00Z")
}

func TestManualContractOmitsPortalAndBankData(t *testing.T) {
	c := manualContent()
	c.Payments.BankAccount.AccountNumber, c.Payments.BankAccount.Bank = "99887766", "Banco Prueba"
	c.PaymentPortal = &domain.PaymentPortal{URL: "https://pagos.example.cl", ContractID: "01CONTRATO", TripCode: "ABC234"}
	if portalNotice(c) != "" {
		t.Fatal("MANUAL must not mention the portal")
	}
	var all strings.Builder
	for _, clause := range buildClauses(c) {
		all.WriteString(clause.text + "\n")
	}
	text := all.String()
	for _, forbidden := range []string{"99887766", "Banco Prueba", "01CONTRATO", "ABC234", "código maestro", "portal", "no constituye una boleta", "personal"} {
		if strings.Contains(strings.ToLower(text), strings.ToLower(forbidden)) {
			t.Fatalf("MANUAL text contains %q", forbidden)
		}
	}
	text = buildClauses(c)[16].text
	for _, forbidden := range []string{"transferencia", "depósito", "deposito", "cuenta", "banco"} {
		if strings.Contains(strings.ToLower(text), strings.ToLower(forbidden)) {
			t.Fatalf("MANUAL text contains %q", forbidden)
		}
	}
	roster := buildClauses(c)[21].text
	if !strings.Contains(roster, "Los Representantes deberán") || !strings.Contains(roster, "Antes de la salida") {
		t.Fatalf("roster clause lost content: %s", roster)
	}
	group := realisticContent(domain.PaymentModeGroup)
	if !strings.Contains(buildClauses(group)[21].text, "El portal de pagos permite consultar") {
		t.Fatal("GROUP roster clause changed")
	}
}

func TestManualSeedReproducesClausesAndHasNoFrozenData(t *testing.T) {
	clauses, preamble := seedTemplate(domain.PaymentModeManual)
	for _, variant := range []func(*domain.Content){func(*domain.Content) {}, func(c *domain.Content) { c.Payments.DiscountPercentage = 7.5 }, func(c *domain.Content) { c.Payments.Installments.StartDay, c.Payments.Installments.StartYear = 0, 0 }} {
		content := manualContent()
		variant(&content)
		if got, err := renderTemplateClause(preamble, content); err != nil || got != buildGeneral(content) {
			t.Fatalf("preamble: %v", err)
		}
		legacy := buildClauses(content)
		for index, stored := range clauses {
			got, err := renderTemplateClause(stored.Content, content)
			if err != nil || got != legacy[index].text {
				t.Fatalf("clause %d differs: %v\n got: %s\nwant: %s", stored.Order, err, got, legacy[index].text)
			}
		}
	}
	for _, clause := range clauses {
		for _, marker := range []string{"ZZ", "zz", "{{payments.portalNotice}}"} {
			if strings.Contains(clause.Content, marker) {
				t.Fatalf("clause %d keeps %q", clause.Order, marker)
			}
		}
	}
	revision, err := domain.NewTemplateRevisionWithPreamble(defaultServiceContractTemplateID, domain.PaymentModeManual, preamble, clauses, "operator", timeNowForTest())
	if err != nil {
		t.Fatal(err)
	}
	if err := domain.ValidateTemplateRevision(revision); err != nil {
		t.Fatal(err)
	}
}

func TestManualHeadSelectionAndModeMismatch(t *testing.T) {
	content := manualContent()
	revision, items := approvedTemplateFixture(t, content)
	db := &templateFlowDB{items: items}
	app := &App{Config: Config{ProgramsTableName: "programs"}, DDB: db, DDBTransactions: db}
	head, _, err := getTemplateHead(context.Background(), app, defaultServiceContractTemplateID, domain.PaymentModeManual)
	if err != nil || head.RevisionID != revision.ID {
		t.Fatalf("HEAD#MANUAL not selected: %v", err)
	}
	if _, _, err := getTemplateHead(context.Background(), app, defaultServiceContractTemplateID, domain.PaymentModeGroup); err == nil {
		t.Fatal("GROUP must not resolve HEAD#MANUAL")
	}
	individual := manualContent()
	individual.PaymentMode = domain.PaymentModeIndividual
	if _, err := ComposePDFRevision(individual, revision, false); err == nil {
		t.Fatal("revision/content mode mismatch accepted")
	}
	if pdf, err := ComposePDFRevision(content, revision, false); err != nil || len(pdf) < 1000 {
		t.Fatalf("MANUAL PDF: %v", err)
	}
}

func TestManualApprovalWritesOnlyTripApprovalRow(t *testing.T) {
	content := manualContent()
	_, items := approvedTemplateFixture(t, content)
	var revisionID string
	for _, raw := range items {
		if sk := raw["sk"].(*ddbtypes.AttributeValueMemberS).Value; strings.HasPrefix(sk, "REVISION#") {
			var r struct {
				ID string `dynamodbav:"id"`
			}
			_ = attributevalue.UnmarshalMap(raw, &r)
			revisionID = r.ID
		}
	}
	app, req, approval, _ := approvalFixture(t)
	var current domain.Item
	if err := attributevalue.UnmarshalMap(approval.item, &current); err != nil {
		t.Fatal(err)
	}
	current.TemplateID, current.TemplateRevisionID = defaultServiceContractTemplateID, revisionID
	currentRaw, _ := attributevalue.MarshalMap(current)
	items[templateFlowKey(currentRaw)] = currentRaw
	db := &templateFlowDB{items: items}
	app.DDB, app.DDBTransactions = db, db
	app.PaymentAccess = func(context.Context) (PaymentAccessConfig, error) { return PaymentAccessConfig{}, context.Canceled }
	var body UpdateRequest
	if err := json.Unmarshal([]byte(req.Body), &body); err != nil {
		t.Fatal(err)
	}
	body.Content.PaymentMode = domain.PaymentModeManual
	body.Content.PaymentPortal = nil
	raw, _ := json.Marshal(body)
	req.Body = string(raw)
	// The pinned revision above is built from realistic content; reuse its mode only.
	response, err := updateContract(context.Background(), req, app)
	if err != nil || response.StatusCode != 200 {
		t.Fatalf("approval: %d %s %v", response.StatusCode, response.Body, err)
	}
	if len(db.transactions) != 1 || len(db.transactions[0]) != 3 {
		t.Fatalf("want contract+audit+TRIP approval, got %d writes", len(db.transactions[0]))
	}
	row := db.transactions[0][2].Put.Item
	if row["pk"].(*ddbtypes.AttributeValueMemberS).Value != "TRIP#"+current.ID || row["sk"].(*ddbtypes.AttributeValueMemberS).Value != "APPROVAL" || row["paymentMode"].(*ddbtypes.AttributeValueMemberS).Value != "MANUAL" {
		t.Fatalf("unexpected approval row: %#v", row)
	}
	for _, key := range []string{"tripCode", "codeKey"} {
		if _, exists := row[key]; exists {
			t.Fatalf("MANUAL approval must not carry %s", key)
		}
	}
	var saved domain.Item
	if err := attributevalue.UnmarshalMap(db.items["CONTRACT#"+current.ID+"/METADATA"], &saved); err != nil || saved.Content.PaymentPortal != nil {
		t.Fatalf("MANUAL contract must not store a payment portal: %v", err)
	}
}

func TestManualRequiresPinnedRevisionOnUpdate(t *testing.T) {
	app, req, _, _ := approvalFixture(t)
	var body UpdateRequest
	_ = json.Unmarshal([]byte(req.Body), &body)
	body.Content.PaymentMode = domain.PaymentModeManual
	raw, _ := json.Marshal(body)
	req.Body = string(raw)
	response, _ := updateContract(context.Background(), req, app)
	if response.StatusCode != 409 {
		t.Fatalf("status = %d: %s", response.StatusCode, response.Body)
	}
}

func timeNowForTest() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }

func TestDraftPinsManual(t *testing.T) {
	for _, target := range []domain.Status{domain.StatusDraft, domain.StatusPendingApproval} {
		t.Run(string(target), func(t *testing.T) {
			app, req, fixture, _ := approvalFixture(t)
			fixture.item["status"] = &ddbtypes.AttributeValueMemberS{Value: "DRAFT"}
			revision, items := approvedTemplateFixture(t, manualContent())
			key := templateFlowKey(fixture.item)
			items[key] = fixture.item
			db := &templateFlowDB{items: items}
			app.DDB, app.DDBTransactions = db, db
			var body UpdateRequest
			if err := json.Unmarshal([]byte(req.Body), &body); err != nil {
				t.Fatal(err)
			}
			body.Content.PaymentMode = domain.PaymentModeManual
			body.Status = target
			raw, _ := json.Marshal(body)
			req.Body = string(raw)
			response, err := updateContract(context.Background(), req, app)
			if err != nil || response.StatusCode != 200 {
				t.Fatalf("status %d %v", response.StatusCode, err)
			}
			var saved domain.Item
			if err := attributevalue.UnmarshalMap(items[key], &saved); err != nil {
				t.Fatal(err)
			}
			if saved.TemplateRevisionID != revision.ID || saved.TemplateID != revision.TemplateID || saved.Status != target || saved.Version != body.Version+1 || saved.Content.PaymentMode != domain.PaymentModeManual {
				t.Fatal("incorrect contract")
			}
			ref := domain.TemplatePK(revision.TemplateID) + "/REFERENCE#" + revision.ID + "#" + saved.ID
			want := 2
			if target == domain.StatusPendingApproval {
				want++
			}
			if items[ref] == nil || len(db.transactions) != 1 || len(db.transactions[0]) != want {
				t.Fatal("missing atomic reference or audit")
			}
		})
	}
}
