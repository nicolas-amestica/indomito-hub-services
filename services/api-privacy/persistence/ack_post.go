package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

type ackPostSession struct {
	ID, Actor, Channel privacy.Ref
	// Binding es obligatorio para una sesión neutra y vacío para una ordinaria.
	Binding              deliveryIdentity
	Version              uint64
	Permission           string
	ValidFrom, ExpiresAt time.Time
	Revoked              bool
}

func (s ackPostSession) validIngress(id, actor, channel privacy.Ref) bool {
	return s.ID == id && s.Actor == actor && s.Channel == channel &&
		s.Version != 0 && !s.Revoked && !s.ValidFrom.IsZero() && s.ExpiresAt.After(s.ValidFrom)
}

type ackPostOwner struct {
	deliveryIdentity
	Session, Channel, Fence, Invocation privacy.Ref
	Operation, State                    string
	ControlNumber                       uint64      `json:",omitempty"`
	RuntimeInvocation                   privacy.Ref `json:",omitempty"`
}

type ackPosting struct {
	ackPostOwner
	Reservation, Correlation           privacy.Ref
	KeyHash, Fingerprint, ResponseHash string
}

type ackPostResult struct {
	deliveryIdentity
	Evidence, Event privacy.Ref
	Status          int
	AcknowledgedAt  time.Time `json:"acknowledgedAt"`
}

type ackPostExecutionKey struct{}

var errAckPostCondition = errors.New("condición de reserva de acuse rechazada")

// WithAckPostExecution habilita la reserva desde una integración privada que
// haya acreditado su presupuesto de ejecución y tenga un deadline efectivo.
// El presupuesto positivo también se reserva como margen sobre la cota UTC.
func WithAckPostExecution(ctx context.Context, budget time.Duration) context.Context {
	return context.WithValue(ctx, ackPostExecutionKey{}, budget)
}

