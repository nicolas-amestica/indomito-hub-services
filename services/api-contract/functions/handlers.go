package functions

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/lambdautil"
	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/labstack/echo/v4"
	"go.uber.org/zap"
)

const pdfGeneratorVersion = "contract-pdf-go-v3"

type CreateRequest struct {
	ProgramID          string                   `json:"programId"`
	ProgramReference   *domain.ProgramReference `json:"programReference"`
	Period             string                   `json:"period"`
	TemplateID         string                   `json:"templateId,omitempty"`
	TemplateRevisionID string                   `json:"templateRevisionId,omitempty"`
	Content            domain.Content           `json:"content"`
}
type UpdateRequest struct {
	ProgramID        string                   `json:"programId"`
	ProgramReference *domain.ProgramReference `json:"programReference"`
	Period           string                   `json:"period"`
	Status           domain.Status            `json:"status"`
	Content          domain.Content           `json:"content"`
	Version          int                      `json:"version"`
}
type PDFRequest struct {
	Content            domain.Content `json:"content"`
	TemplateID         string         `json:"templateId,omitempty"`
	TemplateRevisionID string         `json:"templateRevisionId,omitempty"`
	Preview            bool           `json:"preview"`
}

func register(route Route, handler func(context.Context, events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error)) RegisterFunc {
	return func(e *echo.Echo, _ *App, _ *zap.Logger) { route.Register(e, lambdautil.EchoAdapter(handler)) }
}

var RegisterCreate = register(CreateRoute, HandleCreate)
var RegisterList = register(ListRoute, HandleList)
var RegisterGet = register(GetRoute, HandleGet)
var RegisterUpdate = register(UpdateRoute, HandleUpdate)
var RegisterPDF = register(PDFRoute, HandlePDF)
var RegisterApprovedPDF = register(ApprovedPDFRoute, HandleApprovedPDF)
var RegisterConfiguration = register(ConfigurationRoute, HandleConfiguration)
var RegisterCreateAmendment = register(CreateAmendmentRoute, HandleCreateAmendment)
var RegisterListAmendments = register(ListAmendmentsRoute, HandleListAmendments)
var RegisterApproveAmendment = register(ApproveAmendmentRoute, HandleApproveAmendment)
var RegisterApprovedAmendmentPDF = register(ApprovedAmendmentPDFRoute, HandleApprovedAmendmentPDF)
var RegisterPrepareSignedDocument = register(PrepareSignedDocumentRoute, HandlePrepareSignedDocument)
var RegisterFinalizeSignedDocument = register(FinalizeSignedDocumentRoute, HandleFinalizeSignedDocument)
var RegisterListSignedDocuments = register(ListSignedDocumentsRoute, HandleListSignedDocuments)
var RegisterSignedDocumentPDF = register(SignedDocumentPDFRoute, HandleSignedDocumentPDF)
var RegisterSignedDocumentVersionPDF = register(SignedDocumentVersionPDFRoute, HandleSignedDocumentPDF)

func HandleConfiguration(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	scope := strings.ToUpper(strings.TrimSpace(req.QueryStringParameters["scope"]))
	if scope == "" {
		return errorResponse(400, "El scope es obligatorio."), nil
	}
	out, err := app.DDB.Query(ctx, &dynamodb.QueryInput{
		TableName:              aws.String(app.Config.CatalogsTableName),
		KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :sk)"),
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
			":pk": &ddbtypes.AttributeValueMemberS{Value: domain.ContractFormConfigurationPK},
			":sk": &ddbtypes.AttributeValueMemberS{Value: domain.ContractFormConfigurationSKPrefix + scope},
		},
		ScanIndexForward: aws.Bool(false),
		Limit:            aws.Int32(1),
	})
	if err != nil {
		return errorResponse(500, "No se pudo obtener la configuracion del formulario."), nil
	}
	if len(out.Items) == 0 {
		return errorResponse(404, "No existe configuracion para el scope solicitado."), nil
	}
	var item domain.ContractFormConfigurationItem
	if err := attributevalue.UnmarshalMap(out.Items[0], &item); err != nil {
		return errorResponse(500, "La configuracion del formulario no es valida."), nil
	}
	return lambdautil.SuccessResponse(200, item.Content)
}

