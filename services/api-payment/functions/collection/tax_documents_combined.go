package collection

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/lambdautil"
)

const taxPageSize = 20

type taxQueuePosition struct {
	After string `json:"after,omitempty"`
	Done  bool   `json:"done,omitempty"`
}

type taxQueueBatch struct {
	rows []record
	more bool
}

// listCombined intercala ambas colas por la clave de ingreso y conserva solo la última clave entregada de cada una.
func (a TaxDocumentsApp) listCombined(ctx context.Context, req events.APIGatewayV2HTTPRequest, db queryDatabase) (events.APIGatewayV2HTTPResponse, error) {
	var positions [2]taxQueuePosition
	if token := req.QueryStringParameters["cursor"]; token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		var parsed []taxQueuePosition
		if err != nil || len(raw) > 1024 || json.Unmarshal(raw, &parsed) != nil || len(parsed) != 2 {
			return adminFailure(req, 400, "INVALID_REQUEST")
		}
		for i, pos := range parsed {
			if pos.After != "" && (len(pos.After) > 100 || !strings.Contains(pos.After, "#")) {
				return adminFailure(req, 400, "INVALID_REQUEST")
			}
			positions[i] = pos
		}
	}
	var batches [2]taxQueueBatch
	for i, pk := range []string{"TAX_QUEUE#PENDING", "TAX_QUEUE#RECORDED"} {
		if positions[i].Done {
			continue
		}
		input := &dynamodb.QueryInput{TableName: &a.Accounts.Table, KeyConditionExpression: aws.String("pk = :pk"), ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: pk}}, ScanIndexForward: aws.Bool(false), ConsistentRead: aws.Bool(true), Limit: aws.Int32(taxPageSize + 1)}
		if positions[i].After != "" {
			input.ExclusiveStartKey = key(pk, positions[i].After)
		}
		out, err := db.Query(ctx, input)
		if err != nil || attributevalue.UnmarshalListOfMaps(out.Items, &batches[i].rows) != nil {
			return adminFailure(req, 503, "PAYMENT_SERVICE_UNAVAILABLE")
		}
		for _, row := range batches[i].rows {
			if row.SK == "" || row.TaxRequest == nil {
				return adminFailure(req, 503, "PAYMENT_SERVICE_UNAVAILABLE")
			}
		}
		batches[i].more = len(out.LastEvaluatedKey) > 0
	}
	page := mergeTaxQueueBatches(batches, &positions)
	if !positions[0].Done || !positions[1].Done {
		raw, _ := json.Marshal(positions)
		page.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return lambdautil.SuccessResponseWithHeaders(200, page, map[string]string{"cache-control": "no-store"})
}

func mergeTaxQueueBatches(batches [2]taxQueueBatch, positions *[2]taxQueuePosition) TaxDocumentPage {
	page := TaxDocumentPage{Items: []TaxDocumentRequest{}}
	for len(page.Items) < taxPageSize {
		selected := -1
		for i, batch := range batches {
			if len(batch.rows) == 0 {
				// Un corte por tamaño de DynamoDB deja el siguiente registro de esta cola aún desconocido.
				if batch.more {
					return page
				}
				continue
			}
			if selected < 0 || batch.rows[0].SK > batches[selected].rows[0].SK {
				selected = i
			}
		}
		if selected < 0 {
			break
		}
		row := batches[selected].rows[0]
		page.Items = append(page.Items, *row.TaxRequest)
		positions[selected].After = row.SK
		batches[selected].rows = batches[selected].rows[1:]
	}
	for i, batch := range batches {
		positions[i].Done = len(batch.rows) == 0 && !batch.more
	}
	return page
}
