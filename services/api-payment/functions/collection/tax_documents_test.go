package collection

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	domain "ind-hub-api-gox-sls-pri-gh/services/api-payment/domain/collection"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type taxStorageFake struct {
	objects map[string][]byte
}

func TestTaxRequestUsesPaidInstallmentAndContractSuffix(t *testing.T) {
	for _, number := range []int{3, 7} {
		event := domain.Event{TripID: "01M4HF0P3YMX9JA9QMDK34MRN7", InstallmentNumber: number, Amount: 34748}
		request := newManualSalesReceiptRequest("receipt", event)
		want := "Cuota N.º " + strconv.Itoa(number) + " Contrato terminado en DK34MRN7"
		if len(request.Items) != 1 || request.Items[0].Description != want || request.Items[0].UnitPrice != event.Amount || request.Items[0].Quantity != 1 {
			t.Fatalf("unexpected tax detail: %+v", request.Items)
		}
	}
}

type taxDocumentSignerFake struct {
	key      string
	fileName string
}

func (f *taxDocumentSignerFake) Download(_ context.Context, key, fileName string) (string, error) {
	f.key = key
	f.fileName = fileName
	return "https://example.test/boleta.pdf", nil
}

func (f *taxStorageFake) PutObject(_ context.Context, input *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	content, err := io.ReadAll(input.Body)
	if err != nil {
		return nil, err
	}
	f.objects[*input.Key] = content
	return &s3.PutObjectOutput{}, nil
}

func (f *taxStorageFake) HeadObject(_ context.Context, _ *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return &s3.HeadObjectOutput{}, nil
}

func TestManualTaxIssuancePreservesSourceAmountAndMovesQueueAtomically(t *testing.T) {
	service, db := serviceFixture(t)
	now := time.Date(2026, 10, 7, 15, 0, 0, 0, time.UTC)
	requestID := approvedID
	tax := newManualSalesReceiptRequest(requestID, domain.Event{Audit: domain.Audit{CommandID: paymentOperationID("provider-confirmation"), RecordedAt: now}, AccountID: "account", TripID: "trip", Amount: 600000, EffectiveDate: "2026-10-07"})
	saveLookupRow(t, db, record{PK: "TAX_REQUEST#" + requestID, SK: "META", TaxRequest: &tax, Status: tax.Status, AccountID: tax.AccountID, TripID: tax.TripID})
	queueSK := tax.RequestedAt.Format(time.RFC3339Nano) + "#" + requestID
	saveLookupRow(t, db, record{PK: "TAX_QUEUE#PENDING", SK: queueSK, TaxRequest: &tax, Status: tax.Status})
	storage := &taxStorageFake{objects: map[string][]byte{}}
	app := TaxDocumentsApp{Accounts: service, Storage: storage, Bucket: "private-test", Now: func() time.Time { return now }}
	pdf := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n%%EOF"))
	body := ManualTaxIssuanceRequest{CommandID: paymentOperationID("manual-tax-test"), Folio: "12345", IssueDate: "2026-10-07", Reason: "Boleta emitida manualmente en SII", PDFBase64: pdf}
	raw, _ := json.Marshal(body)
	req := events.APIGatewayV2HTTPRequest{Body: string(raw), PathParameters: map[string]string{"requestId": requestID}, RequestContext: events.APIGatewayV2HTTPRequestContext{HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: "POST"}, Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{"userId": "operator", "paymentAccess": "admin"}}}}
	response, err := app.Handle(context.Background(), req)
	if err != nil || response.StatusCode != 200 {
		t.Fatalf("manual issuance failed: %+v %v", response, err)
	}
	stored, err := service.read(context.Background(), "TAX_REQUEST#"+requestID, "META")
	if err != nil || stored.TaxRequest == nil || stored.TaxRequest.Status != taxStatusManualRecorded || stored.TaxRequest.GrossAmount != tax.GrossAmount || stored.TaxRequest.ManualIssuance == nil || stored.TaxRequest.ManualIssuance.Folio != "12345" {
		t.Fatalf("unexpected canonical tax request: %+v %v", stored.TaxRequest, err)
	}
	if _, exists := db.items["TAX_QUEUE#PENDING/"+queueSK]; exists {
		t.Fatal("pending projection remained after the atomic transition")
	}
	if len(storage.objects) != 1 || db.items["TAX_FOLIO#BOLETA_VENTA_ELECTRONICA#12345/META"] == nil {
		t.Fatal("private document or unique folio reservation missing")
	}
	commits := db.commits
	response, err = app.Handle(context.Background(), req)
	if err != nil || response.StatusCode != 200 || db.commits != commits {
		t.Fatalf("idempotent replay changed state: %+v %v commits=%d", response, err, db.commits)
	}
}

