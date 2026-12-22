package persistence

import (
	"context"
	"errors"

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
		for _, field := range []string{"decisionVersion", "decisionResponseVersion", "decisionDeliveryMode", "decisionDeliveryPlan", "decisionDeliveryRecipient", "decisionDeliveryChannel"} {
			if _, exists := row[field]; exists {
				return false
			}
		}
		return true
	}
	if boundResponse == 0 {
		if _, exists := row["decisionResponseVersion"]; exists {
			return false
		}
		// A legacy binding has no response marker. Preserve its destination
		// and plan when stamping it with the current response version.
	}
	if boundResponse == 0 || boundResponse == p.ResponseVersion {
		return p.Version >= prior && p.matchesBinding(row)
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
	if !decision.validFor(decodeCase(id, row)) || decision.ResponseVersion != responseVersion ||
		decision.Version != decisionVersion || !decision.canBind(row) {
		return privacy.Conflict
	}
	guard := d.transitionCaseGuard(primary, row)
	names, values := guard.ExpressionAttributeNames, guard.ExpressionAttributeValues
	names["#dv"], values[":dv"] = "decisionVersion", number(decision.Version)
	names["#rv"], values[":rv"] = "decisionResponseVersion", number(decision.ResponseVersion)
	names["#mode"], values[":mode"] = "decisionDeliveryMode", stringValue(decision.Mode)
	names["#plan"], values[":plan"] = "decisionDeliveryPlan", stringValue(string(decision.Plan))
	names["#recipient"], values[":recipient"] = "decisionDeliveryRecipient", stringValue(string(decision.Recipient))
	names["#channel"], values[":channel"] = "decisionDeliveryChannel", stringValue(string(decision.Channel))
	_, err = d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: append(reader.guards, types.TransactWriteItem{Update: &types.Update{
			TableName: guard.TableName, Key: guard.Key, ConditionExpression: guard.ConditionExpression,
			UpdateExpression:         aws.String("SET #dv = :dv, #rv = :rv, #mode = :mode, #plan = :plan, #recipient = :recipient, #channel = :channel"),
			ExpressionAttributeNames: names, ExpressionAttributeValues: values,
		}}),
	})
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
