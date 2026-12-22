// Package persistence implements the DynamoDB public intake store.
package persistence

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

// DynamoClient is the least set of operations required for public intake.
type DynamoClient interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

// DynamoDB persists attempts, case metadata, private contacts and outbox rows
// in a table with string PK and SK attributes.
type DynamoDB struct {
	client         DynamoClient
	table          *string
	transitionTime TransitionTimeSource

	taxRetentionSources func(privacy.Ref) taxRetentionSources
}

var _ domain.DurableIntakeStore = (*DynamoDB)(nil)

// NewDynamoDB binds intake to the supplied table and client.
func NewDynamoDB(client DynamoClient, table string) (*DynamoDB, error) {
	if client == nil || table == "" {
		return nil, privacy.Invalid
	}
	return &DynamoDB{client: client, table: aws.String(table)}, nil
}

type item = map[string]types.AttributeValue

func stringValue(s string) *types.AttributeValueMemberS {
	return &types.AttributeValueMemberS{Value: s}
}

func number(n uint64) *types.AttributeValueMemberN {
	return &types.AttributeValueMemberN{Value: strconv.FormatUint(n, 10)}
}

func timestamp(t time.Time) *types.AttributeValueMemberS {
	return stringValue(t.UTC().Format(time.RFC3339Nano))
}

func key(pk, sk string) item {
	return item{"PK": stringValue(pk), "SK": stringValue(sk)}
}

func attemptKey(id domain.KeyID, kind string) item {
	return key("IDEMPOTENCY#PUBLIC_INTAKE#"+hex.EncodeToString(id[:]), kind)
}

func text(row item, field string) string {
	if value, ok := row[field].(*types.AttributeValueMemberS); ok {
		return value.Value
	}
	return ""
}

func (d *DynamoDB) get(ctx context.Context, primary item) (item, error) {
	out, err := d.client.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: d.table, Key: primary, ConsistentRead: aws.Bool(true),
	})
	if err != nil || out == nil {
		return nil, privacy.Unavailable
	}
	return out.Item, nil
}

// Read gives precedence to a legacy row in the fixed scope. Incomplete rows
// act as durable exclusions. Only inventoried legacy results can replay.
func (d *DynamoDB) Read(ctx context.Context, id domain.KeyID, versioned bool) (*domain.Attempt, error) {
	row, err := d.get(ctx, attemptKey(id, "LEGACY"))
	if err != nil {
		return nil, err
	}
	if len(row) != 0 {
		inventoried, _ := row["inventoried"].(*types.AttributeValueMemberBOOL)
		if inventoried == nil || !inventoried.Value {
			return &domain.Attempt{}, nil
		}
		return decodeAttempt(row), nil
	}
	if !versioned {
		return nil, nil
	}
	row, err = d.get(ctx, attemptKey(id, "V1"))
	if err != nil || len(row) == 0 {
		return nil, err
	}
	return decodeAttempt(row), nil
}

func decodeAttempt(row item) *domain.Attempt {
	attempt := &domain.Attempt{}
	firstSeen, err := time.Parse(time.RFC3339Nano, text(row, "firstSeen"))
	fingerprint, ok := row["fingerprint"].(*types.AttributeValueMemberB)
	if err == nil && ok && len(fingerprint.Value) == len(attempt.Fingerprint) {
		attempt.FirstSeen = firstSeen.UTC()
		copy(attempt.Fingerprint[:], fingerprint.Value)
		attempt.Committed = text(row, "status") == "COMMITTED"
	}
	return attempt
}

func (d *DynamoDB) put(row item) types.TransactWriteItem {
	return types.TransactWriteItem{Put: &types.Put{
		TableName: d.table, Item: row, ConditionExpression: aws.String("attribute_not_exists(PK)"),
	}}
}

// Reserve conditionally creates a pending row while checking legacy exclusion
// atomically. The reservation has no TTL and cannot be taken over by a retry.
func (d *DynamoDB) Reserve(ctx context.Context, attempt domain.Reservation) error {
	return d.reserve(ctx, attempt, "", nil)
}

func reconciliationKey(ref privacy.Ref) item {
	return key("PRIVATE_INTAKE#"+string(ref), "RECONCILIATION")
}

const pendingIntakePK = "PRIVATE_INTAKE#PENDING"

// MaxPendingIntakePage acota el trabajo y la memoria de cada consulta.
const MaxPendingIntakePage = 100

