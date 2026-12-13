package functions

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"ind-hub-api-gox-sls-pri-gh/libs/awsddb"
	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

type templateFlowDB struct {
	awsddb.Client
	items        map[string]map[string]ddbtypes.AttributeValue
	transactions [][]ddbtypes.TransactWriteItem
	getKeys      []string
}

func templateFlowKey(item map[string]ddbtypes.AttributeValue) string {
	pk, _ := item["pk"].(*ddbtypes.AttributeValueMemberS)
	sk, _ := item["sk"].(*ddbtypes.AttributeValueMemberS)
	if pk == nil || sk == nil {
		return ""
	}
	return pk.Value + "/" + sk.Value
}

func (d *templateFlowDB) GetItem(_ context.Context, input *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	key := templateFlowKey(input.Key)
	d.getKeys = append(d.getKeys, key)
	return &dynamodb.GetItemOutput{Item: d.items[key]}, nil
}

func (d *templateFlowDB) Query(_ context.Context, input *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	pk := input.ExpressionAttributeValues[":pk"].(*ddbtypes.AttributeValueMemberS).Value
	prefix := input.ExpressionAttributeValues[":sk"].(*ddbtypes.AttributeValueMemberS).Value
	output := &dynamodb.QueryOutput{Items: []map[string]ddbtypes.AttributeValue{}}
	for key, item := range d.items {
		if strings.HasPrefix(key, pk+"/"+prefix) {
			output.Items = append(output.Items, item)
		}
	}
	return output, nil
}

func (d *templateFlowDB) PutItem(_ context.Context, input *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	d.items[templateFlowKey(input.Item)] = input.Item
	return &dynamodb.PutItemOutput{}, nil
}

