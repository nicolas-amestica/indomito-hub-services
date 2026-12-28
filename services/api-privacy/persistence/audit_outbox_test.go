package persistence

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

type auditOutboxReadClient struct {
	DynamoClient
	read func(*dynamodb.GetItemInput) *dynamodb.GetItemOutput
}

func (c auditOutboxReadClient) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return c.read(in), nil
}

func auditOutboxRow(t *testing.T, id privacy.Ref, event privacy.Event) item {
	t.Helper()
	raw, err := event.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	row := key(privacyOutboxPK, string(id))
	row["event"] = stringValue(string(raw))
	return row
}

func TestAuditOutboxValidation(t *testing.T) {
	id, aggregate := auditTestRef(), auditTestRef()
	writer := auditScope{role: privacy.AuditWrite, aggregate: aggregate}
	event := auditTestEvent(t, id, aggregate, 1)
	store := new(DynamoDB) // Las denegaciones previas no deben consultar DynamoDB.
	if err := store.consumeAuditAcknowledgmentFromOutbox(t.Context(), auditScope{}, id); err != privacy.Forbidden {
		t.Fatalf("rol ausente: %v", err)
	}
	if err := store.consumeAuditAcknowledgmentFromOutbox(t.Context(), writer, "invalid"); err != privacy.Invalid {
		t.Fatalf("ID inválido: %v", err)
	}
	for _, tc := range []struct {
		name  string
		scope auditScope
		edit  func(item) item
		want  error
	}{
		{"ausente", writer, func(item) item { return nil }, privacy.NotFound},
		{"PK incorrecta", writer, func(row item) item { row["PK"] = stringValue("OTHER"); return row }, privacy.Unavailable},
		{"SK incorrecta", writer, func(row item) item { row["SK"] = stringValue("OTHER"); return row }, privacy.Unavailable},
		{"sobre no canónico", writer, func(row item) item { row["event"] = stringValue(" " + text(row, "event")); return row }, privacy.Unavailable},
		{"ID distinto", writer, func(item) item {
			return auditOutboxRow(t, id, auditTestEvent(t, auditTestRef(), aggregate, 1))
		}, privacy.Unavailable},
		{"evento ajeno", writer, func(item) item {
			other, err := privacy.NewEvent(id, aggregate, auditTestRef(), privacy.NewCorrelation(), 1,
				privacy.RequestTransitioned, privacy.DomainPrivacy, privacy.Success, time.Unix(1800000000, 0))
			if err != nil {
				t.Fatal(err)
			}
			return auditOutboxRow(t, id, other)
		}, privacy.Unavailable},
		{"ámbito ajeno", auditScope{role: privacy.AuditWrite, aggregate: auditTestRef()}, nil, privacy.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := auditOutboxRow(t, id, event)
			if tc.edit != nil {
				row = tc.edit(row)
			}
			store := &DynamoDB{client: auditOutboxReadClient{read: func(in *dynamodb.GetItemInput) *dynamodb.GetItemOutput {
				if !aws.ToBool(in.ConsistentRead) || text(in.Key, "PK") != privacyOutboxPK || text(in.Key, "SK") != string(id) {
					t.Fatal("lectura de origen incorrecta")
				}
				return &dynamodb.GetItemOutput{Item: row}
			}}}
			if err := store.consumeAuditAcknowledgmentFromOutbox(t.Context(), tc.scope, id); err != tc.want {
				t.Fatalf("resultado %v, esperado %v", err, tc.want)
			}
		})
	}
}

