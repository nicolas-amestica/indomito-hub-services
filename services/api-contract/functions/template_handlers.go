package functions

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"go.uber.org/zap"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/lambdautil"
	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const defaultServiceContractTemplateID = "service-contract"

// TemplateRevisionRequest reemplaza el contenido completo de una revisión.
type TemplateRevisionRequest struct {
	TemplateID  string                  `json:"templateId"`
	PaymentMode domain.PaymentMode      `json:"paymentMode"`
	Preamble    string                  `json:"preamble"`
	Clauses     []domain.TemplateClause `json:"clauses"`
	HeadVersion int                     `json:"headVersion"`
}

var RegisterCreateTemplate = register(CreateTemplateRoute, HandleCreateTemplate)
var RegisterListTemplates = register(ListTemplatesRoute, HandleListTemplates)
var RegisterGetTemplate = register(GetTemplateRoute, HandleGetTemplate)
var RegisterUpdateTemplate = register(UpdateTemplateRoute, HandleUpdateTemplate)
var RegisterDeleteTemplate = register(DeleteTemplateRoute, HandleDeleteTemplate)
var RegisterApproveTemplate = register(ApproveTemplateRoute, HandleApproveTemplate)
var RegisterTemplateVariables = register(TemplateVariablesRoute, HandleTemplateVariables)
var RegisterPreviewTemplate = register(PreviewTemplateRoute, HandlePreviewTemplate)
var RegisterMigrateTemplates = register(MigrateTemplatesRoute, HandleMigrateTemplates)

// HandleTemplateVariables entrega el catálogo versionado permitido por validación.
func HandleTemplateVariables(_ context.Context, _ events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	version, variables := domain.TemplateVariables()
	return lambdautil.SuccessResponse(http.StatusOK, map[string]any{"version": version, "variables": variables})
}

// HandleCreateTemplate crea una revisión completa en borrador.
func HandleCreateTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	return createTemplate(ctx, req, app)
}

func createTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest, app *App) (events.APIGatewayV2HTTPResponse, error) {
	var body TemplateRevisionRequest
	if err := lambdautil.BindJSON(req, &body); err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	createdBy, err := lambdautil.UserIDFromContext(req)
	if err != nil {
		return errorResponse(http.StatusUnauthorized, "No se pudo identificar al usuario."), nil
	}
	if body.TemplateID == "" {
		body.TemplateID = defaultServiceContractTemplateID
	}
	revision, err := domain.NewTemplateRevisionWithPreamble(body.TemplateID, body.PaymentMode, body.Preamble, body.Clauses, createdBy, time.Now())
	if err != nil {
		return errorResponse(http.StatusBadRequest, err.Error()), nil
	}
	if err := createTemplateRevision(ctx, app, revision, createdBy, domain.TemplateAuditCreate, time.Now()); err != nil {
		return errorResponse(http.StatusConflict, "La revisión ya existe o no pudo guardarse."), nil
	}
	return lambdautil.SuccessResponse(http.StatusCreated, revision)
}

// HandleListTemplates lista revisiones por partición conocida, sin Scan.
func HandleListTemplates(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	return listTemplates(ctx, req, app)
}

func listTemplates(ctx context.Context, req events.APIGatewayV2HTTPRequest, app *App) (events.APIGatewayV2HTTPResponse, error) {
	templateID := strings.TrimSpace(req.QueryStringParameters["templateId"])
	if templateID == "" {
		templateID = defaultServiceContractTemplateID
	}
	out, err := app.DDB.Query(ctx, &dynamodb.QueryInput{TableName: aws.String(app.Config.ProgramsTableName), KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :sk)"), ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":pk": &ddbtypes.AttributeValueMemberS{Value: domain.TemplatePK(templateID)}, ":sk": &ddbtypes.AttributeValueMemberS{Value: "REVISION#"}}, ScanIndexForward: aws.Bool(false)})
	if err != nil {
		return errorResponse(500, "No se pudieron listar las revisiones."), nil
	}
	revisions := make([]domain.TemplateRevision, 0, len(out.Items))
	for _, raw := range out.Items {
		var item domain.TemplateRevisionItem
		if attributevalue.UnmarshalMap(raw, &item) == nil {
			revisions = append(revisions, item.TemplateRevision)
		}
	}
	return lambdautil.SuccessResponse(http.StatusOK, revisions)
}

// HandleGetTemplate obtiene una revisión por clave completa.
func HandleGetTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	return getTemplate(ctx, req, app)
}

func getTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest, app *App) (events.APIGatewayV2HTTPResponse, error) {
	revision, code, err := getTemplateRevision(ctx, app, req.PathParameters[TemplateIDParam], req.PathParameters[RevisionIDParam])
	if err != nil {
		return errorResponse(code, err.Error()), nil
	}
	return lambdautil.SuccessResponse(http.StatusOK, revision)
}

// HandleUpdateTemplate crea una nueva revisión completa usando concurrencia optimista de la cabeza.
func HandleUpdateTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	return updateTemplate(ctx, req, app)
}

func updateTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest, app *App) (events.APIGatewayV2HTTPResponse, error) {
	var body TemplateRevisionRequest
	if err := lambdautil.BindJSON(req, &body); err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	body.TemplateID = req.PathParameters[TemplateIDParam]
	createdBy, err := lambdautil.UserIDFromContext(req)
	if err != nil {
		return errorResponse(http.StatusUnauthorized, "No se pudo identificar al usuario."), nil
	}
	head, code, err := getTemplateHead(ctx, app, body.TemplateID, body.PaymentMode)
	if err != nil {
		return errorResponse(code, err.Error()), nil
	}
	if body.HeadVersion != head.Version {
		return errorResponse(http.StatusConflict, "La plantilla fue modificada por otro usuario."), nil
	}
	revision, err := domain.NewTemplateRevisionWithPreamble(body.TemplateID, body.PaymentMode, body.Preamble, body.Clauses, createdBy, time.Now())
	if err != nil {
		return errorResponse(http.StatusBadRequest, err.Error()), nil
	}
	revision.Version = head.Version + 1
	if err := reserveTemplateRevision(ctx, app, revision, body.HeadVersion, createdBy, time.Now()); err != nil {
		return errorResponse(http.StatusConflict, "La plantilla fue modificada por otro usuario."), nil
	}
	return lambdautil.SuccessResponse(http.StatusCreated, revision)
}

// HandleApproveTemplate aprueba una revisión y mueve la cabeza en una transacción condicional.
func HandleApproveTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	return approveTemplate(ctx, req, app)
}

func approveTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest, app *App) (events.APIGatewayV2HTTPResponse, error) {
	templateID, revisionID := req.PathParameters[TemplateIDParam], req.PathParameters[RevisionIDParam]
	revision, code, err := getTemplateRevision(ctx, app, templateID, revisionID)
	if err != nil {
		return errorResponse(code, err.Error()), nil
	}
	if revision.Status != domain.TemplateStatusDraft {
		return errorResponse(http.StatusConflict, "Solo una revisión borrador puede aprobarse."), nil
	}
	approvedBy, err := lambdautil.UserIDFromContext(req)
	if err != nil {
		return errorResponse(http.StatusUnauthorized, "No se pudo identificar al usuario."), nil
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	revision.Status, revision.ApprovedBy, revision.ApprovedAt = domain.TemplateStatusApproved, approvedBy, stamp
	revisionRaw, err := marshalTemplateRevision(revision)
	if err != nil {
		return errorResponse(500, err.Error()), nil
	}
	head := domain.TemplateHead{TemplateID: templateID, Type: domain.TemplateTypeServiceContract, PaymentMode: revision.PaymentMode, RevisionID: revision.ID, Version: revision.Version, UpdatedAt: stamp}
	headRaw, err := attributevalue.MarshalMap(domain.TemplateHeadItem{PK: domain.TemplatePK(templateID), SK: domain.TemplateHeadSK(revision.PaymentMode), Entity: "SERVICE_CONTRACT_TEMPLATE_HEAD", TemplateHead: head})
	if err != nil {
		return errorResponse(500, err.Error()), nil
	}
	audit, err := auditWrite(templateID, revision, approvedBy, domain.TemplateAuditApprove, time.Now(), app.Config.ProgramsTableName)
	if err != nil {
		return errorResponse(500, err.Error()), nil
	}
	_, err = app.DDBTransactions.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []ddbtypes.TransactWriteItem{
		{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: revisionRaw, ConditionExpression: aws.String("#status = :draft AND version = :version"), ExpressionAttributeNames: map[string]string{"#status": "status"}, ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":draft": &ddbtypes.AttributeValueMemberS{Value: string(domain.TemplateStatusDraft)}, ":version": &ddbtypes.AttributeValueMemberN{Value: strconv.Itoa(revision.Version)}}}},
		{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: headRaw, ConditionExpression: aws.String("version = :version"), ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":version": &ddbtypes.AttributeValueMemberN{Value: strconv.Itoa(revision.Version)}}}},
		audit,
	}})
	if err != nil {
		return errorResponse(http.StatusConflict, "La revisión cambió y no pudo aprobarse."), nil
	}
	return lambdautil.SuccessResponse(http.StatusOK, revision)
}