func (d *templateFlowDB) TransactWriteItems(_ context.Context, input *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	d.transactions = append(d.transactions, input.TransactItems)
	for _, action := range input.TransactItems {
		if action.Put != nil {
			d.items[templateFlowKey(action.Put.Item)] = action.Put.Item
		}
		if action.Delete != nil {
			delete(d.items, templateFlowKey(action.Delete.Key))
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func authenticatedRequest(body any) events.APIGatewayV2HTTPRequest {
	raw, _ := json.Marshal(body)
	return events.APIGatewayV2HTTPRequest{Body: string(raw), RequestContext: events.APIGatewayV2HTTPRequestContext{Authorizer: &events.APIGatewayV2HTTPRequestContextAuthorizerDescription{Lambda: map[string]any{"userId": "operator"}}}}
}

func approvedTemplateFixture(t *testing.T, content domain.Content) (domain.TemplateRevision, map[string]map[string]ddbtypes.AttributeValue) {
	t.Helper()
	legacy := buildClauses(content)
	clauses := make([]domain.TemplateClause, 0, len(legacy))
	for _, item := range legacy {
		clauses = append(clauses, domain.TemplateClause{ID: domain.NewID(), Order: item.number, Title: item.title, Content: item.text})
	}
	revision := domain.TemplateRevision{ID: domain.NewID(), TemplateID: defaultServiceContractTemplateID, Type: domain.TemplateTypeServiceContract, PaymentMode: content.EffectivePaymentMode(), Status: domain.TemplateStatusApproved, Version: 7, Clauses: clauses, CreatedBy: "operator", CreatedAt: "2027-01-01T00:00:00Z", ApprovedBy: "operator", ApprovedAt: "2027-01-01T00:00:00Z"}
	revisionRaw, err := marshalTemplateRevision(revision)
	if err != nil {
		t.Fatal(err)
	}
	headRaw, err := attributevalue.MarshalMap(domain.TemplateHeadItem{PK: domain.TemplatePK(defaultServiceContractTemplateID), SK: domain.TemplateHeadSK(revision.PaymentMode), Entity: "SERVICE_CONTRACT_TEMPLATE_HEAD", TemplateHead: domain.TemplateHead{TemplateID: defaultServiceContractTemplateID, Type: domain.TemplateTypeServiceContract, PaymentMode: revision.PaymentMode, RevisionID: revision.ID, Version: revision.Version, UpdatedAt: revision.ApprovedAt}})
	if err != nil {
		t.Fatal(err)
	}
	return revision, map[string]map[string]ddbtypes.AttributeValue{templateFlowKey(revisionRaw): revisionRaw, templateFlowKey(headRaw): headRaw}
}

func TestTemplateCRUDPersistsAndReturnsRevision(t *testing.T) {
	db := &templateFlowDB{items: map[string]map[string]ddbtypes.AttributeValue{}}
	app := &App{Config: Config{ProgramsTableName: "programs"}, DDB: db, DDBTransactions: db}
	request := authenticatedRequest(TemplateRevisionRequest{TemplateID: defaultServiceContractTemplateID, PaymentMode: domain.PaymentModeIndividual, Clauses: []domain.TemplateClause{{ID: "clause-01", Order: 1, Title: "PRIMERO:", Content: "Contenido contractual"}}})
	response, err := createTemplate(context.Background(), request, app)
	if err != nil || response.StatusCode != 201 {
		t.Fatalf("create template: status=%d body=%s err=%v", response.StatusCode, response.Body, err)
	}
	if len(db.transactions) != 1 || len(db.transactions[0]) != 3 {
		t.Fatalf("create must persist head, revision and audit atomically: %#v", db.transactions)
	}
	var createdEnvelope struct {
		Data domain.TemplateRevision `json:"data"`
	}
	if err := json.Unmarshal([]byte(response.Body), &createdEnvelope); err != nil {
		t.Fatal(err)
	}
	listRequest := events.APIGatewayV2HTTPRequest{QueryStringParameters: map[string]string{"templateId": defaultServiceContractTemplateID}}
	response, err = listTemplates(context.Background(), listRequest, app)
	if err != nil || response.StatusCode != 200 || !strings.Contains(response.Body, createdEnvelope.Data.ID) {
		t.Fatalf("list template: status=%d body=%s err=%v", response.StatusCode, response.Body, err)
	}
	getRequest := events.APIGatewayV2HTTPRequest{PathParameters: map[string]string{TemplateIDParam: defaultServiceContractTemplateID, RevisionIDParam: createdEnvelope.Data.ID}}
	response, err = getTemplate(context.Background(), getRequest, app)
	if err != nil || response.StatusCode != 200 || !strings.Contains(response.Body, createdEnvelope.Data.ID) {
		t.Fatalf("get template: status=%d body=%s err=%v", response.StatusCode, response.Body, err)
	}
	deleteRequest := authenticatedRequest(nil)
	deleteRequest.PathParameters = getRequest.PathParameters
	response, err = deleteTemplate(context.Background(), deleteRequest, app)
	if err != nil || response.StatusCode != 204 {
		t.Fatalf("delete template: status=%d body=%s err=%v", response.StatusCode, response.Body, err)
	}
	response, err = getTemplate(context.Background(), getRequest, app)
	if err != nil || response.StatusCode != 404 {
		t.Fatalf("deleted template remains readable: status=%d body=%s err=%v", response.StatusCode, response.Body, err)
	}
}

func TestCreatePinsApprovedHeadRevisionAndPreviewReadsIt(t *testing.T) {
	_, _, approval, _ := approvalFixture(t)
	var source domain.Item
	if err := attributevalue.UnmarshalMap(approval.item, &source); err != nil {
		t.Fatal(err)
	}
	revision, items := approvedTemplateFixture(t, source.Content)
	db := &templateFlowDB{items: items}
	app := &App{Config: Config{ProgramsTableName: "programs"}, DDB: db, DDBTransactions: db}
	create := authenticatedRequest(CreateRequest{ProgramID: source.ProgramID, ProgramReference: source.ProgramReference, Period: source.Period, Content: source.Content})
	response, err := createContract(context.Background(), create, app)
	if err != nil || response.StatusCode != 201 {
		t.Fatalf("create contract: status=%d body=%s err=%v", response.StatusCode, response.Body, err)
	}
	var envelope struct {
		Data domain.Contract `json:"data"`
	}
	if err := json.Unmarshal([]byte(response.Body), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Data.TemplateRevisionID != revision.ID {
		t.Fatalf("contract pinned %q, want %q", envelope.Data.TemplateRevisionID, revision.ID)
	}
	preview := authenticatedRequest(TemplatePreviewRequest{Content: &source.Content})
	preview.PathParameters = map[string]string{TemplateIDParam: defaultServiceContractTemplateID, RevisionIDParam: revision.ID}
	response, err = previewTemplate(context.Background(), preview, app)
	if err != nil || response.StatusCode != 200 || !response.IsBase64Encoded {
		t.Fatalf("preview: status=%d body=%s err=%v", response.StatusCode, response.Body, err)
	}
	revisionKey := domain.TemplatePK(defaultServiceContractTemplateID) + "/" + domain.TemplateRevisionSK(revision.ID)
	if db.getKeys[len(db.getKeys)-1] != revisionKey {
		t.Fatalf("preview read %q, want pinned revision %q", db.getKeys[len(db.getKeys)-1], revisionKey)
	}
}

func TestPreviewAndApprovalReadSamePinnedRevision(t *testing.T) {
	_, request, approval, documents := approvalFixture(t)
	var item domain.Item
	if err := attributevalue.UnmarshalMap(approval.item, &item); err != nil {
		t.Fatal(err)
	}
	revision, items := approvedTemplateFixture(t, item.Content)
	item.TemplateID = defaultServiceContractTemplateID
	item.TemplateRevisionID = revision.ID
	contractRaw, err := attributevalue.MarshalMap(item)
	if err != nil {
		t.Fatal(err)
	}
	items[templateFlowKey(contractRaw)] = contractRaw
	db := &templateFlowDB{items: items}
	app := &App{Config: Config{ProgramsTableName: "programs"}, DDB: db, DDBTransactions: db, Documents: documents}

	preview := authenticatedRequest(TemplatePreviewRequest{Content: &item.Content})
	preview.PathParameters = map[string]string{TemplateIDParam: defaultServiceContractTemplateID, RevisionIDParam: revision.ID}
	response, err := previewTemplate(context.Background(), preview, app)
	if err != nil || response.StatusCode != 200 {
		t.Fatalf("preview: status=%d body=%s err=%v", response.StatusCode, response.Body, err)
	}
	response, err = updateContract(context.Background(), request, app)
	if err != nil || response.StatusCode != 200 || documents.calls != 1 {
		t.Fatalf("approval: status=%d body=%s err=%v documents=%d", response.StatusCode, response.Body, err, documents.calls)
	}
	revisionKey := domain.TemplatePK(defaultServiceContractTemplateID) + "/" + domain.TemplateRevisionSK(revision.ID)
	reads := 0
	for _, key := range db.getKeys {
		if strings.HasPrefix(key, domain.TemplatePK(defaultServiceContractTemplateID)+"/REVISION#") {
			if key != revisionKey {
				t.Fatalf("preview or approval read a different revision: %v", db.getKeys)
			}
			reads++
		}
	}
	if reads < 2 {
		t.Fatalf("preview and approval must read pinned revision %q; reads=%v", revisionKey, db.getKeys)
	}
}

func TestHistoricalApprovalKeepsIndividualFallbackWithoutTemplateLookup(t *testing.T) {
	app, request, db, _ := approvalFixture(t)
	var item domain.Item
	if err := attributevalue.UnmarshalMap(db.item, &item); err != nil {
		t.Fatal(err)
	}
	item.Content.PaymentMode = domain.PaymentModeGroup
	item.TemplateID = ""
	item.TemplateRevisionID = ""
	db.item, _ = attributevalue.MarshalMap(item)
	response, err := updateContract(context.Background(), request, app)
	if err != nil || response.StatusCode != 200 {
		t.Fatalf("historical approval: status=%d body=%s err=%v", response.StatusCode, response.Body, err)
	}
	if err := attributevalue.UnmarshalMap(db.item, &item); err != nil {
		t.Fatal(err)
	}
	if item.Content.PaymentMode != domain.PaymentModeIndividual || item.TemplateRevisionID != "" {
		t.Fatalf("historical fallback changed: mode=%s revision=%q", item.Content.PaymentMode, item.TemplateRevisionID)
	}
}