func validOpaqueRef(ref privacy.Ref) bool {
	id, err := ulid.ParseStrict(string(ref))
	return err == nil && id != (ulid.ULID{}) && id.String() == string(ref)
}

// ListPendingIntakes descubre correlaciones para la conciliación autorizada.
// Una continuación vacía termina el recorrido. Se puede continuar aunque el
// último pendiente de la página anterior ya se haya conciliado. Cada recorrido
// nuevo empieza sin cursor para incluir altas concurrentes anteriores a él.
func (d *DynamoDB) ListPendingIntakes(ctx context.Context, after privacy.Ref, limit int32) ([]privacy.Ref, privacy.Ref, error) {
	if limit < 1 || limit > MaxPendingIntakePage || (after != "" && !validOpaqueRef(after)) {
		return nil, "", privacy.Invalid
	}
	client, ok := d.client.(interface {
		Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	})
	if !ok {
		return nil, "", privacy.Unavailable
	}
	input := &dynamodb.QueryInput{
		TableName: d.table, ConsistentRead: aws.Bool(true), Limit: aws.Int32(limit),
		KeyConditionExpression:    aws.String("PK = :pk"),
		ExpressionAttributeValues: item{":pk": stringValue(pendingIntakePK)},
		ProjectionExpression:      aws.String("SK"),
	}
	if after != "" {
		input.ExclusiveStartKey = key(pendingIntakePK, string(after))
	}
	out, err := client.Query(ctx, input)
	if err != nil || out == nil {
		return nil, "", privacy.Unavailable
	}
	refs := make([]privacy.Ref, 0, len(out.Items))
	for _, row := range out.Items {
		ref := privacy.Ref(text(row, "SK"))
		if !validOpaqueRef(ref) {
			return nil, "", privacy.Unavailable
		}
		refs = append(refs, ref)
	}
	var next privacy.Ref
	if len(out.LastEvaluatedKey) != 0 {
		next = privacy.Ref(text(out.LastEvaluatedKey, "SK"))
		if text(out.LastEvaluatedKey, "PK") != pendingIntakePK || !validOpaqueRef(next) || next <= after {
			return nil, "", privacy.Unavailable
		}
	}
	return refs, next, nil
}

func (d *DynamoDB) reserve(ctx context.Context, attempt domain.Reservation, ref privacy.Ref, rows []types.TransactWriteItem) error {
	row := attemptKey(attempt.Key, "V1")
	row["fingerprint"] = &types.AttributeValueMemberB{Value: attempt.Fingerprint[:]}
	row["fence"] = stringValue(string(attempt.Fence))
	row["firstSeen"] = timestamp(attempt.FirstSeen)
	row["status"] = stringValue("PENDING")
	row["version"] = number(1)
	writes := []types.TransactWriteItem{
		{ConditionCheck: &types.ConditionCheck{
			TableName: d.table, Key: attemptKey(attempt.Key, "LEGACY"),
			ConditionExpression: aws.String("attribute_not_exists(PK)"),
		}},
		d.put(row),
	}
	if ref != "" {
		row["reconciliationRef"] = stringValue(string(ref))
		private := reconciliationKey(ref)
		private["keyID"] = &types.AttributeValueMemberB{Value: attempt.Key[:]}
		private["fingerprint"] = row["fingerprint"]
		private["fence"] = row["fence"]
		private["firstSeen"] = row["firstSeen"]
		private["status"] = row["status"]
		private["request"] = &types.AttributeValueMemberM{Value: rows[0].Put.Item}
		private["contact"] = &types.AttributeValueMemberM{Value: rows[1].Put.Item}
		private["outbox"] = &types.AttributeValueMemberM{Value: rows[2].Put.Item}
		writes = append(writes, d.put(private), d.put(key(pendingIntakePK, string(ref))))
	}
	_, err := d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		ClientRequestToken: aws.String("reserve-" + string(attempt.Fence)),
		TransactItems:      writes,
	})
	var canceled *types.TransactionCanceledException
	if errors.As(err, &canceled) {
		for _, reason := range canceled.CancellationReasons {
			if aws.ToString(reason.Code) == "ConditionalCheckFailed" {
				return privacy.Conflict
			}
		}
	}
	if err == nil {
		return nil
	}

	return d.ConfirmPending(ctx, attempt)
}

