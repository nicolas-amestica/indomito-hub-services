package persistence

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"math"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

func ackAggregateKey(pk string, version uint64) item {
	return key(pk, "DELIVERY_ACK_AGGREGATE#"+strconv.FormatUint(version, 10))
}

func ackAggregateOwnerKey(ref privacy.Ref) item {
	return key("DELIVERY_ACK_AGGREGATE", string(ref))
}

// newAckAggregateActions se compone con la creación de la respuesta. Tras un
// resultado incierto, el creador debe recuperar la asignación persistida.
func (d *DynamoDB) newAckAggregateActions(request privacy.Ref, version uint64) (privacy.Ref, []types.TransactWriteItem, error) {
	return d.ackAggregateActions(rand.Reader, request, version)
}

func (d *DynamoDB) ackAggregateActions(entropy io.Reader, request privacy.Ref, version uint64) (privacy.Ref, []types.TransactWriteItem, error) {
	if !validOpaqueRef(request) || version == 0 {
		return "", nil, privacy.Invalid
	}
	// Usar los 128 bits como datos aleatorios y conservar la codificación canónica.
	var opaque ulid.ULID
	if _, err := io.ReadFull(entropy, opaque[:]); err != nil || opaque == (ulid.ULID{}) {
		return "", nil, privacy.Internal
	}
	ref := privacy.Ref(opaque.String())
	binding := ackAggregateKey("REQUEST#"+string(request), version)
	owner := ackAggregateOwnerKey(ref)
	owner["request"] = stringValue(string(request))
	owner["version"] = number(version)
	binding["aggregate"] = stringValue(string(ref))
	binding["sequence"] = number(0)
	return ref, []types.TransactWriteItem{d.put(binding), d.put(owner)}, nil
}

type ackAuditReceipt struct {
	EvidenceID, EventID privacy.Ref
	Sequence            uint64
}

type ackAuditPlan struct {
	eventID, aggregate privacy.Ref
	replay             bool
	actions            []types.TransactWriteItem
}

func (d *DynamoDB) ackPayloadAction(primary item, payload any) (types.TransactWriteItem, error) {
	raw, err := json.Marshal(payload)
	if err != nil || len(raw) > maxDeliveryPayload {
		return types.TransactWriteItem{}, privacy.Invalid
	}
	primary["payload"] = stringValue(string(raw))
	return d.put(primary), nil
}