func ackPostHash(raw []byte) string {
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func ackPostGeneration(identity deliveryIdentity) string {
	return string(identity.DeliveryID) + "#" + strconv.FormatUint(identity.Generation, 10)
}

func ackPostControlKey(pk string, identity deliveryIdentity) item {
	return key(pk, "DELIVERY_CONTROL#"+ackPostGeneration(identity))
}

// ReserveAckPost confirma el acuse sin adjuntos y reserva la salida del intento
// adquirido. El ingreso privado provee la sesión resuelta y el fence. Para el
// primer acuse también debe existir la atestación privada de esa invocación.
func (d *DynamoDB) ReserveAckPost(ctx context.Context, request privacy.Ref, attempt requesthttp.AckAttempt, opaqueKey string, cmd requesthttp.AckCommand, correlation privacy.Correlation) error {
	err := d.reserveAckPost(ctx, request, attempt, opaqueKey, cmd, correlation, false, nil)
	if errors.Is(err, errAckPostCondition) {
		// El CAS rechazado no escribió. Releer con consistencia fuerte y
		// aplicar la precedencia de las guardas sin volver a reservar.
		return d.reserveAckPost(ctx, request, attempt, opaqueKey, cmd, correlation, true, nil)
	}
	return err
}

func (d *DynamoDB) reserveAckPost(ctx context.Context, request privacy.Ref, attempt requesthttp.AckAttempt,
	opaqueKey string, cmd requesthttp.AckCommand, correlation privacy.Correlation, denialOnly bool, flow *ackPostFlow) error {
	if !validOpaqueRef(attempt.Session) || !validOpaqueRef(attempt.Actor) {
		return privacy.Unauthorized
	}
	if !validOpaqueRef(request) || !validOpaqueRef(cmd.DeliveryID) || cmd.ResponseVersion == 0 ||
		cmd.Ordinals == nil || !requesthttp.ValidAckKey(opaqueKey) || !validOpaqueRef(correlation.ID()) {
		return privacy.Malformed
	}
	pk := "REQUEST#" + string(request)
	reader := deliveryGuardReader{store: d}
	var grant ackGatewayGrant
	if flow != nil && flow.grant != "" {
		var err error
		grant, err = readAckGrant(ctx, &reader, flow.grant, request, flow.invocation.ID())
		if err != nil {
			return err
		}
		if grant.Session != attempt.Session || grant.Actor != attempt.Actor || grant.Channel != attempt.Channel ||
			grant.Generation != attempt.Generation || ackGrantSnapshot(reader.guards[0].ConditionCheck) != flow.grantSnapshot {
			return privacy.Unauthorized
		}
		flow.grantGuard = reader.guards[0].ConditionCheck
		flow.grantUntil = grant.ExpiresAt
	}
	var session ackPostSession
	if err := reader.read(ctx, key("DELIVERY_SESSION", string(attempt.Session)), &session); err != nil {
		return ackPostDenial(err, privacy.Unauthorized)
	}
	if !session.validIngress(attempt.Session, attempt.Actor, attempt.Channel) {
		return privacy.Unauthorized
	}
	before, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return err
	}
	if flow != nil && flow.grant != "" {
		if session.Version != grant.SessionVersion {
			return privacy.Unauthorized
		}
		if _, err := before.validUntil(grant.ExpiresAt, privacy.Unauthorized); err != nil {
			if err != privacy.Unauthorized {
				return err
			}
			if flow.acquired && !denialOnly {
				// La relectura tras adquirir precede a la transacción de commit.
				flow.uncertain = false
			}
			return reader.expiredAckGrant(ctx, grant, session, before)
		}
	}
	if _, err := before.validUntil(session.ExpiresAt, privacy.TokenExpired); err != nil {
		return err
	}
	if before.earliest.Before(session.ValidFrom) {
		return privacy.Unauthorized
	}
	if session.Permission != "ACK_DELIVERY" {
		return privacy.Forbidden
	}

	var generation uint64
	if flow != nil && flow.grant != "" {
		generation = grant.Generation
	}
	identity, response, delivery, err := reader.readAckDelivery(ctx, pk, request, session, generation)
	if err != nil {
		return err
	}
	from, until, err := reader.authority(ctx, pk, delivery, identity)
	if err != nil {
		return ackPostDenial(err, privacy.NotFound)
	}
	if from.IsZero() || before.earliest.Before(from) {
		return privacy.NotFound
	}
	if _, err := before.validUntil(until, privacy.NotFound); err != nil {
		return err
	}

	if denialOnly {
		return privacy.Conflict
	}

	caseKey := key(pk, "CASE")
	row, err := d.get(ctx, caseKey)
	if err != nil {
		return err
	}
	if len(row) == 0 {
		return privacy.NotFound
	}
	current := decodeCase(request, row)
	var decision privateDeliveryDecision
	if err := reader.read(ctx, deliveryDecisionKey(pk), &decision); err != nil {
		return err
	}
	if current.State != privacy.Responded || current.UpdatedAt.IsZero() ||
		!decision.validFor(current) || !decision.matchesConfirmedBinding(row) || !response.matches(current, decision) ||
		cmd.DeliveryID != identity.DeliveryID || cmd.ResponseVersion != identity.ResponseVersion ||
		delivery.Mode != "NONE" || len(cmd.Ordinals) != 0 || attempt.Generation != identity.Generation {
		return privacy.Conflict
	}
	reader.guards = append(reader.guards, types.TransactWriteItem{ConditionCheck: d.transitionCaseGuard(caseKey, row)})
	if flow != nil && flow.check != nil {
		return flow.check(reader.guards, before, session.ExpiresAt, until)
	}
	return d.reserveAckPosting(ctx, &reader, pk, identity, delivery, attempt, session, opaqueKey, cmd, correlation, current.UpdatedAt, from, until, flow)
}