// ConfirmPending comprueba una reserva incierta con los datos del intento
// original. Puede repetirse tras una falla de lectura sin escribir ni conceder
// un fence nuevo.
func (d *DynamoDB) ConfirmPending(ctx context.Context, attempt domain.Reservation) error {
	primary := attemptKey(attempt.Key, "V1")
	pending, readErr := d.get(ctx, primary)
	if readErr != nil && ctx.Err() == nil {
		pending, readErr = d.get(ctx, primary)
	}
	version, _ := pending["version"].(*types.AttributeValueMemberN)
	fingerprint, _ := pending["fingerprint"].(*types.AttributeValueMemberB)
	if readErr != nil || text(pending, "status") != "PENDING" || version == nil || version.Value != "1" ||
		text(pending, "fence") != string(attempt.Fence) || text(pending, "firstSeen") != timestamp(attempt.FirstSeen).Value ||
		fingerprint == nil || !bytes.Equal(fingerprint.Value, attempt.Fingerprint[:]) {
		return privacy.Unavailable
	}
	return nil
}

// Commit seals a pending reservation with its original fence and version and
// atomically stores the initial case, the declared contact and the outbox event.
func (d *DynamoDB) Commit(ctx context.Context, attempt domain.Reservation, receipt domain.Receipt) error {
	rows, err := d.receiptRows(attempt, receipt)
	if err != nil {
		return err
	}
	return d.commit(ctx, attempt, receipt.ID, "", rows)
}

// Admit registra el trabajo privado junto con la reserva antes de intentar sellarla.
func (d *DynamoDB) Admit(ctx context.Context, attempt domain.Reservation, receipt domain.Receipt, correlation privacy.Correlation) error {
	ref := correlation.ID()
	if ref == "" {
		return privacy.Invalid
	}
	rows, err := d.receiptRows(attempt, receipt)
	if err != nil {
		return err
	}
	if err := d.reserve(ctx, attempt, ref, rows); err != nil {
		return err
	}
	return d.commit(ctx, attempt, receipt.ID, ref, rows)
}

// ReconcileIntake sella el trabajo durable de una correlación registrada por
// el canal interno. Debe invocarse desde un contexto autorizado de conciliación.
func (d *DynamoDB) ReconcileIntake(ctx context.Context, ref privacy.Ref) error {
	if ref == "" {
		return privacy.Invalid
	}
	row, err := d.get(ctx, reconciliationKey(ref))
	if err != nil {
		return err
	}
	if text(row, "status") == "COMMITTED" {
		return nil
	}
	snapshot := decodeAttempt(row)
	keyID, _ := row["keyID"].(*types.AttributeValueMemberB)
	attempt := domain.Reservation{Fingerprint: snapshot.Fingerprint, Fence: privacy.Ref(text(row, "fence")), FirstSeen: snapshot.FirstSeen}
	if text(row, "status") != "PENDING" || keyID == nil || len(keyID.Value) != len(attempt.Key) ||
		attempt.FirstSeen.IsZero() || attempt.Fence == "" {
		return privacy.Unavailable
	}
	copy(attempt.Key[:], keyID.Value)
	var rows []types.TransactWriteItem
	for _, name := range []string{"request", "contact", "outbox"} {
		record, _ := row[name].(*types.AttributeValueMemberM)
		if record == nil || text(record.Value, "PK") == "" || text(record.Value, "SK") == "" {
			return privacy.Unavailable
		}
		rows = append(rows, d.put(record.Value))
	}
	pk := text(rows[0].Put.Item, "PK")
	if requestRef, ok := strings.CutPrefix(pk, "REQUEST#"); ok && requestRef != "" {
		return d.commit(ctx, attempt, privacy.Ref(requestRef), ref, rows)
	}
	return privacy.Unavailable
}

