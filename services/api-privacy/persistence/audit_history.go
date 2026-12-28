package persistence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

const auditReconcile privacy.AuditOperation = "RECONCILE"

// auditScope representa la autorización vigente que resolvió el servidor.
// El productor y los lectores privados deben resolverla antes de cada operación.
type auditScope struct {
	role      privacy.AuditOperation
	aggregate privacy.Ref
	lookupErr error
}

func (s auditScope) authorize(operation privacy.AuditOperation, aggregate privacy.Ref) error {
	if operation == auditReconcile {
		if s.role == auditReconcile {
			s.role = privacy.AuditRead
		} else {
			s.role = ""
		}
		operation = privacy.AuditRead
	}
	return privacy.AuthorizeAudit(s.role, operation, s.aggregate, aggregate, s.lookupErr)
}

// auditEnvelope refleja la lista permitida del sobre v1 de libs/privacy.
type auditEnvelope struct {
	ID          privacy.Ref       `json:"eventId"`
	Schema      uint              `json:"schemaVersion"`
	Type        privacy.EventType `json:"type"`
	OccurredAt  time.Time         `json:"occurredAt"`
	Aggregate   privacy.Ref       `json:"aggregateRef"`
	Version     uint64            `json:"aggregateVersion"`
	Correlation privacy.Ref       `json:"correlationId"`
	Actor       privacy.Ref       `json:"actorRef"`
	Domain      privacy.Domain    `json:"domain"`
	Outcome     privacy.Outcome   `json:"outcome"`
}

func decodeAuditEnvelope(raw []byte) (auditEnvelope, bool) {
	var event auditEnvelope
	if json.Unmarshal(raw, &event) != nil || event.Schema != 1 ||
		event.Type != privacy.DeliveryAcknowledged || event.Domain != privacy.DomainPrivacy ||
		event.Outcome != privacy.Success || event.Version == 0 || event.OccurredAt.IsZero() ||
		!validOpaqueRef(event.ID) || !validOpaqueRef(event.Aggregate) ||
		!validOpaqueRef(event.Correlation) || !validOpaqueRef(event.Actor) {
		return auditEnvelope{}, false
	}
	canonical, err := json.Marshal(event)
	return event, err == nil && bytes.Equal(canonical, raw)
}

func auditPosition(version uint64) string {
	return fmt.Sprintf("%020d", version)
}

func auditHistoryPK(aggregate privacy.Ref) string {
	return "AUDIT_HISTORY#" + string(aggregate)
}

func auditDiscrepancyPK(aggregate privacy.Ref) string {
	return "AUDIT_DISCREPANCY#" + string(aggregate)
}

// consumeAuditAcknowledgment registra un sobre del productor privado confirmado.
func (d *DynamoDB) consumeAuditAcknowledgment(ctx context.Context, scope auditScope, event privacy.Event) error {
	raw, err := event.MarshalJSON()
	if err != nil {
		return privacy.Invalid
	}
	envelope, ok := decodeAuditEnvelope(raw)
	if !ok {
		return privacy.Invalid
	}
	return d.persistAuditAcknowledgment(ctx, scope, envelope, string(raw), nil)
}

func (d *DynamoDB) persistAuditAcknowledgment(ctx context.Context, scope auditScope, envelope auditEnvelope, raw string, source *types.ConditionCheck) error {
	if err := scope.authorize(privacy.AuditWrite, envelope.Aggregate); err != nil {
		return err
	}

	idKey := key("AUDIT_EVENT#"+string(envelope.ID), "V1")
	idRow := key(text(idKey, "PK"), text(idKey, "SK"))
	idRow["event"] = stringValue(raw)
	pk, sk := auditHistoryPK(envelope.Aggregate), auditPosition(envelope.Version)
	for attempt := 0; attempt < 5; attempt++ {
		prior, err := d.get(ctx, idKey)
		if err != nil {
			return err
		}
		if len(prior) != 0 {
			if text(prior, "event") == raw {
				return nil
			}
			return privacy.Conflict
		}

		writes, err := d.auditPositionWrites(ctx, envelope, raw, pk, sk)
		if err != nil {
			return err
		}
		writes = append(writes, d.put(idRow))
		if source != nil {
			writes = append(writes, types.TransactWriteItem{ConditionCheck: source})
		}
		_, err = d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
			TransactItems: writes,
		})
		if err == nil {
			return nil
		}

		// Una respuesta perdida puede corresponder a un commit confirmado.
		prior, readErr := d.get(ctx, idKey)
		if readErr != nil {
			return readErr
		}
		if len(prior) != 0 {
			if text(prior, "event") == raw {
				return nil
			}
			return privacy.Conflict
		}
		var canceled *types.TransactionCanceledException
		if source != nil && errors.As(err, &canceled) && len(canceled.CancellationReasons) == len(writes) &&
			aws.ToString(canceled.CancellationReasons[len(writes)-1].Code) == "ConditionalCheckFailed" {
			return privacy.Conflict
		}
		var conflict *types.TransactionConflictException
		if consentWriteError(err) != privacy.Conflict && !errors.As(err, &conflict) {
			break
		}
	}
	return privacy.Unavailable
}