func HandleCreate(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	return createContract(ctx, req, app)
}

func templateReference(item domain.Item) (map[string]ddbtypes.AttributeValue, error) {
	return attributevalue.MarshalMap(map[string]any{"pk": domain.TemplatePK(item.TemplateID), "sk": "REFERENCE#" + item.TemplateRevisionID + "#" + item.ID, "entity": "SERVICE_CONTRACT_TEMPLATE_REFERENCE", "contractId": item.ID, "createdAt": item.UpdatedAt})
}

func createContract(ctx context.Context, req events.APIGatewayV2HTTPRequest, app *App) (events.APIGatewayV2HTTPResponse, error) {
	var body CreateRequest
	if err := lambdautil.BindJSON(req, &body); err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	templateID := strings.TrimSpace(body.TemplateID)
	if templateID == "" {
		templateID = defaultServiceContractTemplateID
	}
	mode := body.Content.EffectivePaymentMode()
	var revision domain.TemplateRevision
	if strings.TrimSpace(body.TemplateRevisionID) == "" {
		head, code, headErr := getTemplateHead(ctx, app, templateID, mode)
		if headErr != nil {
			return errorResponse(code, "No existe una plantilla vigente para la modalidad del contrato."), nil
		}
		body.TemplateRevisionID = head.RevisionID
	}
	revision, code, err := getTemplateRevision(ctx, app, templateID, body.TemplateRevisionID)
	if err != nil {
		return errorResponse(code, err.Error()), nil
	}
	if revision.Status != domain.TemplateStatusApproved || revision.PaymentMode != mode {
		return errorResponse(http.StatusConflict, "La revisión no está aprobada o no corresponde a la modalidad."), nil
	}
	item, err := domain.NewItem(domain.NewID(), body.ProgramID, body.ProgramReference, body.Period, body.Content, time.Now())
	if err != nil {
		return errorResponse(http.StatusBadRequest, err.Error()), nil
	}
	item.TemplateID = templateID
	item.TemplateRevisionID = revision.ID
	raw, err := attributevalue.MarshalMap(item)
	if err != nil {
		return errorResponse(500, err.Error()), nil
	}
	referenceRaw, err := templateReference(item)
	if err != nil {
		return errorResponse(500, err.Error()), nil
	}
	_, err = app.DDBTransactions.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []ddbtypes.TransactWriteItem{
		{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: raw, ConditionExpression: aws.String("attribute_not_exists(pk)")}},
		{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: referenceRaw, ConditionExpression: aws.String("attribute_not_exists(pk)")}},
	}})
	if err != nil {
		return errorResponse(500, "No se pudo guardar el contrato."), nil
	}
	return lambdautil.SuccessResponse(http.StatusCreated, item.Contract)
}

func HandleGet(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	item, code, err := getItem(ctx, app, req.PathParameters[ContractIDParam])
	if err != nil {
		return errorResponse(code, err.Error()), nil
	}
	return lambdautil.SuccessResponse(200, item.Contract)
}

