package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

// privateDeliveryDecision is the current resolution from the trusted private
// decision producer. Delivery and acknowledgement producers must never write it.
type privateDeliveryDecision struct {
	RequestID, Plan, Recipient, Channel privacy.Ref
	Decision                            domain.Decision
	ResponseVersion, Version            uint64
	Mode                                string
	Evidence                            *deliveryDecisionEvidence `json:",omitempty"`
}

type deliveryDecisionEvidence struct {
	Source [sha256.Size]byte
	Token  privacy.Ref
}

func deliveryDecisionKey(pk string) item { return key(pk, "PRIVATE_DELIVERY_DECISION") }

func (p privateDeliveryDecision) validFor(current domain.RequestSnapshot) bool {
	if p.RequestID != current.ID || p.Decision != current.Decision || p.ResponseVersion != current.Version ||
		p.Version == 0 || current.State != privacy.Responded || !current.Right.Valid() ||
		!validOpaqueRef(p.Recipient) || !validOpaqueRef(p.Channel) {
		return false
	}
	switch p.Decision {
	case domain.Unverified:
		return p.Mode == "NONE" && p.Plan == ""
	case domain.Fulfilled, domain.Partial, domain.Refused:
		return (p.Mode == "NONE" && p.Plan == "") ||
			(p.Decision != domain.Refused && (p.Mode == "SINGLE" || p.Mode == "PARTS") &&
				validOpaqueRef(p.Plan) && (current.Right == privacy.Access || current.Right == privacy.Portability))
	}
	return false
}

func (p privateDeliveryDecision) hasEvidence() bool {
	return p.Evidence != nil && validOpaqueRef(p.Evidence.Token)
}

func (p privateDeliveryDecision) matchesConfirmedBinding(row item) bool {
	return p.hasEvidence() && text(row, "decisionBindingToken") == string(p.Evidence.Token) && p.matchesCase(row)
}

func (p privateDeliveryDecision) matchesCase(row item) bool {
	return unsigned(row, "decisionVersion") == p.Version &&
		unsigned(row, "decisionResponseVersion") == p.ResponseVersion && p.matchesBinding(row)
}

func (p privateDeliveryDecision) matchesBinding(row item) bool {
	plan, ok := row["decisionDeliveryPlan"].(*types.AttributeValueMemberS)
	return ok && plan.Value == string(p.Plan) &&
		text(row, "decisionDeliveryMode") == p.Mode && text(row, "decisionDeliveryRecipient") == string(p.Recipient) &&
		text(row, "decisionDeliveryChannel") == string(p.Channel)
}

func (p privateDeliveryDecision) canBind(row item) bool {
	prior := unsigned(row, "decisionVersion")
	boundResponse := unsigned(row, "decisionResponseVersion")
	if prior == 0 {
		for _, field := range []string{"decisionVersion", "decisionResponseVersion", "decisionDeliveryMode", "decisionDeliveryPlan", "decisionDeliveryRecipient", "decisionDeliveryChannel", "decisionBindingToken"} {
			if _, exists := row[field]; exists {
				return false
			}
		}
		return true
	}
	if boundResponse == 0 {
		return false
	}
	if boundResponse == p.ResponseVersion {
		return p.Version == prior && p.matchesBinding(row)
	}
	return boundResponse < p.ResponseVersion && p.Version > prior
}

// ConsumePrivateResolution handles a versioned notification from the trusted
// private resolution workflow after its decision has been persisted. The
// notification supplies only the request ID and versions. Delivery bindings
// are loaded from the private decision under CAS.
func (d *DynamoDB) ConsumePrivateResolution(ctx context.Context, id privacy.Ref, responseVersion, decisionVersion uint64) error {
	return d.bindDeliveryDecision(ctx, id, responseVersion, decisionVersion)
}

