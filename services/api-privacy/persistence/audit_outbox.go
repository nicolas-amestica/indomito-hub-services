package persistence

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// consumeAuditAcknowledgmentFromOutbox proyecta un acuse persistido cuyo ID
// opaco y ámbito de autorización fueron resueltos por el servidor.
func (d *DynamoDB) consumeAuditAcknowledgmentFromOutbox(ctx context.Context, scope auditScope, eventID privacy.Ref) error {
	if err := scope.authorize(privacy.AuditWrite, scope.aggregate); err != nil {
		return err
	}
	if !validOpaqueRef(eventID) {
		return privacy.Invalid
	}
	primary := key(privacyOutboxPK, string(eventID))
	row, err := d.get(ctx, primary)
	if err != nil {
		return err
	}
	if len(row) == 0 {
		return privacy.NotFound
	}
	raw := text(row, "event")
	envelope, ok := decodeAuditEnvelope([]byte(raw))
	if !ok || envelope.ID != eventID || text(row, "PK") != privacyOutboxPK || text(row, "SK") != string(eventID) {
		return privacy.Unavailable
	}

	// La clave selecciona la fila y la comparación exige el mismo sobre que
	// se validó. Una sustitución o eliminación cancela toda la proyección.
	source := &types.ConditionCheck{
		TableName: d.table, Key: primary,
		ConditionExpression:       aws.String("#event = :event"),
		ExpressionAttributeNames:  map[string]string{"#event": "event"},
		ExpressionAttributeValues: item{":event": stringValue(raw)},
	}
	return d.persistAuditAcknowledgment(ctx, scope, envelope, raw, source)
}
