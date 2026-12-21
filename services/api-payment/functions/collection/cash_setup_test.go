package collection

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	domain "ind-hub-api-gox-sls-pri-gh/services/api-payment/domain/collection"
)

func TestManualSetupHasNoLookupKeysNorTripAccessAndKeepsFreeParticipants(t *testing.T) {
	app, db := adminFixture(t)
	content := db.items["CONTRACT#"+approvedID+"/METADATA"]["content"].(*types.AttributeValueMemberM).Value
	content["paymentMode"] = &types.AttributeValueMemberS{Value: "MANUAL"}
	ctx := context.Background()
	view, err := app.Contracts.LoadApproved(ctx, approvedID)
	if err != nil || view.PaymentMode != domain.PaymentModeManual || view.TotalAmount != 110000 {
		t.Fatalf("manual contract rejected: %+v %v", view, err)
	}
	body, _ := json.Marshal(SetupRequest{ContractVersion: view.ContractVersion, FreeParticipantIDs: []string{view.Members[1].ID}})
	response, err := app.HandleSetup(ctx, adminRequest("POST", string(body)))
	if err != nil || response.StatusCode != 200 {
		t.Fatalf("manual setup failed: %+v %v", response, err)
	}
	var created struct {
		Data struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(response.Body), &created) != nil || created.Data.Status != "ACTIVE" {
		t.Fatalf("setup status: %s", response.Body)
	}
	account, err := app.Accounts.GetAccount(ctx, approvedID)
	if err != nil || account.PaymentMode != domain.PaymentModeManual || account.OpenAttemptID != "" {
		t.Fatalf("wrong account: %+v %v", account, err)
	}
	total := account.DepositAgreed
	for _, installment := range account.Installments {
		total += installment.Original
	}
	if total != 110000 || account.DepositAgreed != 10000 {
		t.Fatalf("totals diverged: %d %+v", total, account)
	}
	for _, member := range view.Members {
		if _, accountErr := app.Accounts.GetAccount(ctx, member.ID); !errors.Is(accountErr, ErrNotFound) {
			t.Fatalf("individual account created for %s", member.ID)
		}
	}
	for key := range db.items {
		if len(key) > 5 && (key[:5] == "CODE#" || key[:10] == "ADMIN_RUT#") {
			t.Fatalf("manual setup stored access key %s", key)
		}
	}
	if _, accessErr := app.tripAccess(ctx, approvedID); !errors.Is(accessErr, ErrNotFound) {
		t.Fatal("manual setup created a trip access code")
	}
	snapshot, err := app.Accounts.read(ctx, "TRIP#"+approvedID, "SETUP")
	if err != nil || len(snapshot.Startup.LookupKeys) != 0 || len(snapshot.Startup.Participants) != 2 || !snapshot.Startup.Participants[1].Free {
		t.Fatalf("snapshot wrong: %+v %v", snapshot.Startup, err)
	}
	read, err := app.HandleSetup(ctx, adminRequest("GET", ""))
	var envelope struct {
		Data SetupView `json:"data"`
	}
	if err != nil || json.Unmarshal([]byte(read.Body), &envelope) != nil || envelope.Data.Status != "ACTIVE" || len(envelope.Data.FreeParticipantIDs) != 1 {
		t.Fatalf("GET lost state: %s", read.Body)
	}
	commits := db.commits
	if again, retryErr := app.HandleSetup(ctx, adminRequest("POST", string(body))); retryErr != nil || again.StatusCode != 200 || db.commits != commits {
		t.Fatal("setup not idempotent")
	}
}

func TestTreasuryCashReportsIncludeSeparateCashLine(t *testing.T) {
	a, db := cashFixture(t, domain.PaymentModeManual)
	run(t, a, cashBody("RECORD_CASH_INSTALLMENT", "c1", 1, nil))
	run(t, a, cashBody("RECORD_CASH_DEPOSIT", "d1", 2, map[string]any{"amount": 30000}))
	run(t, a, voidBody("v1", cashReceiptID("d1"), 3))
	view, err := a.Accounts.ConsolidatedCash(context.Background(), "2027-02-01", "2027-02-28")
	if err != nil || len(view.Trips) != 1 || view.CashInflows != 100000 || view.CashOutflows != 30000 || view.Net != 70000 || view.Inflows != 0 || view.Outflows != 0 {
		t.Fatalf("consolidated cash wrong: %+v %v", view, err)
	}
	request := cashRequest(nil)
	request.RequestContext.HTTP.Method = "GET"
	request.PathParameters = map[string]string{"tripId": approvedID}
	request.QueryStringParameters = map[string]string{"from": "2027-02-01", "to": "2027-02-28"}
	response, err := (TreasuryAdminApp{Accounts: a.Accounts, Now: a.Now}).HandleCash(context.Background(), request)
	var envelope struct {
		Data struct {
			Period domain.CashPeriod `json:"period"`
		} `json:"data"`
	}
	if err != nil || response.StatusCode != 200 || json.Unmarshal([]byte(response.Body), &envelope) != nil || envelope.Data.Period.CashInflows != 100000 || envelope.Data.Period.CashOutflows != 30000 || envelope.Data.Period.Closing != 70000 {
		t.Fatalf("trip cash wrong: %d %s", response.StatusCode, response.Body)
	}
	_ = db
}