// bindDeliveryDecision copies the independently persisted private decision to
// CASE. Both snapshots must still match at commit. An exact retry is safe;
// changing the binding requires a new response and a higher decision version.
func (d *DynamoDB) bindDeliveryDecision(ctx context.Context, id privacy.Ref, responseVersion, decisionVersion uint64) error {
	if !validOpaqueRef(id) || responseVersion == 0 || decisionVersion == 0 {
		return privacy.Invalid
	}
	pk := "REQUEST#" + string(id)
	primary := key(pk, "CASE")
	row, err := d.get(ctx, primary)
	if err != nil {
		return err
	}
	reader := deliveryGuardReader{store: d}
	var decision privateDeliveryDecision
	if err := reader.read(ctx, deliveryDecisionKey(pk), &decision); err != nil {
		return err
	}
	current := decodeCase(id, row)
	if !decision.hasEvidence() || !decision.validFor(current) || decision.ResponseVersion != responseVersion ||
		decision.Version != decisionVersion || !decision.canBind(row) {
		return privacy.Conflict
	}
	sources := deliveryGuardReader{store: d}
	var response deliveryResponse
	if err := sources.read(ctx, key(pk, "DELIVERY_RESPONSE"), &response); err != nil {
		return err
	}
	if !response.matches(current, decision) {
		return privacy.Conflict
	}
	from, until, err := sources.decisionAuthority(ctx, pk, response)
	if err != nil {
		return err
	}
	if decision.Evidence.Source != sources.decisionSource() {
		return privacy.Conflict
	}
	reader.guards = append(reader.guards, sources.guards...)
	proof, err := reader.confirmation(ctx, pk, "DECISION", decision, current.UpdatedAt, from, until)
	if err != nil {
		return err
	}
	before, _, err := d.deliveryDecisionTime(ctx, current.UpdatedAt, from, until)
	if err != nil {
		return err
	}
	if before.earliest.Before(proof.Through) {
		return privacy.Unavailable
	}
	if unsigned(row, "decisionResponseVersion") == responseVersion {
		if !decision.matchesConfirmedBinding(row) {
			return privacy.Conflict
		}
		binding, err := reader.confirmation(ctx, pk, "BINDING", decision, proof.Through, from, until)
		if err != nil {
			return err
		}
		if before.earliest.Before(binding.Through) {
			return privacy.Unavailable
		}
		return d.writeDecisionTransaction(ctx, append(reader.guards, types.TransactWriteItem{
			ConditionCheck: d.transitionCaseGuard(primary, row),
		}))
	}
	guard := d.transitionCaseGuard(primary, row)
	names, values := guard.ExpressionAttributeNames, guard.ExpressionAttributeValues
	names["#dv"], values[":dv"] = "decisionVersion", number(decision.Version)
	names["#rv"], values[":rv"] = "decisionResponseVersion", number(decision.ResponseVersion)
	names["#mode"], values[":mode"] = "decisionDeliveryMode", stringValue(decision.Mode)
	names["#plan"], values[":plan"] = "decisionDeliveryPlan", stringValue(string(decision.Plan))
	names["#recipient"], values[":recipient"] = "decisionDeliveryRecipient", stringValue(string(decision.Recipient))
	names["#channel"], values[":channel"] = "decisionDeliveryChannel", stringValue(string(decision.Channel))
	update := "SET #dv = :dv, #rv = :rv, #mode = :mode, #plan = :plan, #recipient = :recipient, #channel = :channel, #token = :token"
	names["#token"], values[":token"] = "decisionBindingToken", stringValue(string(decision.Evidence.Token))
	writes := append(reader.guards, types.TransactWriteItem{Update: &types.Update{
		TableName: guard.TableName, Key: guard.Key, ConditionExpression: guard.ConditionExpression,
		UpdateExpression: aws.String(update), ExpressionAttributeNames: names, ExpressionAttributeValues: values,
	}})
	bound := maps.Clone(row)
	for name, value := range map[string]string{"#dv": ":dv", "#rv": ":rv", "#mode": ":mode", "#plan": ":plan", "#recipient": ":recipient", "#channel": ":channel", "#token": ":token"} {
		bound[names[name]] = values[value]
	}
	return d.writeConfirmedDecision(ctx, pk, "BINDING", decision, before, current.UpdatedAt, from, until, writes,
		types.TransactWriteItem{ConditionCheck: d.transitionCaseGuard(primary, bound)})
}

type deliveryConfirmation struct {
	Digest        [sha256.Size]byte
	From, Through time.Time
}

func (p privateDeliveryDecision) confirmationKey(pk, phase string) item {
	return key(pk, "PRIVATE_DELIVERY_CONFIRMATION#"+phase+"#"+string(p.Evidence.Token))
}

func (p privateDeliveryDecision) digest() [sha256.Size]byte {
	payload, _ := json.Marshal(p) // All fields are serializable for validated decisions.
	return sha256.Sum256(payload)
}

func (r *deliveryGuardReader) confirmation(ctx context.Context, pk, phase string, decision privateDeliveryDecision, respondedAt, from, until time.Time) (deliveryConfirmation, error) {
	var proof deliveryConfirmation
	if !decision.hasEvidence() {
		return proof, privacy.Conflict
	}
	if err := r.read(ctx, decision.confirmationKey(pk, phase), &proof); err != nil {
		return proof, err
	}
	if proof.Digest != decision.digest() || from.IsZero() || respondedAt.IsZero() ||
		proof.From.Before(from) || proof.From.Before(respondedAt) || proof.Through.Before(proof.From) ||
		!proof.Through.Before(until) || proof.Through.Sub(proof.From) > maxTransitionTimeUncertainty {
		return proof, privacy.Conflict
	}
	return proof, nil
}

// A successful write followed by a trusted time sample proves that the write
// was acknowledged before expiry. A timeout only limits waiting. Retries
// must read the durable confirmation and cannot attest a previous attempt.
func (d *DynamoDB) writeConfirmedDecision(ctx context.Context, pk, phase string, decision privateDeliveryDecision, before transitionTimeSample, respondedAt, from, until time.Time, writes []types.TransactWriteItem, committed types.TransactWriteItem) error {
	remaining, err := before.validUntil(until, privacy.Conflict)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, remaining)
	err = d.writeDecisionTransaction(writeCtx, writes)
	cancel()
	if err != nil {
		return err
	}
	after, _, err := d.deliveryDecisionTime(ctx, respondedAt, from, until)
	if err != nil {
		return err
	}
	if after.earliest.Before(before.earliest) {
		return privacy.Unavailable
	}
	proof := deliveryConfirmation{Digest: decision.digest(), From: after.earliest, Through: after.latest}
	payload, err := json.Marshal(proof)
	if err != nil {
		return privacy.Unavailable
	}
	row := decision.confirmationKey(pk, phase)
	row["payload"] = stringValue(string(payload))
	return d.writeDecisionTransaction(ctx, append(writes[:len(writes)-1], committed, d.put(row)))
}

func (d *DynamoDB) writeDecisionTransaction(ctx context.Context, writes []types.TransactWriteItem) error {
	_, err := d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: writes})
	return deliveryDecisionWriteError(err)
}

func deliveryDecisionWriteError(err error) error {
	if err == nil {
		return nil
	}
	var canceled *types.TransactionCanceledException
	if errors.As(err, &canceled) {
		for _, reason := range canceled.CancellationReasons {
			if aws.ToString(reason.Code) == "ConditionalCheckFailed" {
				return privacy.Conflict
			}
		}
	}
	return privacy.Unavailable
}