func HandleList(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	year := strings.TrimSpace(req.QueryStringParameters["year"])
	if len(year) != 4 {
		return errorResponse(400, "El año es obligatorio y debe usar YYYY."), nil
	}
	out, err := app.DDB.Query(ctx, &dynamodb.QueryInput{
		TableName: aws.String(app.Config.ProgramsTableName), IndexName: aws.String("gsi-periodo-documental-index"),
		KeyConditionExpression:    aws.String("gsiPeriodPk = :pk"),
		ExpressionAttributeNames:  map[string]string{"#status": "status"},
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":pk": &ddbtypes.AttributeValueMemberS{Value: domain.YearPK(year)}},
		ProjectionExpression:      aws.String("id, period, #status, createdAt, updatedAt, planName, institutionName, destination, passengerCount, signatureStatus, gsiPeriodSk"),
		ScanIndexForward:          aws.Bool(false),
	})
	if err != nil {
		return errorResponse(500, "No se pudieron listar los contratos."), nil
	}
	contracts := make([]domain.ContractSummary, 0, len(out.Items))
	for _, raw := range out.Items {
		var item domain.Item
		if attributevalue.UnmarshalMap(raw, &item) == nil {
			contracts = append(contracts, item.Summary())
		}
	}
	sort.SliceStable(contracts, func(i, j int) bool { return contracts[i].CreatedAt > contracts[j].CreatedAt })
	return lambdautil.SuccessResponse(200, contracts)
}

func HandleUpdate(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	return updateContract(ctx, req, app)
}