// readAckDelivery agrega a la transacción las condiciones del enlace de entrega vigente.
func (reader *deliveryGuardReader) readAckDelivery(ctx context.Context, pk string, request privacy.Ref,
	session ackPostSession, generation uint64) (deliveryIdentity, deliveryResponse, privateDelivery, error) {
	var active activeDelivery
	if err := reader.read(ctx, key(pk, "DELIVERY_ACTIVE"), &active); err != nil {
		return deliveryIdentity{}, deliveryResponse{}, privateDelivery{}, ackPostDenial(err, privacy.NotFound)
	}
	identity := active.deliveryIdentity
	if generation != 0 && identity.Generation != generation {
		return deliveryIdentity{}, deliveryResponse{}, privateDelivery{}, privacy.Unauthorized
	}
	if session.Binding.RequestID == request && session.Binding.Generation != identity.Generation {
		return deliveryIdentity{}, deliveryResponse{}, privateDelivery{}, privacy.Unauthorized
	}
	if active.Status != "USABLE" || identity.RequestID != request || identity.Recipient != session.Actor ||
		!validOpaqueRef(identity.DeliveryID) || identity.Generation == 0 || identity.ResponseVersion == 0 {
		return deliveryIdentity{}, deliveryResponse{}, privateDelivery{}, privacy.NotFound
	}
	var response deliveryResponse
	if err := reader.read(ctx, key(pk, "DELIVERY_RESPONSE"), &response); err != nil {
		return deliveryIdentity{}, deliveryResponse{}, privateDelivery{}, ackPostDenial(err, privacy.NotFound)
	}
	var delivery privateDelivery
	if err := reader.read(ctx, key(pk, "DELIVERY#"+string(identity.DeliveryID)), &delivery); err != nil {
		return deliveryIdentity{}, deliveryResponse{}, privateDelivery{}, ackPostDenial(err, privacy.NotFound)
	}
	if response.RequestID != request || response.Recipient != session.Actor || response.Channel != session.Channel ||
		response.ResponseVersion != identity.ResponseVersion || !delivery.matches(response, identity) {
		return deliveryIdentity{}, deliveryResponse{}, privateDelivery{}, privacy.NotFound
	}
	if delivery.Decision == domain.Unverified {
		if session.Binding != identity {
			return deliveryIdentity{}, deliveryResponse{}, privateDelivery{}, privacy.NotFound
		}
	} else if session.Binding != (deliveryIdentity{}) {
		return deliveryIdentity{}, deliveryResponse{}, privateDelivery{}, privacy.NotFound
	}
	return identity, response, delivery, nil
}

func ackPostDenial(err error, code privacy.Code) error {
	if errors.Is(err, privacy.Conflict) {
		return code
	}
	return err
}