func (d *DynamoDB) auditPositionWrites(ctx context.Context, event auditEnvelope, raw, pk, sk string) ([]types.TransactWriteItem, error) {
	position := key(pk, sk)
	row, err := d.get(ctx, position)
	if err != nil {
		return nil, err
	}
	if len(row) == 0 {
		position["event"] = stringValue(raw)
		return []types.TransactWriteItem{d.put(position)}, nil
	}

	original := text(row, "event")
	stored, valid := decodeAuditEnvelope([]byte(original))
	if !valid || stored.Aggregate != event.Aggregate || stored.Version != event.Version {
		return nil, privacy.Unavailable
	}
	// El ID pudo confirmarse tras la primera lectura. La condición global
	// impedirá escribir una discrepancia para ese mismo ID.
	discrepancy := key(auditDiscrepancyPK(event.Aggregate), sk+"#"+string(event.ID))
	discrepancy["event"] = stringValue(raw)
	mark := types.TransactWriteItem{Update: &types.Update{
		TableName: d.table, Key: position,
		ConditionExpression:      aws.String("#event = :original"),
		UpdateExpression:         aws.String("SET disputed = :yes"),
		ExpressionAttributeNames: map[string]string{"#event": "event"},
		ExpressionAttributeValues: item{
			":original": stringValue(original),
			":yes":      &types.AttributeValueMemberBOOL{Value: true},
		},
	}}
	return []types.TransactWriteItem{d.put(discrepancy), mark}, nil
}

type auditGap struct{ first, last uint64 }

type auditHistory struct {
	events []auditEnvelope
	gaps   []auditGap
}

// readAuditHistory lee las posiciones visibles en orden. Las claves durables
// representan la secuencia dispersa. Cada hueco se devuelve como un intervalo
// entre posiciones visibles, incluso si abarca miles de millones de versiones.
func (d *DynamoDB) readAuditHistory(ctx context.Context, scope auditScope, aggregate privacy.Ref) (auditHistory, error) {
	if err := scope.authorize(privacy.AuditRead, aggregate); err != nil {
		return auditHistory{}, err
	}
	var history auditHistory
	var previous uint64
	err := d.queryAudit(ctx, auditHistoryPK(aggregate), func(row item) error {
		if flag, ok := row["disputed"]; ok {
			if disputed, valid := flag.(*types.AttributeValueMemberBOOL); valid && disputed.Value {
				return nil
			}
			return privacy.Unavailable
		}
		event, ok := decodeAuditEnvelope([]byte(text(row, "event")))
		if !ok || event.Aggregate != aggregate || text(row, "SK") != auditPosition(event.Version) || event.Version <= previous {
			return privacy.Unavailable
		}
		if event.Version-previous > 1 {
			history.gaps = append(history.gaps, auditGap{previous + 1, event.Version - 1})
		}
		history.events = append(history.events, event)
		previous = event.Version
		return nil
	})
	if err != nil {
		return auditHistory{}, err
	}
	return history, nil
}

func (d *DynamoDB) readAuditDiscrepancies(ctx context.Context, scope auditScope, aggregate privacy.Ref) ([]auditEnvelope, error) {
	if err := scope.authorize(auditReconcile, aggregate); err != nil {
		return nil, err
	}
	var events []auditEnvelope
	err := d.queryAudit(ctx, auditDiscrepancyPK(aggregate), func(row item) error {
		event, ok := decodeAuditEnvelope([]byte(text(row, "event")))
		if !ok || event.Aggregate != aggregate || text(row, "SK") != auditPosition(event.Version)+"#"+string(event.ID) {
			return privacy.Unavailable
		}
		events = append(events, event)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return events, nil
}

func (d *DynamoDB) queryAudit(ctx context.Context, pk string, visit func(item) error) error {
	client, ok := d.client.(interface {
		Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	})
	if !ok {
		return privacy.Unavailable
	}
	input := &dynamodb.QueryInput{
		TableName: d.table, ConsistentRead: aws.Bool(true),
		KeyConditionExpression:    aws.String("PK = :pk"),
		ExpressionAttributeValues: item{":pk": stringValue(pk)},
	}
	for {
		out, err := client.Query(ctx, input)
		if err != nil || out == nil {
			return privacy.Unavailable
		}
		for _, row := range out.Items {
			if text(row, "PK") != pk {
				return privacy.Unavailable
			}
			if err := visit(row); err != nil {
				return err
			}
		}
		if len(out.LastEvaluatedKey) == 0 {
			return nil
		}
		input.ExclusiveStartKey = out.LastEvaluatedKey
	}
}