func updateContract(ctx context.Context, req events.APIGatewayV2HTTPRequest, app *App) (events.APIGatewayV2HTTPResponse, error) {
	id := req.PathParameters[ContractIDParam]
	current, code, err := getItem(ctx, app, id)
	if err != nil {
		return errorResponse(code, err.Error()), nil
	}
	var body UpdateRequest
	if err := lambdautil.BindJSON(req, &body); err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	domain.NormalizePayments(&body.Content)
	if err := domain.NormalizeDates(&body.Content, body.ProgramReference); err != nil {
		return errorResponse(400, err.Error()), nil
	}
	if current.Status == domain.StatusApproved {
		return errorResponse(409, "El contrato aprobado es inmutable."), nil
	}
	domain.UseCurrentTerms(&body.Content)
	if err := domain.ValidateContent(body.Content); err != nil {
		return errorResponse(400, err.Error()), nil
	}
	if current.TemplateRevisionID != "" {
		revision, code, revisionErr := getTemplateRevision(ctx, app, current.TemplateID, current.TemplateRevisionID)
		if revisionErr != nil {
			return errorResponse(code, "No se pudo cargar la revisión fijada al contrato."), nil
		}
		if revision.PaymentMode != body.Content.EffectivePaymentMode() {
			return errorResponse(http.StatusConflict, "La modalidad no coincide con la revisión fijada al contrato."), nil
		}
	}
	if body.Status == "" {
		body.Status = current.Status
	}
	if strings.TrimSpace(body.ProgramID) == "" || body.ProgramReference == nil {
		return errorResponse(400, "El programa guardado y su referencia son obligatorios."), nil
	}
	if !body.Status.Valid() || !domain.CanTransition(current.Status, body.Status) {
		return errorResponse(409, "La transicion de estado no esta permitida."), nil
	}
	previousStatus := current.Status
	statusChanged := previousStatus != body.Status
	changedBy := ""
	if statusChanged {
		changedBy, err = lambdautil.UserIDFromContext(req)
		if err != nil {
			return errorResponse(http.StatusUnauthorized, "No se pudo identificar al usuario."), nil
		}
	}
	if body.Version != current.Version {
		return errorResponse(409, "El contrato fue modificado por otro usuario. Recargue antes de guardar."), nil
	}
	period := body.Period
	if period == "" {
		return errorResponse(400, "El periodo es obligatorio."), nil
	}
	if body.ProgramReference != nil && strings.TrimSpace(body.ProgramReference.ID) != strings.TrimSpace(body.ProgramID) {
		return errorResponse(400, "La referencia del programa no coincide con programId."), nil
	}
	pinManual := current.TemplateRevisionID == "" && body.Content.EffectivePaymentMode() == domain.PaymentModeManual
	if pinManual {
		if current.Status != domain.StatusDraft || (body.Status != domain.StatusDraft && body.Status != domain.StatusPendingApproval) {
			return errorResponse(http.StatusConflict, "La modalidad MANUAL requiere una revisión de plantilla fijada al contrato."), nil
		}
		if current.TemplateID == "" {
			current.TemplateID = defaultServiceContractTemplateID
		}
		head, code, headErr := getTemplateHead(ctx, app, current.TemplateID, domain.PaymentModeManual)
		if headErr != nil {
			return errorResponse(code, headErr.Error()), nil
		}
		revision, code, revisionErr := getTemplateRevision(ctx, app, current.TemplateID, head.RevisionID)
		if revisionErr != nil {
			return errorResponse(code, revisionErr.Error()), nil
		}
		if revision.ID == "" || revision.ID != head.RevisionID || revision.TemplateID != current.TemplateID || revision.Status != domain.TemplateStatusApproved || revision.PaymentMode != domain.PaymentModeManual {
			return errorResponse(409, "La plantilla MANUAL vigente no tiene una revisión aprobada válida."), nil
		}
		current.TemplateRevisionID = revision.ID
	}
	current.Content = body.Content
	current.Content.PaymentPortal = nil // Nunca aceptar código ni URL propuestos por el navegador.
	current.ProgramID = strings.TrimSpace(body.ProgramID)
	current.ProgramReference = body.ProgramReference
	current.Status = body.Status
	current.Period = period
	current.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	current.Version++
	var paymentConfig PaymentAccessConfig
	if body.Status == domain.StatusApproved {
		// MANUAL (cash only) neither needs the payment portal config nor issues a trip code.
		if app.Config.PaymentsTableName != "" && current.Content.EffectivePaymentMode() != domain.PaymentModeManual {
			paymentConfig, err = app.PaymentAccess(ctx)
			if err != nil {
				return errorResponse(503, "La configuración del portal de pagos no está disponible; el contrato no fue aprobado."), nil
			}
			current.Content.PaymentPortal, err = issuePaymentPortal(paymentConfig, id)
			if err != nil {
				return errorResponse(503, "No se pudo emitir el código del viaje."), nil
			}
		}
		var pdf []byte
		if current.TemplateRevisionID != "" {
			revision, _, revisionErr := getTemplateRevision(ctx, app, current.TemplateID, current.TemplateRevisionID)
			if revisionErr != nil {
				return errorResponse(409, "No se pudo cargar la revisión fijada al contrato."), nil
			}
			pdf, err = ComposePDFRevision(current.Content, revision, false)
		} else {
			// Compatibilidad histórica: contratos previos al versionado conservan texto INDIVIDUAL.
			current.Content.PaymentMode = domain.PaymentModeIndividual
			pdf, err = ComposePDF(current.Content, false)
		}
		if err != nil {
			return errorResponse(500, "No se pudo generar el PDF definitivo."), nil
		}
		digest := sha256.Sum256(pdf)
		objectKey := fmt.Sprintf("contracts/%s/approved/v%d-%x.pdf", id, current.Version, digest)
		if err := app.Documents.PutPDF(ctx, objectKey, pdf); err != nil {
			return errorResponse(500, "No se pudo almacenar el PDF definitivo."), nil
		}
		current.PDFDocument = &domain.PDFDocument{ObjectKey: objectKey, ContentType: approvedPDFContentType, Size: int64(len(pdf)), SHA256: fmt.Sprintf("%x", digest), GeneratorVersion: pdfGeneratorVersion, GeneratedAt: current.UpdatedAt, GeneratedBy: changedBy}
		current.ApprovedAt = current.UpdatedAt
		current.ApprovedBy = changedBy
	}
	current.GSIPeriodPK = domain.YearPK(period)
	current.GSIPeriodSK = current.PeriodSortKey()
	current.RefreshSummary()
	raw, err := attributevalue.MarshalMap(current)
	if err != nil {
		return errorResponse(500, err.Error()), nil
	}
	if statusChanged || pinManual {
		writes := []ddbtypes.TransactWriteItem{
			{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: raw, ConditionExpression: aws.String("#status <> :approved AND version = :version"), ExpressionAttributeNames: map[string]string{"#status": "status"}, ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":approved": &ddbtypes.AttributeValueMemberS{Value: string(domain.StatusApproved)}, ":version": &ddbtypes.AttributeValueMemberN{Value: fmt.Sprint(body.Version)}}}},
		}
		if pinManual {
			referenceRaw, marshalErr := templateReference(current)
			if marshalErr != nil {
				return errorResponse(500, marshalErr.Error()), nil
			}
			writes = append(writes, ddbtypes.TransactWriteItem{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: referenceRaw, ConditionExpression: aws.String("attribute_not_exists(pk)")}})
		}
		if statusChanged {
			audit := domain.StatusAuditItem{PK: domain.PK(id), SK: fmt.Sprintf("AUDIT#%s#%s", current.UpdatedAt, domain.NewID()), Entity: "CONTRACT_STATUS_AUDIT", ContractID: id, From: previousStatus, To: body.Status, ChangedBy: changedBy, ChangedAt: current.UpdatedAt, Version: current.Version}
			auditRaw, marshalErr := attributevalue.MarshalMap(audit)
			if marshalErr != nil {
				return errorResponse(500, marshalErr.Error()), nil
			}
			writes = append(writes, ddbtypes.TransactWriteItem{Put: &ddbtypes.Put{TableName: aws.String(app.Config.ProgramsTableName), Item: auditRaw, ConditionExpression: aws.String("attribute_not_exists(pk)")}})
		}
		if body.Status == domain.StatusApproved && app.Config.PaymentsTableName != "" {
			paymentWrites, buildErr := paymentApprovalWrites(app.Config.PaymentsTableName, current, paymentConfig)
			if buildErr != nil {
				return errorResponse(500, "No se pudo preparar la aprobación para cobranza."), nil
			}
			writes = append(writes, paymentWrites...)
		}
		_, err = app.DDBTransactions.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: writes})
	} else {
		_, err = app.DDB.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(app.Config.ProgramsTableName), Item: raw, ConditionExpression: aws.String("#status <> :approved AND version = :version"), ExpressionAttributeNames: map[string]string{"#status": "status"}, ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":approved": &ddbtypes.AttributeValueMemberS{Value: string(domain.StatusApproved)}, ":version": &ddbtypes.AttributeValueMemberN{Value: fmt.Sprint(body.Version)}}})
	}
	if err != nil {
		// Un timeout puede ocurrir después del commit. Recuperar solo nuestra misma aprobación.
		if body.Status == domain.StatusApproved && current.PDFDocument != nil {
			persisted, _, readErr := getItem(ctx, app, id)
			if readErr == nil && persisted.Status == domain.StatusApproved && persisted.Version == current.Version && persisted.PDFDocument != nil && persisted.PDFDocument.SHA256 == current.PDFDocument.SHA256 {
				return lambdautil.SuccessResponse(200, persisted.Contract)
			}
		}
		return errorResponse(409, "El contrato cambio o ya fue aprobado."), nil
	}
	return lambdautil.SuccessResponse(200, current.Contract)
}

