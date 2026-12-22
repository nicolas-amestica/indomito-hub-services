package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

func TestCloseHTTPContract(t *testing.T) {
	ctx := context.Background()
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	id, actor, outsider := ref(), ref(), ref()
	pk := "REQUEST#" + string(id)
	caseRow := key(pk, "CASE")
	caseRow["state"], caseRow["version"] = stringValue(string(privacy.Responded)), number(5)
	caseRow["right"], caseRow["assignedTo"] = stringValue(string(privacy.Access)), stringValue(string(actor))
	var manifestRow item
	var failPrivateRead bool
	client := testClient{
		get: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			var row item
			switch text(input.Key, "PK") {
			case pk:
				if text(input.Key, "SK") == "CASE" {
					row = caseRow
				}
				if text(input.Key, "SK") == "COVERAGE_MANIFEST" {
					if failPrivateRead {
						return nil, errors.New("private-marker")
					}
					row = manifestRow
				}
			case "OPERATOR#" + string(actor), "OPERATOR#" + string(outsider):
				row = item{"version": number(1)}
			}
			return &dynamodb.GetItemOutput{Item: row}, nil
		},
		write: func(*dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			t.Fatal("CLOSE attempted a write")
			return nil, privacy.Internal
		},
	}
	store, err := NewDynamoDB(client, "coverage")
	if err != nil {
		t.Fatal(err)
	}
	executeClose := func(body string, operator, requestID privacy.Ref) *httptest.ResponseRecorder {
		t.Helper()
		input, err := domain.DecodeTransition(strings.NewReader(body))
		correlation := privacy.NewCorrelation()
		if err == nil {
			view, applyErr := store.ApplyTransition(ctx, requestID, operator, ref(), input, correlation)
			if view != (domain.RequestView{}) {
				t.Fatalf("unexpected close projection: %+v", view)
			}
			err = applyErr
		}
		code, ok := err.(privacy.Code)
		if !ok {
			t.Fatalf("expected privacy error, got %v", err)
		}
		recorder := httptest.NewRecorder()
		if err := privacy.WriteError(recorder, correlation, code, 0); err != nil {
			t.Fatal(err)
		}
		return recorder
	}
	const command = `{"type":"CLOSE","expectedVersion":5}`
	for _, test := range []struct {
		body             string
		actor, requestID privacy.Ref
		status           int
		code             privacy.Code
	}{
		{command, "", id, 401, privacy.Unauthorized},
		{command, ref(), id, 403, privacy.Forbidden},
		{command, ref(), "invalid", 403, privacy.Forbidden},
		{command, actor, "invalid", 404, privacy.NotFound},
		{command, outsider, id, 404, privacy.NotFound},
		{command, actor, ref(), 404, privacy.NotFound},
		{`{"type":"CLOSE","expectedVersion":5,"evidenceRef":null}`, actor, id, 400, privacy.Invalid},
		{`{"type":"CLOSE","expectedVersion":5,"evidenceRef":""}`, actor, id, 400, privacy.Invalid},
		{`{"type":"CLOSE","expectedVersion":5,"evidenceRef":"private-marker"}`, actor, id, 400, privacy.Invalid},
		{`{"type":"CLOSE","expectedVersion":4}`, actor, id, 409, privacy.Conflict},
		{command, actor, id, 409, privacy.Conflict},
		{`{"type":"CLOSE","expectedVersion":5`, actor, id, 400, privacy.Malformed},
	} {
		got := executeClose(test.body, test.actor, test.requestID)
		if got.Code != test.status || got.Header().Get("Cache-Control") != "no-store" ||
			strings.Contains(got.Body.String(), string(id)) || strings.Contains(got.Body.String(), "private-marker") {
			t.Fatalf("expected HTTP %d with generic private error, got %d %s", test.status, got.Code, got.Body.String())
		}
		var body map[string]json.RawMessage
		traceID := got.Header().Get("X-Correlation-Id")
		if err := json.Unmarshal(got.Body.Bytes(), &body); err != nil ||
			len(body) != 4 || string(body["code"]) != `"`+string(test.code)+`"` || len(body["message"]) == 0 ||
			string(body["details"]) != "{}" || string(body["traceId"]) != `"`+traceID+`"` ||
			!validOpaqueRef(privacy.Ref(traceID)) || got.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("invalid HTTP error envelope: %s", got.Body.String())
		}
	}

	failPrivateRead = true
	if got := executeClose(command, actor, id); got.Code != 503 ||
		strings.Contains(got.Body.String(), "private-marker") ||
		!strings.Contains(got.Body.String(), `"details":{}`) {
		t.Fatalf("expected a generic HTTP 503 for a private read failure, got %d", got.Code)
	}
	failPrivateRead = false

	manifestRow = coverageHead(pk)
	manifestRow["digest"] = stringValue("partial-private-marker")
	manifestRow["payload"] = stringValue(`{"Complete":true,"Complete":false}`)
	if got := executeClose(command, actor, id); got.Code != 409 ||
		strings.Contains(got.Body.String(), "partial-private-marker") ||
		!strings.Contains(got.Body.String(), `"details":{}`) {
		t.Fatalf("invalid coverage exposed private data or changed the error response: %d %s", got.Code, got.Body.String())
	}

	caseRow["state"] = stringValue(string(privacy.Executing))
	if got := executeClose(command, actor, id); got.Code != 409 {
		t.Fatalf("unexpected status for executing case: %d", got.Code)
	}
}