func TestManualTaxIssuanceUsesDedicatedBoundedDecoder(t *testing.T) {
	body := `{"commandId":"` + approvedID + `","folio":"1","issueDate":"2026-10-07","reason":"Motivo valido","pdfBase64":"` + strings.Repeat("A", 70*1024) + `"}`
	var request ManualTaxIssuanceRequest
	if err := decodeManualTaxIssuance(events.APIGatewayV2HTTPRequest{Body: body}, &request); err != nil {
		t.Fatalf("body valid above the generic 64 KiB limit was rejected: %v", err)
	}
	tooLarge := strings.Repeat("A", maxManualTaxBodyBytes+1)
	if err := decodeManualTaxIssuance(events.APIGatewayV2HTTPRequest{Body: tooLarge}, &request); err == nil {
		t.Fatal("oversized tax body was accepted")
	}
}

func TestTaxDocumentDownloadRecognizesLiteralAPIGatewayRoute(t *testing.T) {
	service, db := serviceFixture(t)
	requestID := approvedID
	tax := TaxDocumentRequest{
		RequestID: requestID,
		Status:    taxStatusSubmitted,
		SIIIssuance: &SIIIssuance{
			Folio:       386,
			DocumentKey: "tax-documents/39/386.pdf",
		},
	}
	saveLookupRow(t, db, record{PK: "TAX_REQUEST#" + requestID, SK: "META", TaxRequest: &tax, Status: tax.Status})
	signer := &taxDocumentSignerFake{}
	req := events.APIGatewayV2HTTPRequest{
		RawPath:        "/pagos/documentos-tributarios/" + requestID + "/descarga",
		PathParameters: map[string]string{"requestId": requestID},
		RequestContext: events.APIGatewayV2HTTPRequestContext{
			HTTP:       events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: "GET"},
			Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{"userId": "operator", "paymentAccess": "admin"}},
		},
	}

	response, err := (TaxDocumentsApp{Accounts: service, Signer: signer}).Handle(context.Background(), req)
	if err != nil || response.StatusCode != 200 || signer.key != "tax-documents/39/386.pdf" || signer.fileName != "boleta-386-sii.pdf" {
		t.Fatalf("literal download route failed: response=%+v err=%v key=%q filename=%q", response, err, signer.key, signer.fileName)
	}
}

func TestCreateCertificationTaxDocumentQueuesExactItems(t *testing.T) {
	service, db := serviceFixture(t)
	now := time.Date(2026, 10, 30, 15, 0, 0, 0, time.UTC)
	body := CreateTaxDocumentRequest{CommandID: approvedID, IssueDate: "2026-10-30", Reference: "CASO-4", DeliveryEmail: "receptor@example.test", Items: []TaxDocumentItem{{Description: "item afecto 1", Quantity: 8, UnitPrice: 1590}, {Description: "item exento 2", Quantity: 2, UnitPrice: 1000, Exempt: true}}}
	raw, _ := json.Marshal(body)
	req := events.APIGatewayV2HTTPRequest{Body: string(raw), RequestContext: events.APIGatewayV2HTTPRequestContext{HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: "POST"}, Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{"userId": "operator", "paymentAccess": "admin"}}}}
	response, err := (TaxDocumentsApp{Accounts: service, Now: func() time.Time { return now }}).Handle(context.Background(), req)
	if err != nil || response.StatusCode != 202 {
		t.Fatalf("create certification request: %+v %v", response, err)
	}
	stored, err := service.read(context.Background(), "TAX_REQUEST#"+approvedID, "META")
	if err != nil || stored.TaxRequest == nil || stored.TaxRequest.GrossAmount != 14720 || stored.TaxRequest.Reference != "CASO-4" || stored.TaxRequest.DeliveryEmail != "receptor@example.test" || len(stored.TaxRequest.Items) != 2 {
		t.Fatalf("unexpected request: %+v %v", stored.TaxRequest, err)
	}
	queueSK := now.Format(time.RFC3339Nano) + "#" + approvedID
	if db.items["TAX_QUEUE#PENDING/"+queueSK] == nil {
		t.Fatal("pending emission projection missing")
	}
}