func HandleApprovedPDF(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	item, code, err := getItem(ctx, app, req.PathParameters[ContractIDParam])
	if err != nil {
		return errorResponse(code, err.Error()), nil
	}
	if item.Status != domain.StatusApproved || item.PDFDocument == nil || strings.TrimSpace(item.PDFDocument.ObjectKey) == "" {
		return errorResponse(404, "El contrato no tiene un PDF aprobado."), nil
	}
	const validity = 15 * time.Minute
	if err := app.Documents.VerifyPDF(ctx, item.PDFDocument.ObjectKey, item.PDFDocument.SHA256, item.PDFDocument.Size); err != nil {
		return errorResponse(409, "El PDF aprobado no superó la verificación de integridad."), nil
	}
	url, err := app.Documents.PresignPDF(ctx, item.PDFDocument.ObjectKey, validity)
	if err != nil {
		return errorResponse(500, "No se pudo obtener el PDF aprobado."), nil
	}
	return lambdautil.SuccessResponse(200, map[string]any{"url": url, "expiresAt": time.Now().UTC().Add(validity).Format(time.RFC3339)})
}

func HandlePDF(ctx context.Context, req events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	app, err := GetApp(ctx)
	if err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	var body PDFRequest
	if err := lambdautil.BindJSON(req, &body); err != nil {
		return lambdautil.ErrorResponse(req, err)
	}
	domain.UseCurrentTerms(&body.Content)
	body.Content.PaymentPortal = nil
	domain.NormalizePayments(&body.Content)
	if err := domain.NormalizeDates(&body.Content, nil); err != nil {
		return errorResponse(400, err.Error()), nil
	}
	if err := domain.ValidateContent(body.Content); err != nil {
		return errorResponse(400, err.Error()), nil
	}
	var pdf []byte
	if body.TemplateRevisionID != "" {
		templateID := strings.TrimSpace(body.TemplateID)
		if templateID == "" {
			templateID = defaultServiceContractTemplateID
		}
		revision, code, revisionErr := getTemplateRevision(ctx, app, templateID, body.TemplateRevisionID)
		if revisionErr != nil {
			return errorResponse(code, revisionErr.Error()), nil
		}
		pdf, err = ComposePDFRevision(body.Content, revision, body.Preview)
	} else {
		head, code, headErr := getTemplateHead(ctx, app, defaultServiceContractTemplateID, body.Content.EffectivePaymentMode())
		if headErr != nil {
			return errorResponse(code, "No existe una plantilla vigente para la modalidad."), nil
		}
		revision, code, revisionErr := getTemplateRevision(ctx, app, defaultServiceContractTemplateID, head.RevisionID)
		if revisionErr != nil {
			return errorResponse(code, revisionErr.Error()), nil
		}
		pdf, err = ComposePDFRevision(body.Content, revision, body.Preview)
	}
	if err != nil {
		return errorResponse(500, "No se pudo generar el PDF."), nil
	}
	return events.APIGatewayV2HTTPResponse{StatusCode: 200, Headers: map[string]string{"content-type": "application/pdf", "content-disposition": "inline; filename=contrato-prestacion-servicios.pdf", "cache-control": "no-store"}, Body: base64.StdEncoding.EncodeToString(pdf), IsBase64Encoded: true}, nil
}