// HandleDeleteTemplate elimina solo borradores que no son cabeza ni están fijados a contratos.
func HandleDeleteTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	return deleteTemplate(ctx, req, app)
}

func deleteTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest, app *App) (events.APIGatewayV2HTTPResponse, error) {
	templateID, revisionID := req.PathParameters[TemplateIDParam], req.PathParameters[RevisionIDParam]
	revision, code, err := getTemplateRevision(ctx, app, templateID, revisionID)
	if err != nil {
		return errorResponse(code, err.Error()), nil
	}
	if revision.Status != domain.TemplateStatusDraft {
		return errorResponse(http.StatusConflict, "Una revisión aprobada no puede eliminarse."), nil
	}
	ref, err := app.DDB.Query(ctx, &dynamodb.QueryInput{TableName: aws.String(app.Config.ProgramsTableName), KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :sk)"), ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":pk": &ddbtypes.AttributeValueMemberS{Value: domain.TemplatePK(templateID)}, ":sk": &ddbtypes.AttributeValueMemberS{Value: "REFERENCE#" + revisionID + "#"}}, Limit: aws.Int32(1), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return errorResponse(500, "No se pudo comprobar el uso de la revisión."), nil
	}
	if len(ref.Items) > 0 {
		return errorResponse(http.StatusConflict, "La revisión está fijada a un contrato y no puede eliminarse."), nil
	}
	deletedBy, err := lambdautil.UserIDFromContext(req)
	if err != nil {
		return errorResponse(http.StatusUnauthorized, "No se pudo identificar al usuario."), nil
	}
	audit, err := auditWrite(templateID, revision, deletedBy, domain.TemplateAuditDelete, time.Now(), app.Config.ProgramsTableName)
	if err != nil {
		return errorResponse(500, err.Error()), nil
	}
	_, err = app.DDBTransactions.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []ddbtypes.TransactWriteItem{
		{Delete: &ddbtypes.Delete{TableName: aws.String(app.Config.ProgramsTableName), Key: templateRevisionKey(templateID, revisionID), ConditionExpression: aws.String("#status = :draft"), ExpressionAttributeNames: map[string]string{"#status": "status"}, ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":draft": &ddbtypes.AttributeValueMemberS{Value: string(domain.TemplateStatusDraft)}}}},
		audit,
	}})
	if err != nil {
		return errorResponse(http.StatusConflict, "La revisión cambió y no pudo eliminarse."), nil
	}
	return events.APIGatewayV2HTTPResponse{StatusCode: http.StatusNoContent}, nil
}