func TestDynamoDBLocalAuditOutbox(t *testing.T) {
	ctx, client, table := localDynamoTable(t)
	id, neutralID, aggregate := auditTestRef(), auditTestRef(), auditTestRef()
	writer := auditScope{role: privacy.AuditWrite, aggregate: aggregate}
	event, err := privacy.NewEvent(id, aggregate, auditTestRef(), privacy.NewCorrelation(), 1,
		privacy.DeliveryAcknowledged, privacy.DomainPrivacy, privacy.Success, time.Unix(1800000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	put := func(row item) {
		t.Helper()
		if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: row}); err != nil {
			t.Fatal(err)
		}
	}
	first := auditOutboxRow(t, id, event)
	second := auditOutboxRow(t, neutralID, auditTestEvent(t, neutralID, aggregate, 1))
	put(first)
	put(second)
	store, err := NewDynamoDB(&auditFaultClient{DynamoClient: client, loseResponse: true}, table)
	if err != nil {
		t.Fatal(err)
	}
	for _, eventID := range []privacy.Ref{id, id, neutralID, neutralID} {
		if err := store.consumeAuditAcknowledgmentFromOutbox(ctx, writer, eventID); err != nil {
			t.Fatalf("consumo o replay: %v", err)
		}
	}
	for _, row := range []item{first, second} {
		stored, err := store.get(ctx, key(text(row, "PK"), text(row, "SK")))
		if err != nil || text(stored, "event") != text(row, "event") {
			t.Fatal("el consumo alteró el origen")
		}
	}
	reader, err := NewDynamoDB(client, table)
	if err != nil {
		t.Fatal(err)
	}
	history, err := reader.readAuditHistory(ctx, auditScope{role: privacy.AuditRead, aggregate: aggregate}, aggregate)
	if err != nil || len(history.events) != 0 {
		t.Fatal("la posición disputada debe quedar oculta")
	}
	discrepancies, err := reader.readAuditDiscrepancies(ctx, auditScope{role: auditReconcile, aggregate: aggregate}, aggregate)
	if err != nil || len(discrepancies) != 1 || discrepancies[0].ID != neutralID {
		t.Fatal("discrepancia privada incorrecta")
	}
	put(auditOutboxRow(t, id, auditTestEvent(t, id, aggregate, 2)))
	if err := store.consumeAuditAcknowledgmentFromOutbox(ctx, writer, id); err != privacy.Conflict {
		t.Fatalf("ID reutilizado: %v", err)
	}
}

type auditOutboxMutationClient struct {
	DynamoClient
	beforeCommit func()
}

func (c *auditOutboxMutationClient) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if c.beforeCommit != nil {
		c.beforeCommit()
		c.beforeCommit = nil
	}
	return c.DynamoClient.TransactWriteItems(ctx, in, opts...)
}

func TestDynamoDBLocalAuditOutboxSourceFence(t *testing.T) {
	for _, action := range []string{"eliminar", "reemplazar"} {
		t.Run(action, func(t *testing.T) {
			ctx, client, table := localDynamoTable(t)
			id, aggregate := auditTestRef(), auditTestRef()
			primary := key(privacyOutboxPK, string(id))
			put := func(version uint64) {
				t.Helper()
				row := auditOutboxRow(t, id, auditTestEvent(t, id, aggregate, version))
				if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: row}); err != nil {
					t.Fatal(err)
				}
			}
			put(1)
			mutation := &auditOutboxMutationClient{DynamoClient: client, beforeCommit: func() {
				if action == "reemplazar" {
					put(2)
					return
				}
				if _, err := client.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &table, Key: primary}); err != nil {
					t.Fatal(err)
				}
			}}
			store, err := NewDynamoDB(mutation, table)
			if err != nil {
				t.Fatal(err)
			}
			writer := auditScope{role: privacy.AuditWrite, aggregate: aggregate}
			if err := store.consumeAuditAcknowledgmentFromOutbox(ctx, writer, id); err != privacy.Conflict {
				t.Fatalf("cambio de origen: %v", err)
			}
			for _, target := range []item{
				key("AUDIT_EVENT#"+string(id), "V1"),
				key(auditHistoryPK(aggregate), auditPosition(1)),
				key(auditHistoryPK(aggregate), auditPosition(2)),
			} {
				if row, err := store.get(ctx, target); err != nil || len(row) != 0 {
					t.Fatal("la transacción dejó una proyección")
				}
			}
		})
	}
}
