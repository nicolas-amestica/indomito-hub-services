package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

func auditTestRef() privacy.Ref { return privacy.NewCorrelation().ID() }

func auditTestEvent(t *testing.T, id, aggregate privacy.Ref, version uint64) privacy.Event {
	t.Helper()
	event, _, err := privacy.NewNeutralEvent(id, aggregate, auditTestRef(), privacy.NewCorrelation(), version,
		privacy.DeliveryAcknowledged, privacy.DomainPrivacy, privacy.Success, time.Unix(1800000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func TestAuditHistoryAccess(t *testing.T) {
	aggregate := auditTestRef()
	event := auditTestEvent(t, auditTestRef(), aggregate, 1)
	// El almacén sin cliente detecta cualquier acceso prematuro a persistencia.
	store := new(DynamoDB)
	for _, tc := range []struct {
		name        string
		scope       auditScope
		read        error
		discrepancy error
		write       error
	}{
		{"sin rol", auditScope{}, privacy.Forbidden, privacy.Forbidden, privacy.Forbidden},
		{"retención", auditScope{role: privacy.AuditRetention, aggregate: aggregate}, privacy.Forbidden, privacy.Forbidden, privacy.Forbidden},
		{"escritor fuera de ámbito", auditScope{role: privacy.AuditWrite, aggregate: auditTestRef()}, privacy.Forbidden, privacy.Forbidden, privacy.NotFound},
		{"lector fuera de ámbito", auditScope{role: privacy.AuditRead, aggregate: auditTestRef()}, privacy.NotFound, privacy.Forbidden, privacy.Forbidden},
		{"conciliación fuera de ámbito", auditScope{role: auditReconcile, aggregate: auditTestRef()}, privacy.Forbidden, privacy.NotFound, privacy.Forbidden},
		{"autorización indisponible", auditScope{lookupErr: errors.New("synthetic")}, privacy.Unavailable, privacy.Unavailable, privacy.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if history, err := store.readAuditHistory(t.Context(), tc.scope, aggregate); err != tc.read || history.events != nil || history.gaps != nil {
				t.Fatal("lectura sin denegación uniforme")
			}
			if discrepancies, err := store.readAuditDiscrepancies(t.Context(), tc.scope, aggregate); err != tc.discrepancy || discrepancies != nil {
				t.Fatal("conciliación sin denegación uniforme")
			}
			if err := store.consumeAuditAcknowledgment(t.Context(), tc.scope, event); err != tc.write {
				t.Fatal("escritura sin denegación uniforme")
			}
		})
	}

	writer := auditScope{role: privacy.AuditWrite, aggregate: aggregate}
	for _, kind := range []privacy.EventType{privacy.RequestTransitioned, privacy.DeliveryAcknowledged} {
		wrong, err := privacy.NewEvent(auditTestRef(), aggregate, auditTestRef(), privacy.NewCorrelation(), 1,
			kind, privacy.DomainContract, privacy.Success, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := store.consumeAuditAcknowledgment(t.Context(), writer, wrong); err != privacy.Invalid {
			t.Fatal("sobre ajeno aceptado")
		}
	}
	if err := store.consumeAuditAcknowledgment(t.Context(), writer, privacy.Event{}); err != privacy.Invalid {
		t.Fatal("sobre vacío aceptado")
	}
}

func TestDynamoDBLocalAuditHistory(t *testing.T) {
	for _, order := range []string{"directo", "inverso", "concurrente"} {
		t.Run(order, func(t *testing.T) {
			ctx, client, table := localDynamoTable(t)
			aggregate, firstID, secondID, otherID := auditTestRef(), auditTestRef(), auditTestRef(), auditTestRef()
			writer := auditScope{role: privacy.AuditWrite, aggregate: aggregate}
			reader := auditScope{role: privacy.AuditRead, aggregate: aggregate}
			reconciler := auditScope{role: auditReconcile, aggregate: aggregate}
			first := auditTestEvent(t, firstID, aggregate, 1)
			second := auditTestEvent(t, secondID, aggregate, 1)
			other := auditTestEvent(t, otherID, aggregate, math.MaxUint64)

			store, err := NewDynamoDB(client, table)
			if err != nil {
				t.Fatal(err)
			}
			consume := func(event privacy.Event) {
				t.Helper()
				if err := store.consumeAuditAcknowledgment(ctx, writer, event); err != nil {
					t.Errorf("consumir acuse: %v", err)
				}
			}
			consume(other)
			read := func() auditHistory {
				t.Helper()
				history, err := store.readAuditHistory(ctx, reader, aggregate)
				if err != nil {
					t.Fatal(err)
				}
				return history
			}
			if history := read(); len(history.events) != 1 || history.events[0].ID != otherID ||
				!slices.Equal(history.gaps, []auditGap{{1, math.MaxUint64 - 1}}) {
				t.Fatal("hueco inicial incorrecto")
			}

			expectedWinner := firstID
			switch order {
			case "directo":
				consume(other)
				store, err = NewDynamoDB(client, table)
				if err != nil {
					t.Fatal(err)
				}
				consume(first)
				consume(first)
				consume(other)
				if history := read(); len(history.events) != 2 || history.events[0].ID != firstID ||
					history.events[1].ID != otherID || !slices.Equal(history.gaps, []auditGap{{2, math.MaxUint64 - 1}}) {
					t.Fatal("la llegada tardía no concilió el hueco")
				}
				consume(second)
			case "inverso":
				expectedWinner = secondID
				consume(second)
				consume(first)
			case "concurrente":
				gate := &auditWriteGate{DynamoClient: client, ready: make(chan struct{}, 2), release: make(chan struct{})}
				store, err = NewDynamoDB(gate, table)
				if err != nil {
					t.Fatal(err)
				}
				var group sync.WaitGroup
				group.Go(func() { consume(first) })
				group.Go(func() { consume(second) })
				for range 2 {
					select {
					case <-gate.ready:
					case <-ctx.Done():
						t.Error("ambas escrituras deben llegar juntas a DynamoDB Local")
					}
				}
				close(gate.release)
				group.Wait()
			}

			// Una instancia nueva reconstruye la historia desde DynamoDB.
			store, err = NewDynamoDB(client, table)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range []privacy.Event{first, second, other, second, first} {
				consume(event)
			}

			position, err := store.get(ctx, key(auditHistoryPK(aggregate), auditPosition(1)))
			winner, valid := decodeAuditEnvelope([]byte(text(position, "event")))
			if err != nil || !valid || (winner.ID != firstID && winner.ID != secondID) ||
				(order != "concurrente" && winner.ID != expectedWinner) {
				t.Fatal("primer registro sobrescrito o ausente")
			}
			disputed, ok := position["disputed"].(*types.AttributeValueMemberBOOL)
			if !ok || !disputed.Value {
				t.Fatal("posición sin marca de disputa")
			}
			for _, id := range []privacy.Ref{firstID, secondID, otherID} {
				row, err := store.get(ctx, key("AUDIT_EVENT#"+string(id), "V1"))
				stored, valid := decodeAuditEnvelope([]byte(text(row, "event")))
				if err != nil || !valid || stored.ID != id || stored.Aggregate != aggregate {
					t.Fatal("registro inmutable ausente")
				}
			}
			if history := read(); len(history.events) != 1 || history.events[0].ID != otherID {
				t.Fatal("historial ordinario incorrecto después de disputa")
			}
			if rows, err := store.readAuditDiscrepancies(ctx, reader, aggregate); err != privacy.Forbidden || rows != nil {
				t.Fatal("el lector ordinario obtuvo discrepancias")
			}
			rows, err := store.readAuditDiscrepancies(ctx, reconciler, aggregate)
			if err != nil || len(rows) != 1 || rows[0].ID == winner.ID || (rows[0].ID != firstID && rows[0].ID != secondID) {
				t.Fatal("discrepancia duplicada o ausente")
			}
			if err := store.consumeAuditAcknowledgment(ctx, writer, auditTestEvent(t, firstID, aggregate, 2)); err != privacy.Conflict {
				t.Fatalf("reutilización inconsistente del ID: %v", err)
			}
			foreign := auditTestRef()
			if err := store.consumeAuditAcknowledgment(ctx, auditScope{role: privacy.AuditWrite, aggregate: foreign},
				auditTestEvent(t, firstID, foreign, 1)); err != privacy.Conflict {
				t.Fatalf("reutilización de ID entre agregados: %v", err)
			}
			if history, err := store.readAuditHistory(ctx, auditScope{role: privacy.AuditRead, aggregate: foreign}, foreign); err != nil || len(history.events) != 0 {
				t.Fatal("la reutilización escribió una posición")
			}
		})
	}
}

// La barrera sincroniza los dos intentos de alta antes de enviar sus
// transacciones reales. Los reintentos pasan sin esperar.
type auditWriteGate struct {
	DynamoClient
	arrivals atomic.Uint32
	ready    chan struct{}
	release  chan struct{}
}

func (c *auditWriteGate) TransactWriteItems(ctx context.Context, input *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if c.arrivals.Add(1) <= 2 {
		c.ready <- struct{}{}
		select {
		case <-c.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.DynamoClient.TransactWriteItems(ctx, input, options...)
}

func TestAuditEnvelopeAllowlist(t *testing.T) {
	aggregate, principal := auditTestRef(), auditTestRef()
	event, evidence, err := privacy.NewNeutralEvent(auditTestRef(), aggregate, principal, privacy.NewCorrelation(), 1,
		privacy.DeliveryAcknowledged, privacy.DomainPrivacy, privacy.Success, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := event.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	projection, ok := decodeAuditEnvelope(raw)
	if !ok || projection.Actor != evidence.Actor || projection.Actor == principal {
		t.Fatal("actor opaco inválido")
	}
	projected, err := json.Marshal(projection)
	if err != nil || string(projected) != string(raw) {
		t.Fatal("la proyección alteró el sobre")
	}
	if _, ok := decodeAuditEnvelope(append(append([]byte{}, raw[:len(raw)-1]...), []byte(`,"principal":"synthetic"}`)...)); ok {
		t.Fatal("se aceptó un campo fuera de la lista permitida")
	}
}

func TestDynamoDBLocalAuditHistoryAtomicity(t *testing.T) {
	ctx, client, table := localDynamoTable(t)
	aggregate, originalID, conflictID := auditTestRef(), auditTestRef(), auditTestRef()
	writer := auditScope{role: privacy.AuditWrite, aggregate: aggregate}
	reader := auditScope{role: privacy.AuditRead, aggregate: aggregate}
	reconciler := auditScope{role: auditReconcile, aggregate: aggregate}
	original := auditTestEvent(t, originalID, aggregate, 1)
	conflict := auditTestEvent(t, conflictID, aggregate, 1)

	store, err := NewDynamoDB(&auditFaultClient{DynamoClient: client, loseResponse: true}, table)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.consumeAuditAcknowledgment(ctx, writer, original); err != nil {
		t.Fatalf("no se recuperó el commit de respuesta perdida: %v", err)
	}
	store, err = NewDynamoDB(&auditFaultClient{DynamoClient: client}, table)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.consumeAuditAcknowledgment(ctx, writer, conflict); err != privacy.Unavailable {
		t.Fatalf("fallo transaccional inesperado: %v", err)
	}
	// Verificar y reintentar sobre la misma tabla con el cliente real.
	store, err = NewDynamoDB(client, table)
	if err != nil {
		t.Fatal(err)
	}
	row, err := store.get(ctx, key("AUDIT_EVENT#"+string(conflictID), "V1"))
	if err != nil {
		t.Fatalf("leer ID después del rechazo: %v", err)
	}
	if len(row) != 0 {
		t.Fatal("ID registrado por transacción rechazada")
	}
	history, err := store.readAuditHistory(ctx, reader, aggregate)
	if err != nil {
		t.Fatalf("leer historial después del rechazo: %v", err)
	}
	if len(history.events) != 1 || history.events[0].ID != originalID {
		t.Fatal("la transacción rechazada alteró el historial")
	}
	rows, err := store.readAuditDiscrepancies(ctx, reconciler, aggregate)
	if err != nil {
		t.Fatalf("leer discrepancias después del rechazo: %v", err)
	}
	if len(rows) != 0 {
		t.Fatal("la transacción rechazada dejó una discrepancia")
	}
	if err := store.consumeAuditAcknowledgment(ctx, writer, conflict); err != nil {
		t.Fatalf("reintentar evento después del rechazo: %v", err)
	}
	rows, err = store.readAuditDiscrepancies(ctx, reconciler, aggregate)
	if err != nil {
		t.Fatalf("leer discrepancias después del reintento: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != conflictID {
		t.Fatal("el reintento no registró la discrepancia esperada")
	}
}

type auditFaultClient struct {
	DynamoClient
	loseResponse bool
}

func (c *auditFaultClient) TransactWriteItems(ctx context.Context, input *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if !c.loseResponse {
		// El ID es nuevo. La condición imposible aborta la transacción real
		// después de incluir la marca y el alta privada.
		condition := "attribute_exists(PK)"
		input.TransactItems[len(input.TransactItems)-1].Put.ConditionExpression = &condition
		return c.DynamoClient.TransactWriteItems(ctx, input, options...)
	}
	out, err := c.DynamoClient.TransactWriteItems(ctx, input, options...)
	if err != nil {
		return out, err
	}
	return nil, errors.New("synthetic response loss")
}