// HandleMigrateTemplates inicializa plantillas desde buildClauses sin reemplazar revisiones existentes.
func HandleMigrateTemplates(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	createdBy, err := lambdautil.UserIDFromContext(req)
	if err != nil {
		return errorResponse(http.StatusUnauthorized, "No se pudo identificar al usuario."), nil
	}
	created := make([]domain.PaymentMode, 0, 3)
	for _, mode := range []domain.PaymentMode{domain.PaymentModeIndividual, domain.PaymentModeGroup, domain.PaymentModeManual} {
		head, _, readErr := getTemplateHead(ctx, app, defaultServiceContractTemplateID, mode)
		if readErr == nil && head.RevisionID != "" {
			continue
		}
		clauses, preamble := seedTemplate(mode)
		revision, buildErr := domain.NewTemplateRevisionWithPreamble(defaultServiceContractTemplateID, mode, preamble, clauses, createdBy, time.Now())
		if buildErr != nil {
			return errorResponse(500, buildErr.Error()), nil
		}
		revision.Status, revision.ApprovedBy, revision.ApprovedAt = domain.TemplateStatusApproved, createdBy, revision.CreatedAt
		raw, marshalErr := marshalTemplateRevision(revision)
		if marshalErr != nil {
			return errorResponse(500, marshalErr.Error()), nil
		}
		headRaw, marshalErr := attributevalue.MarshalMap(domain.TemplateHeadItem{PK: domain.TemplatePK(defaultServiceContractTemplateID), SK: domain.TemplateHeadSK(mode), Entity: "SERVICE_CONTRACT_TEMPLATE_HEAD", TemplateHead: domain.TemplateHead{TemplateID: defaultServiceContractTemplateID, Type: domain.TemplateTypeServiceContract, PaymentMode: mode, RevisionID: revision.ID, Version: revision.Version, UpdatedAt: revision.CreatedAt}})
		if marshalErr != nil {
			return errorResponse(500, marshalErr.Error()), nil
		}
		audit, auditErr := auditWrite(defaultServiceContractTemplateID, revision, createdBy, domain.TemplateAuditMigrate, time.Now(), app.Config.ProgramsTableName)
		if auditErr != nil {
			return errorResponse(500, auditErr.Error()), nil
		}
		_, writeErr := app.DDBTransactions.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []ddbtypes.TransactWriteItem{{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: raw, ConditionExpression: aws.String("attribute_not_exists(pk)")}}, {Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: headRaw, ConditionExpression: aws.String("attribute_not_exists(pk)")}}, audit}})
		if writeErr != nil {
			if migrationErr := ignoreMigrationConflictOnlyWhenHeadExists(ctx, app, defaultServiceContractTemplateID, mode, writeErr); migrationErr != nil {
				app.Logger(req.RequestContext.RequestID).Error("template migration write failed", zap.String("paymentMode", string(mode)), zap.NamedError("writeError", writeErr), zap.NamedError("migrationError", migrationErr))
				return errorResponse(500, "No se pudo migrar la plantilla "+string(mode)+"."), nil
			}
			continue
		}
		created = append(created, mode)
	}
	return lambdautil.SuccessResponse(http.StatusOK, map[string]any{"created": created})
}

func putTemplateRevision(ctx context.Context, app *App, revision domain.TemplateRevision) error {
	raw, err := marshalTemplateRevision(revision)
	if err != nil {
		return err
	}
	_, err = app.DDB.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(app.Config.ProgramsTableName), Item: raw, ConditionExpression: aws.String("attribute_not_exists(pk)")})
	return err
}
func marshalTemplateRevision(revision domain.TemplateRevision) (map[string]ddbtypes.AttributeValue, error) {
	return attributevalue.MarshalMap(domain.TemplateRevisionItem{PK: domain.TemplatePK(revision.TemplateID), SK: domain.TemplateRevisionSK(revision.ID), Entity: "SERVICE_CONTRACT_TEMPLATE_REVISION", TemplateRevision: revision})
}
func templateRevisionKey(templateID, revisionID string) map[string]ddbtypes.AttributeValue {
	return map[string]ddbtypes.AttributeValue{"pk": &ddbtypes.AttributeValueMemberS{Value: domain.TemplatePK(templateID)}, "sk": &ddbtypes.AttributeValueMemberS{Value: domain.TemplateRevisionSK(revisionID)}}
}
func templateReferenceKey(templateID, revisionID string) map[string]ddbtypes.AttributeValue {
	return map[string]ddbtypes.AttributeValue{"pk": &ddbtypes.AttributeValueMemberS{Value: domain.TemplatePK(templateID)}, "sk": &ddbtypes.AttributeValueMemberS{Value: "REFERENCE#" + revisionID}}
}
func getTemplateRevision(ctx context.Context, app *App, templateID, revisionID string) (domain.TemplateRevision, int, error) {
	out, err := app.DDB.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(app.Config.ProgramsTableName), Key: templateRevisionKey(templateID, revisionID), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return domain.TemplateRevision{}, 500, fmt.Errorf("no se pudo obtener la revisión")
	}
	if len(out.Item) == 0 {
		return domain.TemplateRevision{}, 404, fmt.Errorf("revisión no encontrada")
	}
	var item domain.TemplateRevisionItem
	if err := attributevalue.UnmarshalMap(out.Item, &item); err != nil {
		return domain.TemplateRevision{}, 500, err
	}
	return item.TemplateRevision, 200, nil
}
func getTemplateHead(ctx context.Context, app *App, templateID string, mode domain.PaymentMode) (domain.TemplateHead, int, error) {
	out, err := app.DDB.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(app.Config.ProgramsTableName), Key: map[string]ddbtypes.AttributeValue{"pk": &ddbtypes.AttributeValueMemberS{Value: domain.TemplatePK(templateID)}, "sk": &ddbtypes.AttributeValueMemberS{Value: domain.TemplateHeadSK(mode)}}, ConsistentRead: aws.Bool(true)})
	if err != nil {
		return domain.TemplateHead{}, 500, fmt.Errorf("no se pudo obtener la plantilla vigente")
	}
	if len(out.Item) == 0 {
		return domain.TemplateHead{}, 404, fmt.Errorf("plantilla vigente no encontrada")
	}
	var item domain.TemplateHeadItem
	if err := attributevalue.UnmarshalMap(out.Item, &item); err != nil {
		return domain.TemplateHead{}, 500, err
	}
	return item.TemplateHead, 200, nil
}