func (d *DynamoDB) reserveAckPosting(ctx context.Context, reader *deliveryGuardReader, pk string, identity deliveryIdentity,
	delivery privateDelivery, attempt requesthttp.AckAttempt, session ackPostSession, opaqueKey string,
	cmd requesthttp.AckCommand, correlation privacy.Correlation, respondedAt, from, until time.Time, flow *ackPostFlow) error {
	budget, _ := ctx.Value(ackPostExecutionKey{}).(time.Duration)
	integrationDeadline, bounded := ctx.Deadline()
	if budget <= 0 || !bounded || ctx.Err() != nil {
		return privacy.Unavailable
	}
	baseGuards := reader.guards[:len(reader.guards):len(reader.guards)]
	controlKey := ackPostControlKey(pk, identity)
	control, err := d.get(ctx, controlKey)
	if err != nil {
		return err
	}
	owner := ackPostOwner{deliveryIdentity: identity, Session: session.ID, Channel: session.Channel,
		Fence: attempt.Fence, Invocation: attempt.Invocation, Operation: "ACK_DELIVERY", State: "ACQUIRED"}
	if flow != nil {
		owner.ControlNumber = flow.number
		owner.RuntimeInvocation = privacy.Ref(flow.invocation.ID())
	}
	acquired, err := json.Marshal(owner)
	if err != nil || !validOpaqueRef(attempt.Fence) || !validOpaqueRef(attempt.Invocation) {
		return privacy.Conflict
	}
	if flow != nil && !flow.acquired {
		number, err := reader.nextAckControl(ctx, controlKey, control, identity)
		if err != nil {
			return err
		}
		owner.ControlNumber = number
		acquired, err = json.Marshal(owner)
		if err != nil {
			return privacy.Internal
		}
		authKey := key(pk, "DELIVERY_ACK_AUTH#"+string(attempt.Invocation))
		var auth deliveryAckAuthorization
		if flow.grant == "" {
			if err := reader.read(ctx, authKey, &auth); err != nil {
				return ackPostDenial(err, privacy.Unavailable)
			}
		}
		sample, err := d.sampleTransitionTime(ctx)
		if err != nil {
			return err
		}
		if sample.earliest.Before(session.ValidFrom) || sample.earliest.Before(from) {
			return privacy.Unavailable
		}
		deadline, err := flow.writeDeadline(sample, session.ExpiresAt, until, budget)
		if err != nil {
			return err
		}
		acquisition := reader.guards
		if flow.grant != "" {
			auth = deliveryAckAuthorization{
				deliveryIdentity: identity, InvocationID: attempt.Invocation, EvidenceID: privacy.NewCorrelation().ID(),
				AuthenticatedActor: session.Actor, Channel: session.Channel, AuthorityVersion: delivery.AuthorityVersion,
				Issuer: deliveryAckIssuer, Permission: session.Permission, AuthenticatedAt: sample.earliest,
			}
			attestation, err := d.ackPayloadAction(authKey, auth)
			if err != nil {
				return err
			}
			acquisition = append(acquisition, attestation)
		}
		if auth.deliveryIdentity != identity || auth.InvocationID != attempt.Invocation ||
			auth.AuthenticatedActor != session.Actor || auth.Channel != session.Channel ||
			auth.AuthorityVersion == 0 || auth.AuthorityVersion != delivery.AuthorityVersion ||
			auth.Issuer != deliveryAckIssuer || auth.Permission != session.Permission || !validOpaqueRef(auth.EvidenceID) ||
			auth.AuthenticatedAt.IsZero() || auth.AuthenticatedAt.Before(respondedAt) ||
			auth.AuthenticatedAt.Before(from) || auth.AuthenticatedAt.Before(session.ValidFrom) ||
			auth.AuthenticatedAt.After(sample.earliest) {
			return privacy.Conflict
		}
		flow.uncertain = true
		if err := d.acquireAckControl(ctx, controlKey, control, owner, string(acquired), acquisition,
			minAckDeadline(deadline, integrationDeadline.Add(-budget), sample.started.Add(budget))); err != nil {
			flow.uncertain = !errors.Is(err, errAckPostCondition) && !errors.Is(err, privacy.Conflict)
			return err
		}
		// Releer desde la sesión bajo la propiedad confirmada; el control
		// exacto vuelve a comprobarse antes de resolver cualquier resultado.
		flow.acquired, flow.number = true, number
		return d.reserveAckPost(ctx, identity.RequestID, attempt, opaqueKey, cmd, correlation, false, flow)
	}
	if string(acquired) != text(control, "payload") {
		return privacy.Conflict
	}

	suffix := ackPostGeneration(identity)
	resultKey := key(pk, "DELIVERY_ACK_RESULT#"+suffix)
	row, err := d.get(ctx, resultKey)
	if err != nil {
		return err
	}
	result := ackPostResult{deliveryIdentity: identity, Status: http.StatusCreated}
	ack := deliveryAcknowledgement{privateDelivery: delivery}
	replay := len(row) != 0
	if replay {
		if !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &result) ||
			result.deliveryIdentity != identity || result.Status != http.StatusCreated ||
			!validOpaqueRef(result.Evidence) || !validOpaqueRef(result.Event) {
			return privacy.Conflict
		}
		if err := reader.read(ctx, key(pk, "DELIVERY_ACK#"+string(result.Evidence)), &ack); err != nil {
			return err
		}
		if !delivery.same(ack.privateDelivery) || ack.EvidenceID != result.Evidence ||
			!ack.AcknowledgedAt.Equal(result.AcknowledgedAt) {
			return privacy.Conflict
		}
		reader.guards = append(reader.guards, d.transitionGuard(resultKey, "payload", row["payload"]))
	} else {
		var auth deliveryAckAuthorization
		if err := reader.read(ctx, key(pk, "DELIVERY_ACK_AUTH#"+string(attempt.Invocation)), &auth); err != nil {
			return ackPostDenial(err, privacy.Unavailable)
		}
		ack.EvidenceID = auth.EvidenceID
		ack.AuthenticatedActor = session.Actor
		ack.AuthenticatedInvocation = attempt.Invocation
		ack.Issuer, ack.Status = deliveryAckIssuer, "AUTHENTICATED"
	}

	var receipt deliveryServiceReceipt
	receiptKey := key(pk, "DELIVERY_SERVICE#"+string(identity.DeliveryID)+"#0")
	if err := reader.read(ctx, receiptKey, &receipt); err != nil {
		return err
	}
	if !replay {
		ack.ServiceReceipts = []privacy.Ref{receipt.ReceiptID}
	}
	sample, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return err
	}
	if !replay {
		ack.AcknowledgedAt = sample.earliest
	}
	if len(ack.ServiceReceipts) != 1 || ack.AcknowledgedAt.Before(respondedAt) ||
		ack.AcknowledgedAt.Before(from) || ack.AcknowledgedAt.After(sample.earliest) {
		return privacy.Conflict
	}
	if err := reader.serviceReceipts(ctx, pk, string(identity.DeliveryID), delivery, identity, ack, nil, from, respondedAt); err != nil {
		return err
	}
	plan, err := d.planAckAudit(ctx, ack)
	if err != nil {
		return err
	}
	if plan.replay != replay || replay && plan.eventID != result.Event {
		return privacy.Conflict
	}
	actions, err := mergeAckPostGuards(plan.actions, reader.guards)
	if err != nil {
		return err
	}

	command, err := json.Marshal(cmd)
	if err != nil {
		return privacy.Internal
	}
	keyHash, fingerprint := ackPostHash([]byte(opaqueKey)), ackPostHash(command)
	idemKey := key(pk, "DELIVERY_ACK_KEY#"+suffix+"#"+keyHash)
	idem, err := d.get(ctx, idemKey)
	if err != nil {
		return err
	}
	if len(idem) == 0 {
		idemKey["fingerprint"] = stringValue(fingerprint)
		actions = append(actions, d.put(idemKey))
	} else {
		if !replay || text(idem, "fingerprint") != fingerprint {
			return privacy.Conflict
		}
		actions = append(actions, d.transitionGuard(idemKey, "fingerprint", idem["fingerprint"]))
	}

	commitTime, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return err
	}
	if commitTime.earliest.Before(sample.earliest) || commitTime.earliest.Before(session.ValidFrom) {
		return privacy.Unavailable
	}
	deadline, err := flow.writeDeadline(commitTime, session.ExpiresAt, until, budget)
	if err != nil {
		return err
	}

	if !replay {
		ack.AcknowledgedAt = commitTime.earliest
		if err := stampAckPostAudit(plan, ack); err != nil {
			return err
		}
		result.Evidence, result.Event, result.AcknowledgedAt = ack.EvidenceID, plan.eventID, ack.AcknowledgedAt
		write, err := d.ackPayloadAction(resultKey, result)
		if err != nil {
			return err
		}
		actions = append(actions, write)
	}

	envelope, err := requesthttp.EncodeAckCreated(ack.AcknowledgedAt, correlation)
	if err != nil {
		return privacy.Internal
	}
	owner.State = "POSTING"
	posting := ackPosting{owner, privacy.NewCorrelation().ID(), correlation.ID(), keyHash, fingerprint, ackPostHash(envelope)}
	raw, err := json.Marshal(posting)
	if err != nil {
		return privacy.Internal
	}
	guard := d.transitionGuard(controlKey, "payload", control["payload"]).ConditionCheck
	guard.ExpressionAttributeValues[":posting"] = stringValue(string(raw))
	actions = append(actions, types.TransactWriteItem{Update: &types.Update{
		TableName: guard.TableName, Key: controlKey, ConditionExpression: guard.ConditionExpression,
		ExpressionAttributeNames: guard.ExpressionAttributeNames, ExpressionAttributeValues: guard.ExpressionAttributeValues,
		UpdateExpression: aws.String("SET #field = :posting"),
	}})

	// Una invocación liquidada tampoco puede volver a reservar.
	reservationID := attempt.Invocation
	if flow != nil {
		reservationID = owner.RuntimeInvocation
	}
	reservationKey := key(pk, "DELIVERY_ACK_POST#"+string(reservationID))
	reservation, err := d.ackPayloadAction(maps.Clone(reservationKey), posting)
	if err != nil {
		return err
	}
	actions = append(actions, reservation)
	sendTime, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return err
	}
	if sendTime.earliest.Before(commitTime.earliest) {
		return privacy.Unavailable
	}
	sendDeadline, err := flow.writeDeadline(sendTime, session.ExpiresAt, until, budget)
	if err != nil {
		return err
	}
	deadline = minAckDeadline(deadline, sendDeadline, integrationDeadline.Add(-budget), sendTime.started.Add(budget))
	commitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if commitCtx.Err() != nil || !time.Now().Before(deadline) {
		return privacy.Conflict
	}
	_, err = d.client.TransactWriteItems(commitCtx, &dynamodb.TransactWriteItemsInput{
		ClientRequestToken: aws.String(string(posting.Reservation)), TransactItems: actions,
	}, func(options *dynamodb.Options) { options.Retryer = aws.NopRetryer{} })

	var cancelled *types.TransactionCanceledException
	if errors.As(err, &cancelled) {
		for _, reason := range cancelled.CancellationReasons {
			if aws.ToString(reason.Code) == "ConditionalCheckFailed" {
				return errAckPostCondition
			}
		}
	}

	// DynamoDB compara las filas exactas, incluidos sus vencimientos, contra
	// las lecturas ya validadas. El deadline solo limita al cliente: un CAS
	// enviado puede escribir tarde. Ante duda dejamos POSTING ocupado y
	// jamás adoptamos esa reserva en otra invocación.
	lastSample := sendTime
	checkConfirmation := func() error {
		confirmed, err := d.sampleTransitionTime(ctx)
		if err != nil || confirmed.earliest.Before(lastSample.earliest) || confirmed.latest.Before(lastSample.latest) {
			return privacy.Unavailable
		}
		if _, err := flow.deadline(confirmed, session.ExpiresAt, until, budget); err != nil {
			return err
		}
		if commitCtx.Err() != nil || !time.Now().Before(deadline) {
			return privacy.Unavailable
		}
		lastSample = confirmed
		return nil
	}
	if flow == nil {
		if guardErr := checkConfirmation(); guardErr != nil {
			return guardErr
		}
	}
	if err != nil && cancelled != nil {
		for _, reason := range cancelled.CancellationReasons {
			if aws.ToString(reason.Code) == "TransactionConflict" {
				if flow != nil {
					return errAckPostCondition
				}
				return privacy.Conflict
			}
		}
		return privacy.Unavailable
	}
	if err == nil && flow == nil {
		return nil
	}
	if flow != nil {
		return d.verifyAckPrepared(commitCtx, pk, attempt, opaqueKey, cmd, correlation, result, baseGuards, controlKey, reservationKey, string(raw), budget, checkConfirmation, &lastSample, flow, ackAuthorityKey(pk, identity, delivery), delivery, from, until)
	}
	if err := d.confirmAckPosting(commitCtx, controlKey, reservationKey, string(raw)); err != nil {
		return err
	}
	return checkConfirmation()
}

