package persistence

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

func TestPaymentTaxRetention(t *testing.T) {
	rows := make(map[string]item)
	client := &readSnapshotClient{read: func(_ context.Context, input *dynamodb.TransactGetItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
		output := &dynamodb.TransactGetItemsOutput{}
		for _, get := range input.TransactItems {
			output.Responses = append(output.Responses, types.ItemResponse{Item: rows[deliveryRowIndex(get.Get.Key)]})
		}
		return output, nil
	}}
	checkPaymentTaxRetention(t, context.Background(), client, "synthetic", nil, func(row item) {
		rows[deliveryRowIndex(row)] = row
	})
}

func TestDynamoDBLocalPaymentTaxRetention(t *testing.T) {
	ctx, dynamo, table := localDynamoTable(t)
	client := &readSnapshotClient{read: dynamo.TransactGetItems}
	checkPaymentTaxRetention(t, ctx, client, table, dynamo, func(row item) {
		t.Helper()
		if _, err := dynamo.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: row}); err != nil {
			t.Fatal(err)
		}
	})
}

func checkPaymentTaxRetention(t *testing.T, ctx context.Context, client *readSnapshotClient, table string, dynamo *dynamodb.Client, put func(item)) {
	t.Helper()
	now := time.Date(2040, 1, 2, 3, 4, 5, 0, time.UTC)
	store, err := NewDynamoDBWithTransitionTime(client, table, func(context.Context) (time.Time, time.Time, error) {
		return now, now, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	id, owner, trigger := ref(), ref(), ref()
	pk := taxRetentionPrefix + string(id)
	payload := func(sk string, value any) { put(deliveryRow(t, key(pk, sk), value)) }
	sources := taxRetentionSources{
		fiscal: retentionSource{table, "SYNTHETIC_FISCAL#" + string(id), "CURRENT"},
		holds:  retentionSource{table, "SYNTHETIC_HOLDS#" + string(id), "CURRENT"},
	}
	binding := func(privacy.Ref) taxRetentionSources { return sources }
	store.taxRetentionSources = binding
	sourceRow := func(source retentionSource, value any) item {
		return deliveryRow(t, key(source.pk, source.sk), value)
	}
	fiscalSource := func(value fiscalRetentionEvidence) { put(sourceRow(sources.fiscal, value)) }
	holdSource := func(value privacy.HoldSnapshot) { put(sourceRow(sources.holds, value)) }
	review := taxRetentionReview{
		Copy: id, Approval: ref(), Revision: 1, CopyVersion: 2, PolicyVersion: 3, FiscalRevision: 4, HoldRevision: 5,
		ApprovedFrom: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
	}
	copyEvidence := privacy.RetentionCopy{
		ID: id, Owner: owner, Trigger: trigger, Domain: privacy.DomainPayment, Category: "tax-documents",
		Version: 2, Classification: privacy.Restricted, Kind: privacy.FinancialData,
		Shape: privacy.ScalarCopy, TriggeredAt: now.Add(-2 * time.Hour),
	}
	policy := privacy.RetentionPolicy{
		Version: 3, Domain: copyEvidence.Domain, Category: copyEvidence.Category,
		Owner: owner, Trigger: trigger, Purpose: ref(), Basis: ref(), Approval: ref(),
		Disposition: privacy.Block, Duration: time.Hour, Copies: []privacy.Ref{id},
		Schemas: map[privacy.Ref]privacy.CopySchema{id: {Shape: privacy.ScalarCopy, Kind: privacy.FinancialData}},
	}
	fiscal := fiscalRetentionEvidence{Copy: id, CopyVersion: 2, Revision: 4, Basis: ref(), Status: fiscalCleared, EffectiveFrom: now}
	holds := privacy.HoldSnapshot{Copy: id, CopyVersion: 2, Revision: 5, Complete: true, Holds: []privacy.LegalHold{}}
	check := func(t *testing.T, revision uint64, want privacy.RetentionDecision) {
		t.Helper()
		if got := store.ReviewPaymentTaxRetention(ctx, id, revision); got != want {
			t.Fatalf("verdict = %s, want %s", got, want)
		}
	}

	payload("REVIEW", review)
	payload("COPY", copyEvidence)
	payload("POLICY", policy)
	payload("FISCAL", fiscal)
	payload("HOLDS", holds)
	t.Run("projections exist but neither source record exists", func(t *testing.T) {
		check(t, 1, privacy.ReviewRequired)
	})

	for _, tc := range []struct {
		name   string
		change func()
		want   privacy.RetentionDecision
	}{
		{"no trusted source binding", func() { store.taxRetentionSources = nil }, privacy.ReviewRequired},
		{"projection cannot be a source", func() {
			store.taxRetentionSources = func(privacy.Ref) taxRetentionSources {
				return taxRetentionSources{retentionSource{table, pk, "FISCAL"}, sources.holds}
			}
		}, privacy.ReviewRequired},
		{"missing fiscal source record", func() { put(key(sources.fiscal.pk, sources.fiscal.sk)) }, privacy.ReviewRequired},
		{"missing hold source record", func() { put(key(sources.holds.pk, sources.holds.sk)) }, privacy.ReviewRequired},
		{"expired review", func() { changed := review; changed.ExpiresAt = now; payload("REVIEW", changed) }, privacy.ReviewRequired},
		{"new copy version", func() { changed := copyEvidence; changed.Version++; payload("COPY", changed) }, privacy.ReviewRequired},
		{"new policy version", func() { changed := policy; changed.Version++; payload("POLICY", changed) }, privacy.ReviewRequired},
		{"unelapsed policy", func() { changed := copyEvidence; changed.TriggeredAt = now; payload("COPY", changed) }, privacy.PreserveCurrent},
		{"unapproved policy", func() { changed := policy; changed.Approval = ""; payload("POLICY", changed) }, privacy.ReviewRequired},
		{"active tax obligation with stale cleared projection", func() { changed := fiscal; changed.Status = fiscalActive; fiscalSource(changed) }, privacy.PreserveCurrent},
		{"stale fiscal revision", func() { changed := fiscal; changed.Revision++; fiscalSource(changed) }, privacy.ReviewRequired},
		{"other fiscal copy", func() { changed := fiscal; changed.Copy = ref(); fiscalSource(changed) }, privacy.ReviewRequired},
		{"future fiscal clearance", func() { changed := fiscal; changed.EffectiveFrom = now.Add(time.Hour); fiscalSource(changed) }, privacy.ReviewRequired},
		{"unknown hold list", func() { changed := holds; changed.Holds = nil; holdSource(changed) }, privacy.ReviewRequired},
		{"stale hold revision", func() { changed := holds; changed.Revision++; holdSource(changed) }, privacy.ReviewRequired},
		{"active legal hold", func() {
			changed := holds
			changed.Holds = []privacy.LegalHold{{ID: ref(), Copy: id, Owner: owner, PrivateBasis: ref(), ActiveFrom: now.Add(-time.Hour)}}
			holdSource(changed)
		}, privacy.PreserveHeld},
		{"released legal hold", func() {
			changed := holds
			changed.Holds = []privacy.LegalHold{{ID: ref(), Copy: id, Owner: owner, PrivateBasis: ref(), Release: ref(), ActiveFrom: now.Add(-time.Hour), ReleasedAt: now}}
			holdSource(changed)
		}, privacy.DryRunCandidate},
		{"expired copy cleared for dry-run", func() {}, privacy.DryRunCandidate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload("REVIEW", review)
			payload("COPY", copyEvidence)
			payload("POLICY", policy)
			payload("FISCAL", fiscal)
			payload("HOLDS", holds)
			guard := key(pk, "HOLD_GUARD")
			guard["revision"] = number(review.HoldRevision)
			put(guard)
			fiscalSource(fiscal)
			holdSource(holds)
			t.Cleanup(func() { store.taxRetentionSources = binding })
			tc.change()
			check(t, 1, tc.want)
		})
	}
	check(t, 2, privacy.ReviewRequired)
	if dynamo != nil {
		t.Run("concurrent authoritative update with unchanged projections", func(t *testing.T) {
			newFiscal, newHolds := fiscal, holds
			newFiscal.Revision++
			newFiscal.Status = fiscalActive
			newHolds.Revision++
			newHolds.Holds = []privacy.LegalHold{{ID: ref(), Copy: id, Owner: owner, PrivateBasis: ref(), ActiveFrom: now}}
			writes := []types.TransactWriteItem{
				{Put: &types.Put{TableName: &table, Item: sourceRow(sources.fiscal, newFiscal)}},
				{Put: &types.Put{TableName: &table, Item: sourceRow(sources.holds, newHolds)}},
			}
			update := func() error {
				_, err := dynamo.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: writes})
				return err
			}

			startRace := make(chan struct{})
			writeResult := make(chan error, 1)
			go func() {
				<-startRace
				writeResult <- update()
			}()
			close(startRace)
			decision := store.ReviewPaymentTaxRetention(ctx, id, review.Revision)
			if err := <-writeResult; err != nil {
				var canceled *types.TransactionCanceledException
				conflict := false
				if errors.As(err, &canceled) {
					for _, reason := range canceled.CancellationReasons {
						conflict = conflict || (reason.Code != nil && *reason.Code == "TransactionConflict")
					}
				}
				if !conflict {
					t.Fatalf("race authoritative update: %v", err)
				}
				if err := update(); err != nil {
					t.Fatalf("commit after read conflict: %v", err)
				}
			}
			// The read may serialize before the update, or reject the new revision
			// or a transaction conflict. A read after the commit must reject it.
			if decision != privacy.DryRunCandidate && decision != privacy.ReviewRequired {
				t.Fatalf("concurrent verdict = %s", decision)
			}
			check(t, review.Revision, privacy.ReviewRequired)

			fiscalSource(fiscal)
			holdSource(holds)
			started := make(chan struct{})
			committed := make(chan error, 1)
			go func() {
				select {
				case <-started:
					committed <- update()
				case <-ctx.Done():
					committed <- ctx.Err()
				}
			}()
			originalRead := client.read
			defer func() { client.read = originalRead }()
			client.read = func(ctx context.Context, input *dynamodb.TransactGetItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
				close(started)
				if err := <-committed; err != nil {
					t.Fatalf("commit concurrent authority update: %v", err)
				}
				return originalRead(ctx, input, opts...)
			}
			check(t, review.Revision, privacy.ReviewRequired)
		})
	}
	originalRead := client.read
	client.read = func(context.Context, *dynamodb.TransactGetItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
		return nil, errors.New("synthetic transaction conflict")
	}
	defer func() { client.read = originalRead }()
	check(t, 1, privacy.ReviewRequired)
}
