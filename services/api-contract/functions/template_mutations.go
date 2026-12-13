package functions

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func auditWrite(templateID string, revision domain.TemplateRevision, actor string, operation domain.TemplateAuditOperation, now time.Time, tableName string) (ddbtypes.TransactWriteItem, error) {
	stamp := now.UTC().Format(time.RFC3339Nano)
	eventID := domain.NewID()
	raw, err := attributevalue.MarshalMap(domain.TemplateAuditItem{
		PK: domain.TemplatePK(templateID), SK: domain.TemplateAuditSK(stamp, eventID), Entity: "SERVICE_CONTRACT_TEMPLATE_AUDIT",
		TemplateAuditEvent: domain.TemplateAuditEvent{ID: eventID, TemplateID: templateID, RevisionID: revision.ID, PaymentMode: revision.PaymentMode, Version: revision.Version, Operation: operation, Actor: actor, OccurredAt: stamp},
	})
	if err != nil {
		return ddbtypes.TransactWriteItem{}, fmt.Errorf("serializar auditoria de plantilla: %w", err)
	}
	return ddbtypes.TransactWriteItem{Put: &ddbtypes.Put{TableName: aws.String(tableName), Item: raw, ConditionExpression: aws.String("attribute_not_exists(pk)")}}, nil
}

func createTemplateRevision(ctx context.Context, app *App, revision domain.TemplateRevision, actor string, operation domain.TemplateAuditOperation, now time.Time) error {
	revisionRaw, err := marshalTemplateRevision(revision)
	if err != nil {
		return err
	}
	audit, err := auditWrite(revision.TemplateID, revision, actor, operation, now, app.Config.ProgramsTableName)
	if err != nil {
		return err
	}
	headRaw, err := attributevalue.MarshalMap(domain.TemplateHeadItem{PK: domain.TemplatePK(revision.TemplateID), SK: domain.TemplateHeadSK(revision.PaymentMode), Entity: "SERVICE_CONTRACT_TEMPLATE_HEAD", TemplateHead: domain.TemplateHead{TemplateID: revision.TemplateID, Type: revision.Type, PaymentMode: revision.PaymentMode, Version: revision.Version, UpdatedAt: now.UTC().Format(time.RFC3339Nano)}})
	if err != nil {
		return fmt.Errorf("serializar cabeza de plantilla: %w", err)
	}
	_, err = app.DDBTransactions.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []ddbtypes.TransactWriteItem{
		{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: revisionRaw, ConditionExpression: aws.String("attribute_not_exists(pk)")}},
		{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: headRaw, ConditionExpression: aws.String("attribute_not_exists(pk)")}},
		audit,
	}})
	return err
}

func reserveTemplateRevision(ctx context.Context, app *App, revision domain.TemplateRevision, expectedVersion int, actor string, now time.Time) error {
	revisionRaw, err := marshalTemplateRevision(revision)
	if err != nil {
		return err
	}
	audit, err := auditWrite(revision.TemplateID, revision, actor, domain.TemplateAuditUpdate, now, app.Config.ProgramsTableName)
	if err != nil {
		return err
	}
	_, err = app.DDBTransactions.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []ddbtypes.TransactWriteItem{
		{Update: &ddbtypes.Update{TableName: aws.String(app.Config.ProgramsTableName), Key: templateHeadKey(revision.TemplateID, revision.PaymentMode), UpdateExpression: aws.String("SET version = :next, updatedAt = :updated"), ConditionExpression: aws.String("version = :expected"), ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":next": &ddbtypes.AttributeValueMemberN{Value: strconv.Itoa(revision.Version)}, ":expected": &ddbtypes.AttributeValueMemberN{Value: strconv.Itoa(expectedVersion)}, ":updated": &ddbtypes.AttributeValueMemberS{Value: now.UTC().Format(time.RFC3339Nano)}}}},
		{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: revisionRaw, ConditionExpression: aws.String("attribute_not_exists(pk)")}},
		audit,
	}})
	return err
}

func templateHeadKey(templateID string, mode domain.PaymentMode) map[string]ddbtypes.AttributeValue {
	return map[string]ddbtypes.AttributeValue{"pk": &ddbtypes.AttributeValueMemberS{Value: domain.TemplatePK(templateID)}, "sk": &ddbtypes.AttributeValueMemberS{Value: domain.TemplateHeadSK(mode)}}
}