// Ancla la vigencia al inicio monotónico de la muestra fiable.
func ackPostDeadline(sample transitionTimeSample, sessionExpiry, authorityExpiry time.Time, margin time.Duration) (time.Time, error) {
	if _, err := sample.validUntil(sessionExpiry, privacy.TokenExpired); err != nil {
		return time.Time{}, err
	}
	if _, err := sample.validUntil(authorityExpiry, privacy.NotFound); err != nil {
		return time.Time{}, err
	}
	deadline := sample.started.Add(min(sessionExpiry.Sub(sample.latest), authorityExpiry.Sub(sample.latest)) - margin)
	if !time.Now().Before(deadline) {
		return time.Time{}, privacy.Conflict
	}
	return deadline, nil
}

// Conserva la clasificación de sesión y autoridad antes de limitar por el grant.
func ackGrantDeadline(sample transitionTimeSample, deadline, grantExpiry time.Time, margin time.Duration) (time.Time, error) {
	if grantExpiry.IsZero() {
		return deadline, nil
	}
	bound := sample.started.Add(grantExpiry.Sub(sample.latest) - margin)
	if !sample.latest.Before(grantExpiry) || !time.Now().Before(bound) {
		return time.Time{}, privacy.Unauthorized
	}
	return minAckDeadline(deadline, bound), nil
}