func (d *DynamoDB) receiptRows(attempt domain.Reservation, receipt domain.Receipt) ([]types.TransactWriteItem, error) {
	event, err := json.Marshal(receipt.Event)
	if err != nil || receipt.ID == "" || receipt.EventID == "" || receipt.Request.Version != 1 ||
		receipt.Request.State != privacy.Received || !receipt.Request.Right.Valid() ||
		!receipt.Request.ReceivedAt.Equal(attempt.FirstSeen) {
		return nil, privacy.Invalid
	}
	pk := "REQUEST#" + string(receipt.ID)
	request := key(pk, "CASE")
	request["right"] = stringValue(string(receipt.Request.Right))
	request["state"] = stringValue(string(receipt.Request.State))
	request["version"] = number(receipt.Request.Version)
	request["receivedAt"] = timestamp(receipt.Request.ReceivedAt)
	request["updatedAt"] = timestamp(receipt.Request.ReceivedAt)
	request["deadlineEscalation"] = &types.AttributeValueMemberBOOL{Value: receipt.Deadline.Escalate}
	if !receipt.Deadline.Escalate {
		request["deadlinePolicyVersion"] = number(receipt.Deadline.PolicyVersion)
		request["dueAt"] = timestamp(receipt.Deadline.DueAt)
		request["alertAt"] = timestamp(receipt.Deadline.AlertAt)
	}

	contact := key("CONTACT#"+string(receipt.ID), "DECLARED")
	contact["channel"] = stringValue(receipt.ContactChannel)
	contact["value"] = stringValue(receipt.ContactValue)
	outbox := key(privacyOutboxPK, string(receipt.EventID))
	outbox["event"] = stringValue(string(event))
	if !validRequestAuditEvent(outbox, receipt.ID, 1, receipt.EventID) {
		return nil, privacy.Invalid
	}

	return []types.TransactWriteItem{d.put(request), d.put(contact), d.put(outbox)}, nil
}

func (d *DynamoDB) commit(ctx context.Context, attempt domain.Reservation, requestRef, ref privacy.Ref, rows []types.TransactWriteItem) error {
	outbox := rows[2].Put.Item
	eventID := privacy.Ref(text(outbox, "SK"))
	if !validRequestAuditEvent(outbox, requestRef, 1, eventID) {
		return privacy.Unavailable
	}
	condition := "#status = :pending AND #version = :previous AND fence = :fence AND fingerprint = :fingerprint AND firstSeen = :firstSeen"
	values := item{
		":pending": stringValue("PENDING"), ":committed": stringValue("COMMITTED"),
		":previous": number(1), ":next": number(2),
		":fence": stringValue(string(attempt.Fence)), ":request": stringValue(string(requestRef)),
		":fingerprint": &types.AttributeValueMemberB{Value: attempt.Fingerprint[:]},
		":firstSeen":   timestamp(attempt.FirstSeen),
	}
	if ref == "" {
		condition += " AND attribute_not_exists(reconciliationRef)"
	} else {
		condition += " AND reconciliationRef = :ref"
		values[":ref"] = stringValue(string(ref))
	}
	writes := []types.TransactWriteItem{{Update: &types.Update{
		TableName: d.table, Key: attemptKey(attempt.Key, "V1"),
		ConditionExpression:       aws.String(condition),
		UpdateExpression:          aws.String("SET #status = :committed, #version = :next, requestRef = :request"),
		ExpressionAttributeNames:  map[string]string{"#status": "status", "#version": "version"},
		ExpressionAttributeValues: values,
	}}}
	writes = append(writes, rows...)
	if ref != "" {
		writes = append(writes, types.TransactWriteItem{Update: &types.Update{
			TableName: d.table, Key: reconciliationKey(ref),
			ConditionExpression:      aws.String("#status = :pending AND fence = :fence"),
			UpdateExpression:         aws.String("SET #status = :committed REMOVE #request, #contact, #outbox"),
			ExpressionAttributeNames: map[string]string{"#status": "status", "#request": "request", "#contact": "contact", "#outbox": "outbox"},
			ExpressionAttributeValues: item{
				":pending": stringValue("PENDING"), ":committed": stringValue("COMMITTED"), ":fence": values[":fence"],
			},
		}}, types.TransactWriteItem{Delete: &types.Delete{
			// Los pendientes anteriores al índice también se pueden conciliar por referencia.
			TableName: d.table, Key: key(pendingIntakePK, string(ref)),
		}})
	}
	writes = append(writes, d.put(requestAuditRow(requestRef, 1, eventID)))
	_, err := d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		ClientRequestToken: aws.String(string(attempt.Fence)),
		TransactItems:      writes,
	})
	if err != nil {
		// A lost response is recoverable only from the result sealed by this
		// transaction. A pending row or another fence proves nothing.
		row, readErr := d.get(ctx, attemptKey(attempt.Key, "V1"))
		result := decodeAttempt(row)
		version, _ := row["version"].(*types.AttributeValueMemberN)
		if readErr != nil || version == nil || version.Value != "2" ||
			text(row, "fence") != string(attempt.Fence) || text(row, "requestRef") != string(requestRef) ||
			text(row, "reconciliationRef") != string(ref) ||
			!result.Committed || result.Fingerprint != attempt.Fingerprint || !result.FirstSeen.Equal(attempt.FirstSeen) {
			return privacy.Unavailable
		}
	}
	return nil
}
