package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

// ProducePrivateDeliveryDecision publishes the current trusted DELIVERY_RESPONSE
// after verifying its recipient authority. Callers must come from the private
// resolution workflow. The arguments pin the response and decision versions.
// On success the same arguments can be sent to ConsumePrivateResolution.
func (d *DynamoDB) ProducePrivateDeliveryDecision(ctx context.Context, id privacy.Ref, responseVersion, decisionVersion uint64) error {
	if !validOpaqueRef(id) || responseVersion == 0 || decisionVersion == 0 {
		return privacy.Invalid
	}
	pk := "REQUEST#" + string(id)
	caseKey := key(pk, "CASE")
	row, err := d.get(ctx, caseKey)
	if err != nil {
		return err
	}
	current := decodeCase(id, row)
	if current.State != privacy.Responded || current.Version != responseVersion || current.UpdatedAt.IsZero() {
		return privacy.Conflict
	}

	reader := deliveryGuardReader{store: d}
	var response deliveryResponse
	if err := reader.read(ctx, key(pk, "DELIVERY_RESPONSE"), &response); err != nil {
		return err
	}
	decision := privateDeliveryDecision{
		RequestID: id, Plan: response.Plan, Recipient: response.Recipient, Channel: response.Channel,
		Decision: current.Decision, ResponseVersion: responseVersion, Version: decisionVersion, Mode: response.Mode,
	}
	if !decision.validFor(current) || !response.matches(current, decision) || !decision.canBind(row) {
		return privacy.Conflict
	}
	from, until, err := reader.decisionAuthority(ctx, pk, response)
	if err != nil {
		return err
	}
	decision.Evidence = &deliveryDecisionEvidence{
		Source: reader.decisionSource(), Token: privacy.NewCorrelation().ID(),
	}
	reader.guards = append(reader.guards, types.TransactWriteItem{ConditionCheck: d.transitionCaseGuard(caseKey, row)})
	before, _, err := d.deliveryDecisionTime(ctx, current.UpdatedAt, from, until)
	if err != nil {
		return err
	}
	write, prior, err := d.decisionWrite(ctx, pk, decision)
	if err != nil {
		return err
	}
	if prior != nil {
		proof, err := reader.confirmation(ctx, pk, "DECISION", *prior, current.UpdatedAt, from, until)
		if err != nil {
			return err
		}
		through := proof.Through
		if unsigned(row, "decisionResponseVersion") == responseVersion {
			if !prior.matchesConfirmedBinding(row) {
				return privacy.Conflict
			}
			binding, err := reader.confirmation(ctx, pk, "BINDING", *prior, through, from, until)
			if err != nil {
				return err
			}
			through = binding.Through
		}
		if before.earliest.Before(through) {
			return privacy.Unavailable
		}
		return d.writeDecisionTransaction(ctx, append(reader.guards, write))
	}
	var payload types.AttributeValue
	if write.Put != nil {
		payload = write.Put.Item["payload"]
	} else {
		payload = write.Update.ExpressionAttributeValues[":next"]
	}
	return d.writeConfirmedDecision(ctx, pk, "DECISION", decision, before, current.UpdatedAt, from, until,
		append(reader.guards, write), d.transitionGuard(deliveryDecisionKey(pk), "payload", payload))
}

func (d *DynamoDB) deliveryDecisionTime(ctx context.Context, respondedAt, from, until time.Time) (transitionTimeSample, time.Duration, error) {
	sample, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return sample, 0, err
	}
	if respondedAt.IsZero() || from.IsZero() || sample.earliest.Before(from) || sample.earliest.Before(respondedAt) {
		return sample, 0, privacy.Conflict
	}
	remaining, err := sample.validUntil(until, privacy.Conflict)
	return sample, remaining, err
}

// decisionSource binds the exact guarded response, authority and, for a
// neutral notice, active delivery. Only the digest is persisted.
func (r *deliveryGuardReader) decisionSource() [sha256.Size]byte {
	h := sha256.New()
	encoder := json.NewEncoder(h)
	for _, guard := range r.guards {
		check := guard.ConditionCheck
		payload := text(check.ExpressionAttributeValues, ":read")
		// The keys and payloads are strings, so encoding to a hash cannot fail.
		_ = encoder.Encode([3]string{text(check.Key, "PK"), text(check.Key, "SK"), payload})
	}
	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	return digest
}

func (r *deliveryGuardReader) decisionAuthority(ctx context.Context, pk string, response deliveryResponse) (time.Time, time.Time, error) {
	var identity deliveryIdentity
	if response.Decision == domain.Unverified {
		// A neutral notice has no subject scope. Its authority is tied to
		// the current delivery generation and authenticated channel.
		var active activeDelivery
		if err := r.read(ctx, key(pk, "DELIVERY_ACTIVE"), &active); err != nil {
			return time.Time{}, time.Time{}, err
		}
		identity = active.deliveryIdentity
		if active.Status != "USABLE" || identity.RequestID != response.RequestID ||
			identity.Recipient != response.Recipient || identity.ResponseVersion != response.ResponseVersion ||
			identity.Generation == 0 || !validOpaqueRef(identity.DeliveryID) {
			return time.Time{}, time.Time{}, privacy.Conflict
		}
	}
	return r.authority(ctx, pk, privateDelivery{deliveryResponse: response}, identity)
}

func (d *DynamoDB) decisionWrite(ctx context.Context, pk string, decision privateDeliveryDecision) (types.TransactWriteItem, *privateDeliveryDecision, error) {
	primary := deliveryDecisionKey(pk)
	row, err := d.get(ctx, primary)
	if err != nil {
		return types.TransactWriteItem{}, nil, err
	}
	payload, err := json.Marshal(decision)
	if err != nil {
		return types.TransactWriteItem{}, nil, privacy.Unavailable
	}
	if len(row) == 0 {
		primary["payload"] = stringValue(string(payload))
		return d.put(primary), nil, nil
	}
	var prior privateDeliveryDecision
	if !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &prior) ||
		prior.RequestID != decision.RequestID || prior.Version == 0 || prior.ResponseVersion == 0 {
		return types.TransactWriteItem{}, nil, privacy.Conflict
	}
	priorBinding, nextBinding := prior, decision
	priorBinding.Evidence, nextBinding.Evidence = nil, nil
	if priorBinding == nextBinding {
		if !prior.hasEvidence() || prior.Evidence.Source != decision.Evidence.Source {
			return types.TransactWriteItem{}, nil, privacy.Conflict
		}
		return d.transitionGuard(primary, "payload", row["payload"]), &prior, nil
	}
	if prior.Version >= decision.Version || prior.ResponseVersion >= decision.ResponseVersion {
		return types.TransactWriteItem{}, nil, privacy.Conflict
	}
	guard := d.transitionGuard(primary, "payload", row["payload"]).ConditionCheck
	guard.ExpressionAttributeValues[":next"] = stringValue(string(payload))
	return types.TransactWriteItem{Update: &types.Update{
		TableName: guard.TableName, Key: guard.Key, ConditionExpression: guard.ConditionExpression,
		ExpressionAttributeNames: guard.ExpressionAttributeNames, ExpressionAttributeValues: guard.ExpressionAttributeValues,
		UpdateExpression: aws.String("SET #field = :next"),
	}}, nil, nil
}
