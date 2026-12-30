package persistence

import (
	"context"
	"errors"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

// RevokeAckDeliveryAuthority registra una revocación previamente autorizada
// por el llamador interno. La versión y la identidad de la revocación deben
// proceder de esa decisión, y la operación no se expone por HTTP.
func (d *DynamoDB) RevokeAckDeliveryAuthority(ctx context.Context, request, deliveryID privacy.Ref, version uint64, revocation privacy.Ref) error {
	if !validOpaqueRef(request) || !validOpaqueRef(deliveryID) || !validOpaqueRef(revocation) || version == 0 || version == ^uint64(0) {
		return privacy.Malformed
	}
	pk := "REQUEST#" + string(request)
	reader := deliveryGuardReader{store: d}
	var delivery privateDelivery
	if err := reader.read(ctx, key(pk, "DELIVERY#"+string(deliveryID)), &delivery); err != nil {
		return ackPostDenial(err, privacy.NotFound)
	}
	if delivery.RequestID != request || delivery.DeliveryID != deliveryID || delivery.AuthorityVersion != version {
		return privacy.Conflict
	}
	primary := ackAuthorityKey(pk, deliveryIdentity{DeliveryID: deliveryID, Recipient: delivery.Recipient}, delivery)
	for range 3 {
		row, err := d.get(ctx, primary)
		if err != nil {
			return privacy.Unavailable
		}
		status := text(row, "ackRevocation")
		if text(row, "ackRevocationID") == string(revocation) &&
			(status == "REVOCATION_REQUESTED" || status == "REVOKED") {
			return nil
		}
		payload, err := revokedAckAuthority(text(row, "payload"), delivery, version)
		if err != nil {
			return err
		}
		status = "REVOKED"
		if row["ackSendSlot"] != nil {
			status = "REVOCATION_REQUESTED"
		}
		guard := d.ackHeaderGuard(primary, row).ConditionCheck
		guard.ExpressionAttributeValues[":next"] = stringValue(payload)
		guard.ExpressionAttributeValues[":status"] = stringValue(status)
		guard.ExpressionAttributeValues[":id"] = stringValue(string(revocation))
		update := types.TransactWriteItem{Update: &types.Update{
			TableName: d.table, Key: primary, ConditionExpression: guard.ConditionExpression,
			ExpressionAttributeNames: guard.ExpressionAttributeNames, ExpressionAttributeValues: guard.ExpressionAttributeValues,
			UpdateExpression: aws.String("SET #field = :next, ackRevocation = :status, ackRevocationID = :id"),
		}}
		err = d.ackWrite(ctx, append(reader.guards[:len(reader.guards):len(reader.guards)], update))
		if err == nil {
			return nil
		}
		if !errors.Is(err, errAckPostCondition) && !errors.Is(err, errAckWriteConflict) {
			// Una respuesta perdida solo se confirma por el registro exacto.
			current, readErr := d.get(ctx, primary)
			if readErr == nil && text(current, "payload") == payload && text(current, "ackRevocationID") == string(revocation) {
				return nil
			}
			return privacy.Unavailable
		}
	}
	return privacy.Conflict
}

func revokedAckAuthority(raw string, delivery privateDelivery, version uint64) (string, error) {
	if delivery.Decision == domain.Unverified {
		var record neutralDeliveryAuthority
		if !decodeDeliveryPayload(raw, maxDeliveryPayload, &record) ||
			record.deliveryIdentity != (deliveryIdentity{delivery.RequestID, delivery.DeliveryID, delivery.Recipient, delivery.Generation, delivery.ResponseVersion}) ||
			record.Channel != delivery.Channel || record.Version != version || record.Revoked {
			return "", privacy.Conflict
		}
		record.Version++
		record.Revoked = true
		return ackJSON(record), nil
	}
	record, ok := decodeAuthority(raw)
	if !ok || record.Actor != delivery.Recipient || record.Scope.Subject != delivery.Subject ||
		record.Scope.Trip != delivery.Trip || record.Version != version || record.Revoked {
		return "", privacy.Conflict
	}
	record.Version++
	record.Revoked = true
	return ackJSON(record), nil
}