// La planificación valida las lecturas con una muestra previa. Solo las dos
// escrituras nuevas con fecha se sellan con la muestra de la frontera de commit.
func stampAckPostAudit(plan ackAuditPlan, ack deliveryAcknowledgement) error {
	var evidence, outbox item
	for _, action := range plan.actions {
		if action.Put == nil {
			continue
		}
		row := action.Put.Item
		switch {
		case text(row, "PK") == "REQUEST#"+string(ack.RequestID) &&
			text(row, "SK") == "DELIVERY_ACK#"+string(ack.EvidenceID):
			evidence = row
		case text(row, "PK") == privacyOutboxPK && text(row, "SK") == string(plan.eventID):
			outbox = row
		}
	}
	event, ok := decodeAuditEnvelope([]byte(text(outbox, "event")))
	if !ok || evidence == nil {
		return privacy.Internal
	}
	event.OccurredAt = ack.AcknowledgedAt
	eventBytes, err := json.Marshal(event)
	if err != nil {
		return privacy.Internal
	}
	evidenceBytes, err := json.Marshal(ack)
	if err != nil || len(evidenceBytes) > maxDeliveryPayload {
		return privacy.Internal
	}
	outbox["event"] = stringValue(string(eventBytes))
	evidence["payload"] = stringValue(string(evidenceBytes))
	return nil
}

