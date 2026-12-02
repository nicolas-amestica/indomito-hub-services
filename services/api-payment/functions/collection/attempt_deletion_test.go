package collection

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

type deletionFake struct {
	calls int
	err   error
}

func (d *deletionFake) DeletePendingPayment(_ context.Context, paymentID string) error {
	if paymentID != "abcdefghijkl" {
		panic("unexpected payment ID")
	}
	d.calls++
	return d.err
}

func TestDeleteExpiredCheckoutFailsClosed(t *testing.T) {
	for _, scenario := range []string{"eligible", "ambiguous DELETE", "unexpired", "verifying", "confirmed", "amount mismatch", "different payment", "notification received", "claim failed"} {
		t.Run(scenario, func(t *testing.T) {
			s, db, inspector := confirmationFixture(t)
			ctx := context.Background()
			audit := reconciliationAudit()
			now := audit.RecordedAt
			expired := now.Add(-25 * time.Hour)
			inspector.result.Status, inspector.result.StatusDetail = "pending", "pending"
			inspector.result.ConciliationDate = time.Time{}
			inspector.result.ExpiresDate = expired
			paymentID := inspector.result.PaymentID
			deleter := &deletionFake{}
			switch scenario {
			case "ambiguous DELETE":
				deleter.err = errors.New("response lost")
			case "unexpired":
				inspector.result.ExpiresDate = now.Add(time.Hour)
			case "verifying":
				inspector.result.Status = "verifying"
			case "confirmed":
				inspector.result.Status, inspector.result.StatusDetail = "done", "normal"
			case "amount mismatch":
				inspector.result.Amount = "10000"
			case "different payment":
				paymentID = "mnopqrstuvwx"
			}
			checkout, err := s.put(record{PK: "ATTEMPT#attempt", SK: "CHECKOUT", AccountID: "account",
				Checkout: &CheckoutResult{PaymentID: inspector.result.PaymentID, ExpiresAt: expired}}, "attribute_not_exists(pk)", nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{checkout}}); err != nil {
				t.Fatal(err)
			}
			if scenario == "notification received" {
				notification, err := s.put(record{PK: khipuNotificationKey(paymentID), SK: "META"}, "attribute_not_exists(pk)", nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{notification}}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "claim failed" {
				db.failOnCommit = db.commits + 1
			}

			err = s.deleteExpiredCheckout(ctx, inspector, deleter, "attempt", paymentID, audit, now)
			wantCalls := 0
			if scenario == "eligible" || scenario == "ambiguous DELETE" {
				wantCalls = 1
			}
			if (err == nil) != (scenario == "eligible") || deleter.calls != wantCalls {
				t.Fatalf("err=%v, DELETE calls=%d, want %d", err, deleter.calls, wantCalls)
			}
			account, err := s.GetAccount(ctx, "account")
			if err != nil || account.OpenAttemptID != "attempt" {
				t.Fatalf("deletion alone must not release the installment: %v", err)
			}
			if wantCalls == 1 {
				claim, err := s.read(ctx, "ATTEMPT#attempt", "DELETE_REQUEST")
				if err != nil || claim.DeletionAudit == nil || claim.DeletionAudit.Actor != audit.Actor || claim.ProviderPaymentID != paymentID {
					t.Fatalf("missing deletion audit: %v", err)
				}
				if err := s.deleteExpiredCheckout(ctx, inspector, deleter, "attempt", paymentID, audit, now); err == nil || deleter.calls != 1 {
					t.Fatal("retry repeated DELETE")
				}
			}
		})
	}
}