// planAckAudit recibe evidencia ya validada por el flujo privado de entrega.
// El llamador debe añadir al mismo commit las guardas exactas de autoridad
// vigente, comprobantes de servicio confirmados y estado de negocio, sin
// repetir las claves ya protegidas aquí. Ante un fallo incierto, planificar de
// nuevo. El replay requiere esas mismas verificaciones y ninguna escritura de
// negocio. El resultado solo se acredita si la transacción confirma.
func (d *DynamoDB) planAckAudit(ctx context.Context, ack deliveryAcknowledgement) (ackAuditPlan, error) {
	var plan ackAuditPlan
	if !validOpaqueRef(ack.RequestID) || !validOpaqueRef(ack.DeliveryID) ||
		!validOpaqueRef(ack.Recipient) || !validOpaqueRef(ack.EvidenceID) ||
		!validOpaqueRef(ack.AuthenticatedInvocation) || ack.AuthenticatedActor != ack.Recipient ||
		ack.ResponseVersion == 0 || ack.Generation == 0 || ack.AcknowledgedAt.IsZero() ||
		ack.Issuer != deliveryAckIssuer || ack.Status != "AUTHENTICATED" {
		return plan, privacy.Invalid
	}
	pk := "REQUEST#" + string(ack.RequestID)
	reader := deliveryGuardReader{store: d}
	var response deliveryResponse
	if err := reader.read(ctx, key(pk, "DELIVERY_RESPONSE"), &response); err != nil {
		return plan, err
	}
	if response.Decision == domain.Unverified && (response.Subject != "" || response.Trip != "") {
		return plan, privacy.Conflict
	}
	var active activeDelivery
	if err := reader.read(ctx, key(pk, "DELIVERY_ACTIVE"), &active); err != nil {
		return plan, err
	}
	identity := deliveryIdentity{ack.RequestID, ack.DeliveryID, ack.Recipient, ack.Generation, ack.ResponseVersion}
	if active.Status != "USABLE" || active.deliveryIdentity != identity || !ack.matches(response, identity) {
		return plan, privacy.Conflict
	}
	var delivery privateDelivery
	if err := reader.read(ctx, key(pk, "DELIVERY#"+string(ack.DeliveryID)), &delivery); err != nil {
		return plan, err
	}
	if !ack.same(delivery) {
		return plan, privacy.Conflict
	}

	var authorization deliveryAckAuthorization
	if err := reader.read(ctx, key(pk, "DELIVERY_ACK_AUTH#"+string(ack.AuthenticatedInvocation)), &authorization); err != nil {
		return plan, err
	}
	if authorization.deliveryIdentity != identity || authorization.InvocationID != ack.AuthenticatedInvocation ||
		authorization.EvidenceID != ack.EvidenceID || authorization.AuthenticatedActor != ack.AuthenticatedActor ||
		authorization.Channel != ack.Channel || authorization.AuthorityVersion == 0 ||
		authorization.AuthorityVersion != ack.AuthorityVersion || authorization.Issuer != deliveryAckIssuer ||
		authorization.Permission != "ACK_DELIVERY" || authorization.AuthenticatedAt.IsZero() ||
		authorization.AuthenticatedAt.After(ack.AcknowledgedAt) {
		return plan, privacy.Conflict
	}

	binding := ackAggregateKey(pk, ack.ResponseVersion)
	row, err := d.get(ctx, binding)
	if err != nil {
		return plan, err
	}
	aggregate := privacy.Ref(text(row, "aggregate"))
	sequence, ok := ackSequence(row["sequence"])
	if !ok || !validOpaqueRef(aggregate) {
		return plan, privacy.Conflict
	}
	ownerKey := ackAggregateOwnerKey(aggregate)
	owner, err := d.get(ctx, ownerKey)
	if err != nil {
		return plan, err
	}
	if text(owner, "request") != string(ack.RequestID) || unsigned(owner, "version") != ack.ResponseVersion {
		return plan, privacy.Conflict
	}
	ownerGuard := d.transitionGuard(ownerKey, "request", owner["request"])
	ownerGuard.ConditionCheck.ConditionExpression = aws.String("#field = :read AND #version = :version")
	ownerGuard.ConditionCheck.ExpressionAttributeNames["#version"] = "version"
	ownerGuard.ConditionCheck.ExpressionAttributeValues[":version"] = owner["version"]
	reader.guards = append(reader.guards, ownerGuard)

	receiptKey := key(pk, "DELIVERY_ACK_AUDIT#"+strconv.FormatUint(ack.ResponseVersion, 10)+"#"+strconv.FormatUint(ack.Generation, 10))
	receiptRow, err := d.get(ctx, receiptKey)
	if err != nil {
		return plan, err
	}
	linkKey := key(pk, "DELIVERY_ACK_LINK#"+string(ack.DeliveryID))
	evidenceKey := key(pk, "DELIVERY_ACK#"+string(ack.EvidenceID))
	link := deliveryAcknowledgementLink{identity, ack.EvidenceID}

	bindingGuard := d.transitionGuard(binding, "aggregate", row["aggregate"]).ConditionCheck
	if len(receiptRow) != 0 {
		reader.guards = append(reader.guards, types.TransactWriteItem{ConditionCheck: bindingGuard})
		return reader.replayAckAudit(ctx, ack, link, aggregate, sequence, receiptKey, receiptRow, linkKey, evidenceKey)
	}
	if sequence == math.MaxUint64 {
		return plan, privacy.Conflict
	}

	// Incrementar por CAS mantiene la secuencia contigua incluso si falla
	// alguna condición de la operación de negocio.
	bindingGuard.ExpressionAttributeNames["#sequence"] = "sequence"
	bindingGuard.ExpressionAttributeValues[":previous"] = row["sequence"]
	bindingGuard.ExpressionAttributeValues[":next"] = number(sequence + 1)
	actions := append(reader.guards, types.TransactWriteItem{Update: &types.Update{
		TableName: d.table, Key: binding,
		ConditionExpression:       aws.String("#field = :read AND #sequence = :previous"),
		UpdateExpression:          aws.String("SET #sequence = :next"),
		ExpressionAttributeNames:  bindingGuard.ExpressionAttributeNames,
		ExpressionAttributeValues: bindingGuard.ExpressionAttributeValues,
	}})
	eventID := privacy.NewCorrelation().ID()
	correlation := privacy.NewCorrelation()
	var event privacy.Event
	if ack.Decision == domain.Unverified {
		var evidence privacy.NeutralEvidence
		event, evidence, err = privacy.NewNeutralEvent(eventID, aggregate, ack.AuthenticatedActor, correlation,
			sequence+1, privacy.DeliveryAcknowledged, privacy.DomainPrivacy, privacy.Success, ack.AcknowledgedAt)
		if err == nil {
			if evidence.Actor == evidence.Principal || evidence.Actor == eventID ||
				evidence.Actor == aggregate || evidence.Actor == correlation.ID() {
				return plan, privacy.Conflict
			}
			reservation := key("DELIVERY_ACK_NEUTRAL_ACTOR", string(evidence.Actor))
			reservation["eventRef"] = stringValue(string(eventID))
			actions = append(actions, d.put(reservation))
			privateAction, privateErr := d.ackPayloadAction(ackNeutralEvidenceKey(eventID), evidence)
			if privateErr != nil {
				return plan, privateErr
			}
			actions = append(actions, privateAction)
		}
	} else {
		event, err = privacy.NewEvent(eventID, aggregate, ack.AuthenticatedActor, correlation,
			sequence+1, privacy.DeliveryAcknowledged, privacy.DomainPrivacy, privacy.Success, ack.AcknowledgedAt)
	}
	if err != nil {
		return plan, err
	}
	raw, err := event.MarshalJSON()
	if err != nil {
		return plan, privacy.Unavailable
	}
	outbox := key(privacyOutboxPK, string(eventID))
	outbox["event"] = stringValue(string(raw))
	actions = append(actions, d.put(outbox))
	for _, record := range []struct {
		primary item
		payload any
	}{
		{receiptKey, ackAuditReceipt{ack.EvidenceID, eventID, sequence + 1}},
		{linkKey, link},
		{evidenceKey, ack},
	} {
		action, err := d.ackPayloadAction(record.primary, record.payload)
		if err != nil {
			return plan, err
		}
		actions = append(actions, action)
	}
	return ackAuditPlan{eventID: eventID, aggregate: aggregate, actions: actions}, nil
}