func templateHeadExists(ctx context.Context, app *App, templateID string, mode domain.PaymentMode) (bool, error) {
	out, err := app.DDB.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(app.Config.ProgramsTableName), Key: templateHeadKey(templateID, mode), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return false, fmt.Errorf("comprobar existencia de plantilla migrada: %w", err)
	}
	return len(out.Item) > 0, nil
}

// TemplatePreviewRequest permite previsualizar una revisión con datos válidos o un contrato existente.
type TemplatePreviewRequest struct {
	ContractID string          `json:"contractId,omitempty"`
	Content    *domain.Content `json:"content,omitempty"`
}

// HandlePreviewTemplate genera un PDF borrador sin publicar ni modificar la revisión o su cabeza.
func HandlePreviewTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	return previewTemplate(ctx, req, app)
}

func previewTemplate(ctx context.Context, req events.APIGatewayV2HTTPRequest, app *App) (events.APIGatewayV2HTTPResponse, error) {
	var body TemplatePreviewRequest
	if err := lambdautil.BindJSON(req, &body); err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	revision, code, err := getTemplateRevision(ctx, app, req.PathParameters[TemplateIDParam], req.PathParameters[RevisionIDParam])
	if err != nil {
		return errorResponse(code, err.Error()), nil
	}
	var content domain.Content
	switch {
	case body.Content != nil:
		content = *body.Content
		domain.UseCurrentTerms(&content)
		content.PaymentPortal = nil
		domain.NormalizePayments(&content)
		if err := domain.NormalizeDates(&content, nil); err != nil {
			return errorResponse(http.StatusBadRequest, err.Error()), nil
		}
		if err := domain.ValidateContent(content); err != nil {
			return errorResponse(http.StatusBadRequest, err.Error()), nil
		}
	case strings.TrimSpace(body.ContractID) != "":
		item, itemCode, itemErr := getItem(ctx, app, body.ContractID)
		if itemErr != nil {
			return errorResponse(itemCode, itemErr.Error()), nil
		}
		content = item.Content
	default:
		return errorResponse(http.StatusBadRequest, "Debe enviar content válido o contractId."), nil
	}
	pdf, err := ComposePDFRevision(content, revision, true)
	if err != nil {
		return errorResponse(http.StatusBadRequest, err.Error()), nil
	}
	return events.APIGatewayV2HTTPResponse{StatusCode: http.StatusOK, Headers: map[string]string{"content-type": "application/pdf", "content-disposition": "inline; filename=plantilla-contrato-borrador.pdf", "cache-control": "no-store"}, Body: base64.StdEncoding.EncodeToString(pdf), IsBase64Encoded: true}, nil
}

func ignoreMigrationConflictOnlyWhenHeadExists(ctx context.Context, app *App, templateID string, mode domain.PaymentMode, writeErr error) error {
	var canceled *ddbtypes.TransactionCanceledException
	if !errors.As(writeErr, &canceled) || !hasOnlyConditionalCancellation(canceled.CancellationReasons) {
		return fmt.Errorf("migrar plantilla: %w", writeErr)
	}
	exists, err := templateHeadExists(ctx, app, templateID, mode)
	if err != nil {
		return fmt.Errorf("verificar conflicto de migracion: %w", err)
	}
	if !exists {
		return fmt.Errorf("migrar plantilla: %w", writeErr)
	}
	return nil
}

func hasOnlyConditionalCancellation(reasons []ddbtypes.CancellationReason) bool {
	found := false
	for _, reason := range reasons {
		if reason.Code == nil || *reason.Code == "None" {
			continue
		}
		if *reason.Code != "ConditionalCheckFailed" {
			return false
		}
		found = true
	}
	return found
}
