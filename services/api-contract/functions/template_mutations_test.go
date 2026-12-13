package functions

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/awsddb"
	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

type revisionTransactionWriter struct{ version int }

func (w *revisionTransactionWriter) TransactWriteItems(_ context.Context, input *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if len(input.TransactItems) != 3 || input.TransactItems[0].Update == nil || input.TransactItems[1].Put == nil || input.TransactItems[2].Put == nil {
		return nil, errors.New("la reserva debe actualizar cabeza y escribir revisión y auditoría")
	}
	update := input.TransactItems[0].Update
	expected := update.ExpressionAttributeValues[":expected"].(*ddbtypes.AttributeValueMemberN).Value
	if expected != strconv.Itoa(w.version) {
		return nil, &ddbtypes.TransactionCanceledException{}
	}
	next := update.ExpressionAttributeValues[":next"].(*ddbtypes.AttributeValueMemberN).Value
	w.version, _ = strconv.Atoi(next)
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func TestReserveTemplateRevisionRejectsSecondWriterFromSameHead(t *testing.T) {
	writer := &revisionTransactionWriter{version: 3}
	app := &App{Config: Config{ProgramsTableName: "programs"}, DDBTransactions: writer}
	base := domain.TemplateRevision{ID: domain.NewID(), TemplateID: "service-contract", Type: domain.TemplateTypeServiceContract, PaymentMode: domain.PaymentModeIndividual, Status: domain.TemplateStatusDraft, Version: 4, Clauses: []domain.TemplateClause{{ID: "clause-17", Order: 17, Title: "DÉCIMO SÉPTIMO:", Content: "Pago"}}, CreatedBy: "actor", CreatedAt: "2027-01-01T00:00:00Z"}
	if err := reserveTemplateRevision(context.Background(), app, base, 3, "actor", time.Now()); err != nil {
		t.Fatalf("primera reserva: %v", err)
	}
	base.ID = domain.NewID()
	if err := reserveTemplateRevision(context.Background(), app, base, 3, "actor", time.Now()); err == nil {
		t.Fatal("el segundo escritor con headVersion obsoleto debía entrar en conflicto")
	}
}

type migrationDB struct {
	awsddb.Client
	item map[string]ddbtypes.AttributeValue
	err  error
}

func (d migrationDB) GetItem(_ context.Context, _ *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{Item: d.item}, d.err
}

func TestMigrationIgnoresOnlyConflictThatProvesHeadExists(t *testing.T) {
	conditional := "ConditionalCheckFailed"
	writeErr := &ddbtypes.TransactionCanceledException{CancellationReasons: []ddbtypes.CancellationReason{{Code: &conditional}}}
	tests := []struct {
		name    string
		db      migrationDB
		wantErr bool
	}{
		{name: "existing head is idempotent", db: migrationDB{item: map[string]ddbtypes.AttributeValue{"pk": &ddbtypes.AttributeValueMemberS{Value: "existing"}}}},
		{name: "missing head propagates write failure", db: migrationDB{}, wantErr: true},
		{name: "read failure propagates", db: migrationDB{err: errors.New("timeout")}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := &App{Config: Config{ProgramsTableName: "programs"}, DDB: tt.db}
			err := ignoreMigrationConflictOnlyWhenHeadExists(context.Background(), app, "service-contract", domain.PaymentModeIndividual, writeErr)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
	app := &App{Config: Config{ProgramsTableName: "programs"}, DDB: migrationDB{item: map[string]ddbtypes.AttributeValue{"pk": &ddbtypes.AttributeValueMemberS{Value: "existing"}}}}
	if err := ignoreMigrationConflictOnlyWhenHeadExists(context.Background(), app, "service-contract", domain.PaymentModeIndividual, errors.New("throughput exceeded")); err == nil {
		t.Fatal("un error operativo no debe ignorarse aunque la cabeza exista")
	}
}