func ackSequence(value types.AttributeValue) (uint64, bool) {
	number, ok := value.(*types.AttributeValueMemberN)
	if !ok || number == nil {
		return 0, false
	}
	sequence, err := strconv.ParseUint(number.Value, 10, 64)
	return sequence, err == nil && strconv.FormatUint(sequence, 10) == number.Value
}

func ackNeutralEvidenceKey(eventID privacy.Ref) item {
	return key("DELIVERY_ACK_NEUTRAL_EVIDENCE", string(eventID))
}

func (r *deliveryGuardReader) replayAckAudit(ctx context.Context, ack deliveryAcknowledgement,
	link deliveryAcknowledgementLink, aggregate privacy.Ref, sequence uint64,
	receiptKey, receiptRow, linkKey, evidenceKey item) (ackAuditPlan, error) {
	var plan ackAuditPlan
	var receipt ackAuditReceipt
	if !decodeDeliveryPayload(text(receiptRow, "payload"), maxDeliveryPayload, &receipt) ||
		receipt.EvidenceID != ack.EvidenceID || !validOpaqueRef(receipt.EventID) ||
		receipt.Sequence == 0 || receipt.Sequence > sequence {
		return plan, privacy.Conflict
	}
	r.guards = append(r.guards, r.store.transitionGuard(receiptKey, "payload", receiptRow["payload"]))
	var storedLink deliveryAcknowledgementLink
	if err := r.read(ctx, linkKey, &storedLink); err != nil {
		return plan, err
	}
	var storedAck deliveryAcknowledgement
	if err := r.read(ctx, evidenceKey, &storedAck); err != nil {
		return plan, err
	}
	rawAck, err := json.Marshal(ack)
	if err != nil || storedLink != link ||
		string(rawAck) != text(r.guards[len(r.guards)-1].ConditionCheck.ExpressionAttributeValues, ":read") {
		return plan, privacy.Conflict
	}

	outbox := key(privacyOutboxPK, string(receipt.EventID))
	row, err := r.store.get(ctx, outbox)
	if err != nil {
		return plan, err
	}
	event, ok := decodeAuditEnvelope([]byte(text(row, "event")))
	if !ok || event.ID != receipt.EventID || event.Aggregate != aggregate ||
		event.Version != receipt.Sequence || !event.OccurredAt.Equal(ack.AcknowledgedAt) {
		return plan, privacy.Conflict
	}
	r.guards = append(r.guards, r.store.transitionGuard(outbox, "event", row["event"]))
	if ack.Decision == domain.Unverified {
		var evidence privacy.NeutralEvidence
		if err := r.read(ctx, ackNeutralEvidenceKey(event.ID), &evidence); err != nil {
			return plan, err
		}
		if evidence != (privacy.NeutralEvidence{EventID: event.ID, Actor: event.Actor, Principal: ack.AuthenticatedActor}) ||
			event.Actor == ack.AuthenticatedActor {
			return plan, privacy.Conflict
		}
	} else if event.Actor != ack.AuthenticatedActor {
		return plan, privacy.Conflict
	}
	return ackAuditPlan{eventID: event.ID, aggregate: aggregate, replay: true, actions: r.guards}, nil
}
