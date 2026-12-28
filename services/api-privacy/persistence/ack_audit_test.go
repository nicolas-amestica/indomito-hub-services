package persistence

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

func TestDynamoDBLocalAckAuditProducer(t *testing.T) {
	ctx, client, table := localDynamoTable(t)
	store, err := NewDynamoDB(client, table)
	if err != nil {
		t.Fatal(err)
	}
	request, recipient, channel := auditTestRef(), auditTestRef(), auditTestRef()
	pk := "REQUEST#" + string(request)
	scope := privacy.Scope{Subject: auditTestRef(), Trip: auditTestRef()}
	now := time.Unix(1800000000, 0).UTC()
	respondedAt := now.Add(-time.Minute)
	authorityKey := func(ack deliveryAcknowledgement) item {
		if ack.Decision == domain.Unverified {
			return key(pk, "NEUTRAL_AUTHORITY#"+string(ack.DeliveryID))
		}
		return transitionAuthorityKey(domain.RequestSnapshot{Claimant: ack.Recipient, Scope: scope})
	}
	receiptKey := func(ack deliveryAcknowledgement) item {
		return key(pk, "DELIVERY_SERVICE#"+string(ack.DeliveryID)+"#0")
	}
	identityOf := func(ack deliveryAcknowledgement) deliveryIdentity {
		return deliveryIdentity{ack.RequestID, ack.DeliveryID, ack.Recipient, ack.Generation, ack.ResponseVersion}
	}
	commit := func(actions []types.TransactWriteItem) error {
		_, err := client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: actions})
		return err
	}
	putFixture := func(primary item, payload any) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		primary["payload"] = stringValue(string(raw))
		if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: primary}); err != nil {
			t.Fatal(err)
		}
	}
	authority := func() privacy.AuthorityRecord {
		return privacy.AuthorityRecord{
			Actor: recipient, Scope: scope, Kind: privacy.LegalRepresentative,
			Version: 1, Evidence: auditTestRef(), ValidFrom: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
			Rights: []privacy.Right{privacy.Access}, Purposes: []privacy.Purpose{},
		}
	}
	respond := func(actions ...domain.TransitionType) domain.RequestSnapshot {
		t.Helper()
		operator := domain.Operator{Actor: auditTestRef(), Permissions: actions}
		current := domain.RequestSnapshot{
			RequestVersion: privacy.RequestVersion{Right: privacy.Access, State: privacy.Received, Version: 1, ReceivedAt: respondedAt.Add(-time.Minute)},
			ID:             request, AssignedTo: operator.Actor, Claimant: recipient, Scope: scope,
		}
		for _, action := range actions {
			evidence := domain.TransitionEvidence{
				Ref: auditTestRef(), Type: action, RequestID: request, RequestVersion: current.Version,
				ManifestVersion: 1, AuthorityVersion: 1, IdentityVerified: action == domain.Verify,
				DenialCovered:   action == domain.Deny || action == domain.DenyUnverified,
				NeutralResponse: action == domain.DenyUnverified,
			}
			facts := domain.TransitionFacts{
				Evidence: evidence, Authority: authority(),
				Manifest: domain.CoverageManifest{RequestID: request, Right: current.Right, Version: 1, Complete: true},
			}
			next, err := domain.ApplyTransition(current, domain.TransitionInput{
				Type: action, ExpectedVersion: current.Version, EvidenceRef: evidence.Ref,
			}, operator, facts, respondedAt)
			if err != nil {
				t.Fatal(err)
			}
			current = next
		}
		return current
	}
	setup := func(current domain.RequestSnapshot, generation uint64) (deliveryAcknowledgement, privacy.Ref) {
		t.Helper()
		version, decision := current.Version, current.Decision
		resolution := privateDeliveryDecision{
			RequestID: request, Recipient: recipient, Channel: channel, Decision: decision,
			ResponseVersion: version, Version: 1, Mode: "NONE",
		}
		response := deliveryResponse{RequestID: request, Recipient: recipient, Channel: channel,
			Right: current.Right, ResponseVersion: version, DecisionVersion: resolution.Version,
			AuthorityVersion: 1, Decision: decision, Mode: "NONE"}
		if decision != domain.Unverified {
			response.Subject, response.Trip = current.Scope.Subject, current.Scope.Trip
		}
		if !resolution.validFor(current) || !response.matches(current, resolution) {
			t.Fatal("respuesta sintética incompatible con el modelo")
		}
		var aggregate privacy.Ref
		if generation == 1 {
			ref, actions, err := store.newAckAggregateActions(request, version)
			if err != nil {
				t.Fatal(err)
			}
			// La asignación se confirma junto a la creación de la respuesta.
			create, err := store.ackPayloadAction(key(pk, "DELIVERY_RESPONSE"), response)
			if err != nil {
				t.Fatal(err)
			}
			if err := commit(append(actions, create)); err != nil {
				t.Fatal(err)
			}
			aggregate = ref
		}
		delivery := privateDelivery{deliveryResponse: response, DeliveryID: auditTestRef(),
			Generation: generation, Ordinals: []uint64{}}
		identity := deliveryIdentity{request, delivery.DeliveryID, recipient, generation, version}
		ack := deliveryAcknowledgement{privateDelivery: delivery, EvidenceID: auditTestRef(),
			AuthenticatedActor: recipient, AuthenticatedInvocation: auditTestRef(),
			Issuer: deliveryAckIssuer, Status: "AUTHENTICATED", AcknowledgedAt: now.Add(-time.Second),
			ServiceReceipts: []privacy.Ref{auditTestRef()}}
		putFixture(key(pk, "DELIVERY_ACTIVE"), activeDelivery{identity, "USABLE"})
		deliveryKey := key(pk, "DELIVERY#"+string(delivery.DeliveryID))
		deliveryKey["ackState"] = stringValue("PENDING")
		putFixture(deliveryKey, delivery)
		putFixture(key(pk, "DELIVERY_ACK_AUTH#"+string(ack.AuthenticatedInvocation)), deliveryAckAuthorization{
			deliveryIdentity: identity, InvocationID: ack.AuthenticatedInvocation, EvidenceID: ack.EvidenceID,
			AuthenticatedActor: recipient, Channel: channel, AuthorityVersion: 1,
			Issuer: deliveryAckIssuer, Permission: "ACK_DELIVERY", AuthenticatedAt: ack.AcknowledgedAt,
		})
		from, until := now.Add(-time.Hour), now.Add(time.Hour)
		if decision == domain.Unverified {
			putFixture(authorityKey(ack), neutralDeliveryAuthority{
				deliveryIdentity: identity, Channel: channel, Version: response.AuthorityVersion,
				ValidFrom: from, ExpiresAt: until,
			})
		} else {
			putFixture(authorityKey(ack), authority())
		}
		putFixture(receiptKey(ack), deliveryServiceReceipt{
			deliveryIdentity: identity, Channel: channel, ReceiptID: ack.ServiceReceipts[0],
			AuthorityVersion: response.AuthorityVersion, Status: confirmedService, ConfirmedAt: respondedAt,
		})
		return ack, aggregate
	}
	// El llamador compone las guardas de autorización de negocio con el plan,
	// también en el replay. Este fixture cubre entregas sin adjuntos.
	planWithBusinessGuards := func(ack deliveryAcknowledgement) (ackAuditPlan, error) {
		candidate, err := store.planAckAudit(ctx, ack)
		if err != nil {
			return ackAuditPlan{}, err
		}
		if ack.Mode != "NONE" || len(ack.ServiceReceipts) != 1 {
			return ackAuditPlan{}, privacy.Conflict
		}
		reader := deliveryGuardReader{store: store}
		identity := identityOf(ack)
		from, until, err := reader.authority(ctx, pk, ack.privateDelivery, identity)
		if err != nil {
			return ackAuditPlan{}, err
		}
		if from.IsZero() || ack.AcknowledgedAt.Before(from) || now.Before(ack.AcknowledgedAt) || !now.Before(until) {
			return ackAuditPlan{}, privacy.Conflict
		}
		if err := reader.serviceReceipts(ctx, pk, string(ack.DeliveryID), ack.privateDelivery, identity, ack, nil, from, respondedAt); err != nil {
			return ackAuditPlan{}, err
		}
		candidate.actions = append(candidate.actions, reader.guards...)
		return candidate, nil
	}
	plan := func(ack deliveryAcknowledgement) ackAuditPlan {
		t.Helper()
		result, err := planWithBusinessGuards(ack)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	// El estado de negocio vive en la fila de entrega. DynamoDB solo permite
	// una acción por clave, así que el Update conserva la guarda del payload.
	businessCommit := func(ack deliveryAcknowledgement, candidate ackAuditPlan, expected string) error {
		actions := append([]types.TransactWriteItem(nil), candidate.actions...)
		for i, action := range actions {
			guard := action.ConditionCheck
			if guard == nil || text(guard.Key, "SK") != "DELIVERY#"+string(ack.DeliveryID) {
				continue
			}
			names := maps.Clone(guard.ExpressionAttributeNames)
			values := maps.Clone(guard.ExpressionAttributeValues)
			names["#state"] = "ackState"
			values[":expected"] = stringValue(expected)
			condition := aws.String(aws.ToString(guard.ConditionExpression) + " AND #state = :expected")
			if candidate.replay {
				actions[i] = types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
					TableName: guard.TableName, Key: guard.Key, ConditionExpression: condition,
					ExpressionAttributeNames: names, ExpressionAttributeValues: values,
				}}
				return commit(actions)
			}
			values[":confirmed"] = stringValue("ACKNOWLEDGED")
			actions[i] = types.TransactWriteItem{Update: &types.Update{
				TableName: guard.TableName, Key: guard.Key,
				ConditionExpression:      condition,
				UpdateExpression:         aws.String("SET #state = :confirmed"),
				ExpressionAttributeNames: names, ExpressionAttributeValues: values,
			}}
			return commit(actions)
		}
		return errors.New("falta la guarda de entrega")
	}
	assertField := func(primary item, name, want string) {
		t.Helper()
		row, err := store.get(ctx, primary)
		if err != nil || text(row, name) != want {
			t.Fatalf("campo %s inesperado: %v", name, err)
		}
	}
	assertSequence := func(version, want uint64) {
		t.Helper()
		row, err := store.get(ctx, ackAggregateKey(pk, version))
		got, valid := ackSequence(row["sequence"])
		if err != nil || !valid || got != want {
			t.Fatalf("secuencia inesperada: %d, %v", got, err)
		}
	}
	assertAbsent := func(primary item) {
		t.Helper()
		if row, err := store.get(ctx, primary); err != nil || len(row) != 0 {
			t.Fatalf("se esperaba una fila ausente: %v", err)
		}
	}
	assertCancelled := func(err error) {
		t.Helper()
		var cancelled *types.TransactionCanceledException
		if !errors.As(err, &cancelled) {
			t.Fatalf("se esperaba cancelación transaccional: %v", err)
		}
		for _, reason := range cancelled.CancellationReasons {
			if aws.ToString(reason.Code) == "ConditionalCheckFailed" {
				return
			}
		}
		t.Fatal("la transacción no falló por una condición")
	}

	assertBusinessFences := func(ack deliveryAcknowledgement, candidate ackAuditPlan, state string, sequence uint64) {
		t.Helper()
		for _, tc := range []struct {
			name, old, next string
			primary         item
		}{
			{"autoridad revocada", `"Revoked":false`, `"Revoked":true`, authorityKey(ack)},
			{"comprobante retirado", confirmedService, "WITHDRAWN", receiptKey(ack)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				row, err := store.get(ctx, tc.primary)
				if err != nil {
					t.Fatal(err)
				}
				original := text(row, "payload")
				changed := strings.Replace(original, tc.old, tc.next, 1)
				if changed == original {
					t.Fatal("el fixture de revocación o retiro no cambió")
				}
				putFixture(maps.Clone(tc.primary), json.RawMessage(changed))
				assertCancelled(businessCommit(ack, candidate, state))
				if result, err := planWithBusinessGuards(ack); err != privacy.Conflict || len(result.actions) != 0 || result.eventID != "" {
					t.Fatalf("plan acreditado con evidencia no vigente: %v", err)
				}
				assertField(key(pk, "DELIVERY#"+string(ack.DeliveryID)), "ackState", state)
				assertSequence(ack.ResponseVersion, sequence)
				for _, action := range candidate.actions {
					if action.Put != nil {
						assertAbsent(key(text(action.Put.Item, "PK"), text(action.Put.Item, "SK")))
					}
				}
				putFixture(maps.Clone(tc.primary), json.RawMessage(original))
			})
		}
	}

	neutral := respond(domain.BeginVerification, domain.DenyUnverified)
	first, aggregate := setup(neutral, 1)
	for _, tc := range []struct {
		name          string
		subject, trip privacy.Ref
	}{
		{"sujeto neutro poblado", scope.Subject, ""},
		{"viaje neutro poblado", "", scope.Trip},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := first
			invalid.Subject, invalid.Trip = tc.subject, tc.trip
			responseKey := key(pk, "DELIVERY_RESPONSE")
			deliveryKey := key(pk, "DELIVERY#"+string(first.DeliveryID))
			pending := func() item {
				row := maps.Clone(deliveryKey)
				row["ackState"] = stringValue("PENDING")
				return row
			}
			putFixture(maps.Clone(responseKey), invalid.deliveryResponse)
			putFixture(pending(), invalid.privateDelivery)
			t.Cleanup(func() {
				putFixture(responseKey, first.deliveryResponse)
				putFixture(pending(), first.privateDelivery)
			})
			result, err := store.planAckAudit(ctx, invalid)
			if err != privacy.Conflict || len(result.actions) != 0 || result.eventID != "" {
				t.Fatalf("plan acreditado para una respuesta neutra inválida: %v", err)
			}
			assertSequence(neutral.Version, 0)
			assertField(deliveryKey, "ackState", "PENDING")
			assertAbsent(key(pk, "DELIVERY_ACK_AUDIT#3#1"))
			assertAbsent(key(pk, "DELIVERY_ACK_LINK#"+string(first.DeliveryID)))
			assertAbsent(key(pk, "DELIVERY_ACK#"+string(first.EvidenceID)))
		})
	}
	replacementRef, replacement, err := store.newAckAggregateActions(request, neutral.Version)
	if err != nil {
		t.Fatal(err)
	}
	assertCancelled(commit(replacement))
	assertAbsent(ackAggregateOwnerKey(replacementRef))
	assertField(ackAggregateKey(pk, neutral.Version), "aggregate", string(aggregate))

	collisionRef, collision, err := store.newAckAggregateActions(request, neutral.Version+1)
	if err != nil {
		t.Fatal(err)
	}
	owner := ackAggregateOwnerKey(collisionRef)
	owner["request"] = stringValue(string(auditTestRef()))
	owner["version"] = number(neutral.Version)
	if err := commit([]types.TransactWriteItem{store.put(owner)}); err != nil {
		t.Fatal(err)
	}
	assertCancelled(commit(collision))
	assertAbsent(ackAggregateKey(pk, neutral.Version+1))
	assertField(ackAggregateOwnerKey(collisionRef), "request", text(owner, "request"))

	for _, tc := range []struct {
		name   string
		change func(*deliveryAcknowledgement)
		want   error
	}{
		{"sin evidencia", func(ack *deliveryAcknowledgement) { ack.EvidenceID = "" }, privacy.Invalid},
		{"actor ajeno", func(ack *deliveryAcknowledgement) { ack.AuthenticatedActor = auditTestRef() }, privacy.Invalid},
		{"estado inválido", func(ack *deliveryAcknowledgement) { ack.Status = "PENDING" }, privacy.Invalid},
		{"evidencia ajena", func(ack *deliveryAcknowledgement) { ack.EvidenceID = auditTestRef() }, privacy.Conflict},
		{"autoridad distinta", func(ack *deliveryAcknowledgement) { ack.AuthorityVersion++ }, privacy.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := first
			tc.change(&invalid)
			if result, err := store.planAckAudit(ctx, invalid); err != tc.want || len(result.actions) != 0 {
				t.Fatalf("plan inválido: %v", err)
			}
		})
	}

	a, b := plan(first), plan(first)
	assertBusinessFences(first, a, "PENDING", 0)
	deliveryKey := key(pk, "DELIVERY#"+string(first.DeliveryID))
	assertCancelled(businessCommit(first, a, "RETIRED"))
	assertSequence(neutral.Version, 0)
	for _, action := range a.actions {
		if action.Put != nil {
			assertAbsent(key(text(action.Put.Item, "PK"), text(action.Put.Item, "SK")))
		}
	}

	// Una colisión exclusiva del outbox revierte el Update válido de entrega.
	outboxKey := key(privacyOutboxPK, string(a.eventID))
	outboxFixture := key(privacyOutboxPK, string(a.eventID))
	outboxFixture["event"] = stringValue("occupied")
	if err := commit([]types.TransactWriteItem{store.put(outboxFixture)}); err != nil {
		t.Fatal(err)
	}
	assertCancelled(businessCommit(first, a, "PENDING"))
	assertField(deliveryKey, "ackState", "PENDING")
	assertSequence(neutral.Version, 0)
	for _, action := range a.actions {
		if action.Put != nil && text(action.Put.Item, "PK") != privacyOutboxPK {
			assertAbsent(key(text(action.Put.Item, "PK"), text(action.Put.Item, "SK")))
		}
	}
	assertField(outboxKey, "event", "occupied")
	a = plan(first)
	lostResponse := errors.New("respuesta sintética perdida después del commit")
	start, results := make(chan struct{}), make(chan error, 2)
	for _, candidate := range []ackAuditPlan{a, b} {
		go func() {
			<-start
			err := businessCommit(first, candidate, "PENDING")
			if err == nil {
				err = lostResponse
			}
			results <- err
		}()
	}
	close(start)
	errA, errB := <-results, <-results
	if errB == lostResponse {
		errA, errB = errB, errA
	}
	var raceCancelled *types.TransactionCanceledException
	if errA != lostResponse || !errors.As(errB, &raceCancelled) {
		t.Fatalf("se esperaba un único commit: %v / %v", errA, errB)
	}
	assertField(deliveryKey, "ackState", "ACKNOWLEDGED")
	assertSequence(neutral.Version, 1)
	// El cliente recupera el resultado sin conocer el ID del intento ganador.
	replay := plan(first)
	if !replay.replay || (replay.eventID != a.eventID && replay.eventID != b.eventID) || replay.aggregate != aggregate {
		t.Fatal("replay no recuperó el commit original")
	}
	if err := businessCommit(first, replay, "ACKNOWLEDGED"); err != nil {
		t.Fatal(err)
	}
	for _, action := range replay.actions {
		if action.ConditionCheck == nil {
			t.Fatal("el replay incluyó escrituras")
		}
	}
	assertBusinessFences(first, replay, "ACKNOWLEDGED", 1)
	assertField(deliveryKey, "ackState", "ACKNOWLEDGED")
	assertSequence(neutral.Version, 1)
	changed := first
	changed.AcknowledgedAt = changed.AcknowledgedAt.Add(time.Second)
	if result, err := store.planAckAudit(ctx, changed); err != privacy.Conflict || len(result.actions) != 0 {
		t.Fatalf("replay con evidencia modificada: %v", err)
	}
	loser := a.eventID
	if loser == replay.eventID {
		loser = b.eventID
	}
	if row, err := store.get(ctx, key(privacyOutboxPK, string(loser))); err != nil || len(row) != 0 {
		t.Fatal("el intento cancelado dejó un evento")
	}

	second, _ := setup(neutral, 2)
	if _, err := store.planAckAudit(ctx, first); err != privacy.Conflict {
		t.Fatalf("replay de generación retirada: %v", err)
	}
	next := plan(second)
	if next.aggregate != aggregate || next.replay || next.eventID == replay.eventID {
		t.Fatal("identidad incorrecta en nueva generación")
	}
	if err := businessCommit(second, next, "PENDING"); err != nil {
		t.Fatal(err)
	}

	writer := auditScope{role: privacy.AuditWrite, aggregate: aggregate}
	for _, id := range []privacy.Ref{next.eventID, next.eventID, replay.eventID, replay.eventID} {
		if err := store.consumeAuditAcknowledgmentFromOutbox(ctx, writer, id); err != nil {
			t.Fatal(err)
		}
	}
	history, err := store.readAuditHistory(ctx, auditScope{role: privacy.AuditRead, aggregate: aggregate}, aggregate)
	if err != nil || len(history.events) != 2 {
		t.Fatalf("historial incompleto: %v", err)
	}
	for i, event := range history.events {
		expected := []privacy.Ref{replay.eventID, next.eventID}[i]
		if event.ID != expected || event.Version != uint64(i+1) || event.Actor == recipient {
			t.Fatal("orden o actor neutro incorrecto")
		}
		var evidence privacy.NeutralEvidence
		reader := deliveryGuardReader{store: store}
		if err := reader.read(ctx, ackNeutralEvidenceKey(event.ID), &evidence); err != nil ||
			evidence != (privacy.NeutralEvidence{EventID: event.ID, Actor: event.Actor, Principal: recipient}) {
			t.Fatal("vínculo privado incorrecto")
		}
		row, err := store.get(ctx, key(privacyOutboxPK, string(event.ID)))
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []privacy.Ref{recipient, channel, request, first.DeliveryID, second.DeliveryID,
			first.EvidenceID, second.EvidenceID, first.AuthenticatedInvocation, second.AuthenticatedInvocation} {
			if strings.Contains(text(row, "event"), string(private)) {
				t.Fatal("dato privado en el sobre")
			}
		}
	}
	if history.events[0].Actor == history.events[1].Actor {
		t.Fatal("actor neutro reutilizado")
	}
	// Verificar el contrato de una versión futura sin ejecutar UPDATE_RESPONSE.
	future := privateDeliveryDecision{
		RequestID: request, Recipient: recipient, Channel: channel, Decision: neutral.Decision,
		ResponseVersion: neutral.Version + 1, Version: first.DecisionVersion, Mode: "NONE",
	}
	prior := item{"decisionResponseVersion": number(neutral.Version), "decisionVersion": number(first.DecisionVersion)}
	if future.canBind(prior) {
		t.Fatal("una nueva versión aceptó la misma decisión")
	}
	future.Version++
	if !future.canBind(prior) {
		t.Fatal("una nueva versión rechazó una decisión posterior")
	}
	futureRef, actions, err := store.newAckAggregateActions(future.RequestID, future.ResponseVersion)
	if err != nil || futureRef == aggregate || len(actions) != 2 ||
		text(actions[0].Put.Item, "SK") != text(ackAggregateKey(pk, future.ResponseVersion), "SK") {
		t.Fatalf("asignación inválida para una nueva versión: %v", err)
	}
	assertSequence(neutral.Version, 2)

	request, recipient, channel = auditTestRef(), auditTestRef(), auditTestRef()
	pk = "REQUEST#" + string(request)
	scope = privacy.Scope{Subject: auditTestRef(), Trip: auditTestRef()}
	refused := respond(domain.BeginVerification, domain.Verify, domain.Deny)
	ordinary, another := setup(refused, 1)
	ordinaryPlan := plan(ordinary)
	if another == aggregate || ordinaryPlan.aggregate != another {
		t.Fatal("el expediente ordinario reutilizó el agregado")
	}
	assertBusinessFences(ordinary, ordinaryPlan, "PENDING", 0)
	if err := businessCommit(ordinary, ordinaryPlan, "PENDING"); err != nil {
		t.Fatal(err)
	}

	assertBusinessFences(ordinary, plan(ordinary), "ACKNOWLEDGED", 1)

	exhausted, _ := setup(refused, 2)
	if _, err := client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: &table, Key: ackAggregateKey(pk, refused.Version),
		UpdateExpression:          aws.String("SET #sequence = :max"),
		ExpressionAttributeNames:  map[string]string{"#sequence": "sequence"},
		ExpressionAttributeValues: item{":max": number(math.MaxUint64)},
	}); err != nil {
		t.Fatal(err)
	}
	if result, err := store.planAckAudit(ctx, exhausted); err != privacy.Conflict || len(result.actions) != 0 {
		t.Fatalf("contador agotado aceptado: %v", err)
	}
	assertSequence(refused.Version, math.MaxUint64)
	assertField(key(pk, "DELIVERY#"+string(exhausted.DeliveryID)), "ackState", "PENDING")
	assertAbsent(key(pk, "DELIVERY_ACK_AUDIT#4#2"))
	assertAbsent(key(pk, "DELIVERY_ACK_LINK#"+string(exhausted.DeliveryID)))
	assertAbsent(key(pk, "DELIVERY_ACK#"+string(exhausted.EvidenceID)))

	if err := store.consumeAuditAcknowledgmentFromOutbox(ctx, auditScope{role: privacy.AuditWrite, aggregate: another}, ordinaryPlan.eventID); err != nil {
		t.Fatal(err)
	}
	history, err = store.readAuditHistory(ctx, auditScope{role: privacy.AuditRead, aggregate: another}, another)
	if err != nil || len(history.events) != 1 || history.events[0].Version != 1 || history.events[0].Actor != recipient {
		t.Fatalf("historial ordinario incorrecto: %v", err)
	}
}