func TestCoverageRevisionStorageContract(t *testing.T) {
	ctx := context.Background()
	id := privacy.NewCorrelation().ID()
	pk := "REQUEST#" + string(id)
	row := key(pk, "CASE")
	row["state"], row["version"] = stringValue(string(privacy.Received)), number(1)
	row["right"], row["receivedAt"] = stringValue(string(privacy.Access)), timestamp(time.Now())
	rows := map[string]item{"CASE": row}
	client := testClient{
		get: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			if text(input.Key, "PK") != pk || !aws.ToBool(input.ConsistentRead) {
				t.Fatal("coverage read must be consistently scoped to the case")
			}
			return &dynamodb.GetItemOutput{Item: rows[text(input.Key, "SK")]}, nil
		},
		write: func(input *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			writes := input.TransactItems
			if len(writes) == 1 {
				row := writes[0].Put.Item
				if !strings.HasPrefix(text(row, "SK"), "COVERAGE_FRAGMENT#") ||
					aws.ToString(writes[0].Put.ConditionExpression) != "attribute_not_exists(PK)" {
					t.Fatal("fragment must be staged immutably")
				}
				if len(coverageFragment(row)) > coverageFragmentSize || rows["COVERAGE_MANIFEST"] != nil {
					t.Fatal("invalid fragment size or premature publication")
				}
				rows[text(row, "SK")] = row
				return nil, nil
			}
			if len(writes) != 5 || writes[0].ConditionCheck == nil ||
				text(writes[0].ConditionCheck.Key, "SK") != "CASE" ||
				text(writes[1].Put.Item, "SK") != "COVERAGE_MANIFEST" ||
				text(writes[2].Put.Item, "SK") != "COVERAGE_REVISION#1" ||
				aws.ToString(writes[1].Put.ConditionExpression) != "attribute_not_exists(PK)" ||
				aws.ToString(writes[2].Put.ConditionExpression) != "attribute_not_exists(PK)" {
				t.Fatal("coverage head and history must be written in one case-guarded CAS")
			}
			for _, write := range writes[3:] {
				check := write.ConditionCheck
				if check == nil || !reflect.DeepEqual(check.ExpressionAttributeValues[":read"], rows[text(check.Key, "SK")]["fragment"]) {
					t.Fatal("publication must guard the full staged fragment")
				}
			}
			for _, write := range writes[1:3] {
				rows[text(write.Put.Item, "SK")] = write.Put.Item
			}
			return nil, errors.New("synthetic lost response")
		},
	}
	snapshotClient := &readSnapshotClient{DynamoClient: client, read: func(_ context.Context, input *dynamodb.TransactGetItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
		output := &dynamodb.TransactGetItemsOutput{}
		for _, read := range input.TransactItems {
			output.Responses = append(output.Responses, types.ItemResponse{Item: rows[text(read.Get.Key, "SK")]})
		}
		return output, nil
	}}
	store, err := NewDynamoDB(snapshotClient, "coverage")
	if err != nil {
		t.Fatal(err)
	}
	inventory := domain.ApprovedInventory{RequestID: id, Right: privacy.Access, Version: 1}
	for i := 0; i < 3600; i++ {
		inventory.Copies = append(inventory.Copies, domain.InventoryCopy{
			Key: privacy.NewCorrelation().ID(), Category: domain.CoverageCategory{Owner: "privacy", Class: "primary"}, Version: 1,
		})
	}
	if revision, err := store.PublishCoverageManifest(ctx, 0, 1, inventory); err != nil || revision != 1 {
		t.Fatalf("exact durable revision should recover an uncertain write: %d %v", revision, err)
	}
	if revision, err := store.ReadCoverageRevision(ctx, id); err != nil || revision != 1 {
		t.Fatalf("expected persisted revision: %d %v", revision, err)
	}
	snapshot := rows["COVERAGE_REVISION#1"]
	if unsigned(snapshot, "size") <= 380*1024 {
		t.Fatal("expected snapshot larger than the previous limit")
	}
	fragmentSK := text(coverageFragmentKey(pk, text(snapshot, "digest"), 1), "SK")
	fragment := rows[fragmentSK]
	var exactPayload []byte
	for index := uint64(0); uint64(len(exactPayload)) < unsigned(snapshot, "size"); index++ {
		part := coverageFragment(rows[text(coverageFragmentKey(pk, text(snapshot, "digest"), index), "SK")])
		if len(part) == 0 {
			t.Fatal("test snapshot lacks an expected fragment")
		}
		exactPayload = append(exactPayload, part...)
	}

	delete(rows, fragmentSK)
	if store.confirmCoveragePublication(ctx, pk, snapshot, exactPayload) {
		t.Fatal("confirmed an uncertain publication with a missing fragment")
	}
	if _, err := store.ReadCoverageRevision(ctx, id); err != privacy.Conflict {
		t.Fatalf("expected incomplete snapshot to fail closed: %v", err)
	}
	data := append([]byte(nil), coverageFragment(fragment)...)
	data[0] ^= 1
	fragment["fragment"] = &types.AttributeValueMemberB{Value: data}
	rows[fragmentSK] = fragment
	if store.confirmCoveragePublication(ctx, pk, snapshot, exactPayload) {
		t.Fatal("confirmed an uncertain publication with an altered fragment")
	}
	if _, err := store.ReadCoverageRevision(ctx, id); err != privacy.Conflict {
		t.Fatalf("expected modified snapshot to fail integrity verification: %v", err)
	}
	head := rows["COVERAGE_MANIFEST"]
	for _, field := range []string{"revision", "size", "digest"} {
		value := head[field]
		delete(head, field)
		if revision, err := store.ReadCoverageRevision(ctx, id); revision != 0 || err != privacy.Conflict {
			t.Fatalf("partial head (%s): %d %v", field, revision, err)
		}
		head[field] = value
	}
	rows["COVERAGE_MANIFEST"] = item{"payload": head["payload"]}
	if _, err := store.ReadCoverageRevision(ctx, id); err != privacy.Conflict {
		t.Fatalf("legacy fallback with history: %v", err)
	}
	delete(rows, "COVERAGE_MANIFEST")
	if _, err := store.ReadCoverageRevision(ctx, id); err != privacy.Conflict {
		t.Fatalf("missing head with history: %v", err)
	}

}

func TestCoverageRevisionRejectsOversizedPayload(t *testing.T) {
	ctx := context.Background()
	client := testClient{
		get: func(*dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			t.Fatal("oversized reference attempted to read fragments")
			return nil, privacy.Internal
		},
		write: func(*dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			t.Fatal("oversized revision attempted to stage fragments")
			return nil, privacy.Internal
		},
	}
	store, err := NewDynamoDB(client, "coverage")
	if err != nil {
		t.Fatal(err)
	}
	oversized := strings.Repeat("a", maxCoveragePayload+1)
	reference := item{"digest": stringValue(coverageDigest([]byte(oversized))), "size": number(uint64(len(oversized)))}
	if _, err := store.readCoveragePayload(ctx, "REQUEST#synthetic", reference); err != privacy.Conflict {
		t.Fatalf("oversized reference returned %v", err)
	}
	next := coverageRevision{Inventory: domain.ApprovedInventory{RequestID: privacy.Ref(oversized)}}
	if _, err := store.writeCoverage(ctx, nil, storedCoverage{}, next, domain.CoverageManifest{}); err != privacy.Invalid {
		t.Fatalf("oversized write returned %v", err)
	}
}