func getItem(ctx context.Context, app *App, id string) (domain.Item, int, error) {
	if _, err := ulidParse(id); err != nil {
		return domain.Item{}, 400, err
	}
	out, err := app.DDB.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(app.Config.ProgramsTableName), Key: map[string]ddbtypes.AttributeValue{"pk": &ddbtypes.AttributeValueMemberS{Value: domain.PK(id)}, "sk": &ddbtypes.AttributeValueMemberS{Value: domain.SK}}, ConsistentRead: aws.Bool(true)})
	if err != nil {
		return domain.Item{}, 500, errorsNew("No se pudo obtener el contrato.")
	}
	if len(out.Item) == 0 {
		return domain.Item{}, 404, errorsNew("Contrato no encontrado.")
	}
	var item domain.Item
	if err := attributevalue.UnmarshalMap(out.Item, &item); err != nil {
		return domain.Item{}, 500, err
	}
	return item, 200, nil
}
func ulidParse(id string) (string, error) {
	if strings.TrimSpace(id) == "" || len(id) != 26 {
		return "", errorsNew("Identificador de contrato invalido.")
	}
	return id, nil
}
func errorsNew(message string) error { return fmt.Errorf("%s", message) }
func errorResponse(code int, message string) events.APIGatewayV2HTTPResponse {
	return events.APIGatewayV2HTTPResponse{StatusCode: code, Headers: map[string]string{"content-type": "application/json"}, Body: fmt.Sprintf(`{"message":%q}`, message)}
}
