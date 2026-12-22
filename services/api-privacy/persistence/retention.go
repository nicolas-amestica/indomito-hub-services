package persistence

import (
	"context"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

type taxRetentionReview struct {
	Copy, Approval                       privacy.Ref
	Revision, CopyVersion, PolicyVersion uint64
	FiscalRevision, HoldRevision         uint64
	ApprovedFrom, ExpiresAt              time.Time
}

type fiscalRetentionEvidence struct {
	Copy, Basis           privacy.Ref
	CopyVersion, Revision uint64
	Status                string
	EffectiveFrom         time.Time
}

const taxRetentionPrefix = "PRIVATE_RETENTION#PAYMENT_TAX#"

// taxRetentionSources identifies current records owned by the evidence authorities.
// Only trusted store wiring may supply these addresses. There is no production
// binding until both authoritative records and their access are verified.
type taxRetentionSources struct {
	fiscal, holds retentionSource
}

type retentionSource struct {
	table, pk, sk string
}

func (s retentionSource) valid() bool {
	return s.table != "" && s.pk != "" && s.sk != "" &&
		!strings.HasPrefix(s.pk, taxRetentionPrefix)
}

const (
	fiscalActive  = "ACTIVE"
	fiscalCleared = "CLEARED"

	// DynamoDB bounds each complete item to 400 KiB.
	maxRetentionPayload = 400 * 1024
)

// ReviewPaymentTaxRetention evaluates one privately approved review revision.
// It requires direct fiscal and hold evidence in the same transaction as the
// private review, copy and policy, and fails closed without a source binding.
// The verdict applies at the serializable read only and grants no disposition.
func (d *DynamoDB) ReviewPaymentTaxRetention(ctx context.Context, id privacy.Ref, revision uint64) privacy.RetentionDecision {
	client, ok := d.client.(requestReadClient)
	if !ok || !validOpaqueRef(id) || revision == 0 || d.taxRetentionSources == nil {
		return privacy.ReviewRequired
	}
	sources := d.taxRetentionSources(id)
	if !sources.fiscal.valid() || !sources.holds.valid() || sources.fiscal == sources.holds {
		return privacy.ReviewRequired
	}
	sample, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return privacy.ReviewRequired
	}

	pk := taxRetentionPrefix + string(id)
	gets := []types.TransactGetItem{
		{Get: &types.Get{TableName: d.table, Key: key(pk, "REVIEW")}},
		{Get: &types.Get{TableName: d.table, Key: key(pk, "COPY")}},
		{Get: &types.Get{TableName: d.table, Key: key(pk, "POLICY")}},
		{Get: &types.Get{TableName: &sources.fiscal.table, Key: key(sources.fiscal.pk, sources.fiscal.sk)}},
		{Get: &types.Get{TableName: &sources.holds.table, Key: key(sources.holds.pk, sources.holds.sk)}},
	}
	out, err := client.TransactGetItems(ctx, &dynamodb.TransactGetItemsInput{TransactItems: gets},
		func(options *dynamodb.Options) { options.RetryMaxAttempts = 1 })
	if err != nil || ctx.Err() != nil || out == nil || len(out.Responses) != len(gets) {
		return privacy.ReviewRequired
	}

	var review taxRetentionReview
	var copyEvidence privacy.RetentionCopy
	var policy privacy.RetentionPolicy
	var fiscal fiscalRetentionEvidence
	var holds privacy.HoldSnapshot
	for i, target := range []any{&review, &copyEvidence, &policy, &fiscal, &holds} {
		if !decodeDeliveryPayload(text(out.Responses[i].Item, "payload"), maxRetentionPayload, target) {
			return privacy.ReviewRequired
		}
	}
	now := sample.earliest
	if review.Copy != id || review.Revision != revision || !validOpaqueRef(review.Approval) ||
		review.ApprovedFrom.IsZero() || now.Before(review.ApprovedFrom) ||
		copyEvidence.ID != id || copyEvidence.Domain != privacy.DomainPayment || copyEvidence.Category != "tax-documents" ||
		copyEvidence.Version != review.CopyVersion || policy.Version != review.PolicyVersion ||
		fiscal.Copy != id || fiscal.CopyVersion != copyEvidence.Version || fiscal.Revision == 0 ||
		fiscal.Revision != review.FiscalRevision || !validOpaqueRef(fiscal.Basis) ||
		fiscal.EffectiveFrom.IsZero() || now.Before(fiscal.EffectiveFrom) ||
		holds.Holds == nil {
		return privacy.ReviewRequired
	}
	if _, err := sample.validUntil(review.ExpiresAt, privacy.Conflict); err != nil {
		return privacy.ReviewRequired
	}
	if fiscal.Status != fiscalActive && fiscal.Status != fiscalCleared {
		return privacy.ReviewRequired
	}
	decision := privacy.ReviewRetention(now, copyEvidence, policy, holds, review.HoldRevision, nil)
	if decision == privacy.DryRunCandidate && fiscal.Status == fiscalActive {
		return privacy.PreserveCurrent
	}
	return decision
}