// DynamoDB admite una sola acción por fila. Las lecturas duplicadas
// deben coincidir antes de combinar sus predicados de payload.
func mergeAckPostGuards(actions, guards []types.TransactWriteItem) ([]types.TransactWriteItem, error) {
	type rowKey struct{ pk, sk string }
	indexed := make(map[rowKey]*types.ConditionCheck)
	for _, action := range actions {
		if check := action.ConditionCheck; check != nil {
			indexed[rowKey{text(check.Key, "PK"), text(check.Key, "SK")}] = check
		}
	}
	for _, action := range guards {
		check := action.ConditionCheck
		primary := rowKey{text(check.Key, "PK"), text(check.Key, "SK")}
		previous := indexed[primary]
		if previous == nil {
			actions = append(actions, action)
			indexed[primary] = check
			continue
		}
		if previous.ExpressionAttributeNames["#field"] != "payload" ||
			check.ExpressionAttributeNames["#field"] != "payload" ||
			text(previous.ExpressionAttributeValues, ":read") != text(check.ExpressionAttributeValues, ":read") {
			return nil, privacy.Conflict
		}
	}
	return actions, nil
}

// El comprobante y la propiedad deben coincidir en el mismo snapshot.
func (d *DynamoDB) confirmAckPosting(ctx context.Context, control, receipt item, expected string) error {
	raw, err := d.readAckProof(ctx, control, receipt)
	if err != nil || raw != expected {
		return privacy.Unavailable
	}
	return nil
}

func (d *DynamoDB) readAckProof(ctx context.Context, control, receipt item) (string, error) {
	client, ok := d.client.(requestReadClient)
	if !ok {
		return "", privacy.Unavailable
	}
	out, err := client.TransactGetItems(ctx, &dynamodb.TransactGetItemsInput{TransactItems: []types.TransactGetItem{
		{Get: &types.Get{TableName: d.table, Key: control}},
		{Get: &types.Get{TableName: d.table, Key: receipt}},
	}})
	if err != nil || out == nil || len(out.Responses) != 2 {
		return "", privacy.Unavailable
	}
	raw := text(out.Responses[0].Item, "payload")
	if raw == "" || raw != text(out.Responses[1].Item, "payload") {
		return "", privacy.Unavailable
	}
	return raw, nil
}