func TestCreateTaxDocumentRejectsInvalidOptionalDeliveryEmail(t *testing.T) {
	service, _ := serviceFixture(t)
	body := CreateTaxDocumentRequest{CommandID: approvedID, IssueDate: "2026-10-30", DeliveryEmail: "correo-invalido", Items: []TaxDocumentItem{{Description: "item", Quantity: 1, UnitPrice: 1000}}}
	raw, _ := json.Marshal(body)
	req := events.APIGatewayV2HTTPRequest{Body: string(raw), RequestContext: events.APIGatewayV2HTTPRequestContext{HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: "POST"}, Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{"userId": "operator", "paymentAccess": "admin"}}}}
	response, err := (TaxDocumentsApp{Accounts: service, Now: func() time.Time { return time.Date(2026, 10, 30, 15, 0, 0, 0, time.UTC) }}).Handle(context.Background(), req)
	if err != nil || response.StatusCode != 400 {
		t.Fatalf("expected invalid email response, got %+v %v", response, err)
	}
}

func TestReissueMarksOriginalPublicDocumentPending(t *testing.T) {
	service, db := serviceFixture(t)
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	originalID := approvedID
	replacementID := paymentOperationID("tax-replacement")
	original := TaxDocumentRequest{RequestID: originalID, Status: taxStatusRejected, Items: []TaxDocumentItem{{Description: "Cuota", Quantity: 1, UnitPrice: 20000}}, SIIIssuance: &SIIIssuance{Folio: 12}}
	public := PublicTaxDocument{Folio: 12, IssueDate: "2026-11-10", TotalAmount: 20000, IssuedByIndomito: true, SIIStatus: "REJECTED"}
	saveLookupRow(t, db, record{PK: "TAX_REQUEST#" + originalID, SK: "META", TaxRequest: &original, Status: taxStatusRejected})
	saveLookupRow(t, db, record{PK: "TAX_PUBLIC#39#12", SK: "META", PublicTaxDocument: &public, Status: taxStatusRejected})
	raw, _ := json.Marshal(ReissueTaxDocumentRequest{CommandID: replacementID})
	req := events.APIGatewayV2HTTPRequest{Body: string(raw), PathParameters: map[string]string{"requestId": originalID, "action": "reemision"}, RequestContext: events.APIGatewayV2HTTPRequestContext{HTTP: events.APIGatewayV2HTTPRequestContextHTTPDescription{Method: "POST"}, Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{"userId": "operator", "paymentAccess": "admin"}}}}
	response, err := (TaxDocumentsApp{Accounts: service, Now: func() time.Time { return now }}).Handle(context.Background(), req)
	if err != nil || response.StatusCode != 202 {
		t.Fatalf("reissue failed: %+v err=%v", response, err)
	}
	originalRow, _ := service.read(context.Background(), "TAX_REQUEST#"+originalID, "META")
	replacementRow, _ := service.read(context.Background(), "TAX_REQUEST#"+replacementID, "META")
	projection, _ := service.read(context.Background(), "TAX_PUBLIC#39#12", "META")
	if originalRow.TaxRequest.ReissuedBy != replacementID || replacementRow.TaxRequest.ReissuesRequest != originalID || replacementRow.TaxRequest.Status != taxStatusReady || projection.PublicTaxDocument == nil || !projection.PublicTaxDocument.ReplacementPending || projection.PublicTaxDocument.SIIStatus != "REJECTED" {
		t.Fatalf("traceability missing: original=%+v replacement=%+v public=%+v", originalRow.TaxRequest, replacementRow.TaxRequest, projection.PublicTaxDocument)
	}
}

func TestGroupTaxDocumentDescribesCollectiveIdentity(t *testing.T) {
	event := domain.Event{Audit: domain.Audit{CommandID: "command", RecordedAt: time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)}, AccountID: "account", TripID: "trip", PaymentMode: domain.PaymentModeGroup, InstitutionName: "Colegio Indómito", Course: "4 medio A", Season: "Temporada 2027", Amount: 100000, InstallmentNumber: 1, EffectiveDate: "2027-01-05"}
	request := newManualSalesReceiptRequest("receipt", event)
	if len(request.Items) != 1 || request.Items[0].Description != "Cuota N.º 1 · Colegio Indómito · 4 medio A · Temporada 2027" {
		t.Fatalf("unexpected tax description: %#v", request.Items)
	}
}