func TestAckAuditAggregateEntropy(t *testing.T) {
	store := &DynamoDB{table: aws.String("synthetic")}
	request := auditTestRef()
	entropy := ulid.ULID{0xfe, 0xdc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10, 1, 2, 3, 4, 5, 6, 7, 8}
	ref, actions, err := store.ackAggregateActions(bytes.NewReader(entropy[:]), request, 1)
	if err != nil || !validOpaqueRef(ref) || string(ref) != entropy.String() || len(actions) != 2 {
		t.Fatalf("asignación opaca inválida: %v", err)
	}
	if text(actions[0].Put.Item, "aggregate") != string(ref) || text(actions[1].Put.Item, "SK") != string(ref) {
		t.Fatal("la asignación y la reserva deben usar la misma referencia")
	}
	for _, invalid := range [][]byte{entropy[:15], make([]byte, 16)} {
		ref, actions, err := store.ackAggregateActions(bytes.NewReader(invalid), request, 1)
		if err != privacy.Internal || ref != "" || len(actions) != 0 {
			t.Fatalf("se acreditó una asignación sin entropía válida: %v", err)
		}
	}
}

func TestAckAuditSequenceEncoding(t *testing.T) {
	for _, sequence := range []uint64{0, 1, math.MaxUint64} {
		got, ok := ackSequence(number(sequence))
		if !ok || got != sequence {
			t.Fatalf("secuencia %d: %d, %t", sequence, got, ok)
		}
	}
	for _, raw := range []string{"-1", "01", "1.5", "18446744073709551616"} {
		if _, ok := ackSequence(&types.AttributeValueMemberN{Value: raw}); ok {
			t.Fatalf("secuencia inválida aceptada: %q", raw)
		}
	}
}
