package persistence

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

type intakeTransport func(*testing.T, context.Context, http.Handler, string, string) *httptest.ResponseRecorder

const matrixIntakeBody = `{"right":"ACCESS","contactChannel":"EMAIL","contactValue":"synthetic@example.test"}`

type intakeMatrixClient struct {
	DynamoClient
	fault, lostReserveFence  string
	reads, reserves, commits atomic.Int32
	emptyVersionedReads      atomic.Int32
	successfulReserves       atomic.Int32
	// A non-nil barrier holds writes until both contenders reach reservation.
	reserveBarrier     chan struct{}
	afterVersionedMiss func()
	mu                 sync.Mutex
	partitions         map[string]bool
}

type matrixTraceKey struct{}

type matrixAccess struct {
	operation, table, pk, sk string
	consistent               bool
}

func matrixRecord(ctx context.Context, access matrixAccess) {
	if trace, ok := ctx.Value(matrixTraceKey{}).(*[]matrixAccess); ok {
		*trace = append(*trace, access)
	}
}

func assertMatrixAccess(t *testing.T, actual, expected []matrixAccess) {
	t.Helper()
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("persistence access = %+v, want %+v", actual, expected)
	}
}

var errIntakeMatrix = errors.New("synthetic DynamoDB failure")

func (c *intakeMatrixClient) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	c.reads.Add(1)
	matrixRecord(ctx, matrixAccess{"get", aws.ToString(in.TableName), text(in.Key, "PK"), text(in.Key, "SK"), aws.ToBool(in.ConsistentRead)})
	if c.fault == "legacy-read" && text(in.Key, "SK") == "LEGACY" ||
		c.fault == "versioned-read" && text(in.Key, "SK") == "V1" {
		return nil, errIntakeMatrix
	}
	out, err := c.DynamoClient.GetItem(ctx, in, opts...)
	if err == nil && len(out.Item) == 0 && text(in.Key, "SK") == "V1" {
		c.emptyVersionedReads.Add(1)
		if c.afterVersionedMiss != nil {
			c.afterVersionedMiss()
		}
	}
	return out, err
}

func (c *intakeMatrixClient) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	reserving := strings.HasPrefix(aws.ToString(in.ClientRequestToken), "reserve-")
	c.mu.Lock()
	for _, op := range in.TransactItems {
		for _, primary := range []item{matrixPutKey(op.Put), matrixUpdateKey(op.Update), matrixDeleteKey(op.Delete)} {
			if pk := text(primary, "PK"); pk != "" {
				c.partitions[pk] = true
			}
		}
	}
	c.mu.Unlock()
	if reserving {
		matrixRecord(ctx, matrixAccess{operation: "reserve"})
		arrived := c.reserves.Add(1)
		if c.reserveBarrier != nil {
			if arrived == 2 {
				close(c.reserveBarrier)
			}
			select {
			case <-c.reserveBarrier:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if c.fault == "reserve" {
			return nil, errIntakeMatrix
		}
	} else {
		matrixRecord(ctx, matrixAccess{operation: "commit"})
		c.commits.Add(1)
		if c.fault == "commit" {
			return nil, errIntakeMatrix
		}
	}
	out, err := c.DynamoClient.TransactWriteItems(ctx, in, opts...)
	if reserving && err == nil {
		c.successfulReserves.Add(1)
	}
	if reserving && c.fault == "reserve-response" && err == nil {
		c.lostReserveFence = strings.TrimPrefix(aws.ToString(in.ClientRequestToken), "reserve-")
		return nil, errIntakeMatrix
	}
	if !reserving && c.fault == "commit-response" && err == nil {
		return nil, errIntakeMatrix
	}
	return out, err
}

func matrixPutKey(op *types.Put) item {
	if op == nil {
		return nil
	}
	return op.Item
}

func matrixUpdateKey(op *types.Update) item {
	if op == nil {
		return nil
	}
	return op.Key
}

func matrixDeleteKey(op *types.Delete) item {
	if op == nil {
		return nil
	}
	return op.Key
}

func checkIntakeMatrix(t *testing.T, send intakeTransport) {
	_, client, table := localDynamoTable(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	responses := loadIntakeMatrixContract(t)
	now := time.UnixMilli(1800000000000).UTC()
	seen := make(map[string]bool)
	var sequence byte
	classes := []struct {
		name            string
		age             time.Duration
		early, admitted bool
	}{
		{name: "opaque"},
		{name: "malformed-v1", early: true},
		{name: "future", age: -time.Millisecond, early: true},
		{name: "stale", age: 5*time.Minute + time.Millisecond},
		{name: "stale-at-replay-limit", age: 24 * time.Hour},
		{name: "lower-limit", age: 5 * time.Minute, admitted: true},
		{name: "inside", age: time.Minute, admitted: true},
		{name: "upper-limit", admitted: true},
	}
	variants := []struct{ name, seed, fault string }{
		{"legacy-exact", "legacy-exact", ""},
		{"legacy-result-withdrawn", "legacy-result-withdrawn", ""},
		{"legacy-expired", "legacy-expired", ""},
		{"legacy-no-result", "legacy-no-result", ""},
		{"legacy-no-t0", "legacy-no-t0", ""},
		{"legacy-uninventoried", "legacy-uninventoried", ""},
		{"versioned-pending", "versioned-pending", ""},
		{"versioned-terminal", "versioned-terminal", ""},
		{"versioned-result-withdrawn", "versioned-result-withdrawn", ""},
		{"versioned-expired", "versioned-expired", ""},
		{"versioned-other-fingerprint", "versioned-other-fingerprint", ""},
		{"exclusion", "exclusion", ""},
		{"other-scope", "other-scope", ""},
		{"absent", "", ""},
		{"expires-before-reserve", "", ""},
		{"legacy-lookup-unavailable", "", "legacy-read"},
		{"versioned-read-failure", "", "versioned-read"},
		{"reserve-failure", "", "reserve"},
		{"reserve-response-lost", "", "reserve-response"},
		{"commit-failure", "", "commit"},
		{"commit-response-lost", "", "commit-response"},
	}
	for _, class := range classes {
		for _, variant := range variants {
			expiresBeforeReserve := variant.name == "expires-before-reserve"
			if expiresBeforeReserve && class.name != "lower-limit" {
				continue
			}
			t.Run(class.name+"/"+variant.name, func(t *testing.T) {
				sequence++
				id := ulid.MustNew(ulid.Timestamp(now.Add(-class.age)), nil)
				id[15] = sequence
				rawKey := "v1_" + id.String()
				switch class.name {
				case "opaque":
					rawKey = "opaque-" + id.String()
				case "malformed-v1":
					rawKey += "Z"
				}
				keyID := domain.KeyID(sha256.Sum256([]byte(rawKey)))
				pk := text(attemptKey(keyID, "V1"), "PK")
				partitions := map[string]bool{pk: true, pendingIntakePK: true, privacyOutboxPK: true}
				requestTime := now
				firstSeen := now.Add(-time.Minute)
				if strings.HasSuffix(variant.seed, "-expired") {
					firstSeen = now.Add(-24 * time.Hour)
				}
				withdrawResult := strings.HasSuffix(variant.seed, "-result-withdrawn")
				replayBoundary := class.name == "stale-at-replay-limit" &&
					(variant.seed == "legacy-exact" || variant.seed == "legacy-no-result" ||
						variant.seed == "versioned-terminal" || variant.seed == "versioned-pending" || withdrawResult)
				if replayBoundary {
					firstSeen = now.Add(-24*time.Hour + time.Millisecond)
				}
				matrixSeed(t, ctx, client, table, keyID, firstSeen, variant.seed, partitions)
				before := matrixSnapshot(t, ctx, client, table, partitions)
				if withdrawResult {
					kind := "V1"
					if strings.HasPrefix(variant.seed, "legacy-") {
						kind = "LEGACY"
					}
					matrixWithdrawResult(t, ctx, client, table, keyID, kind, before, partitions)
				}
				probe := &intakeMatrixClient{DynamoClient: client, fault: variant.fault, partitions: partitions}
				if expiresBeforeReserve {
					probe.afterVersionedMiss = func() { requestTime = now.Add(time.Millisecond) }
				}
				store, err := NewDynamoDB(probe, table)
				if err != nil {
					t.Fatal(err)
				}
				var incidents atomic.Int32
				intake, err := domain.NewIntake(store, func() (time.Time, error) { return requestTime, nil },
					func(privacy.Right, time.Time) domain.DeadlinePolicy {
						return domain.DeadlinePolicy{Version: 1, DueAfter: 48 * time.Hour, AlertAfter: 24 * time.Hour}
					}, make([]byte, 32), func(_ privacy.Ref, code privacy.Code) {
						if code != privacy.Unavailable {
							t.Errorf("unexpected incident code %s", code)
						}
						incidents.Add(1)
					})
				if err != nil {
					t.Fatal(err)
				}
				handler := requesthttp.NewIntakeHandler(intake)
				for _, invalid := range []struct{ key, body string }{
					{"", matrixIntakeBody},
					{"invalid key with spaces", matrixIntakeBody},
					{strings.Repeat("a", 15), matrixIntakeBody},
					{strings.Repeat("a", 129), matrixIntakeBody},
					{rawKey, matrixIntakeBody + "{}"},
					{rawKey, `{"right":"ACCESS"}`},
				} {
					assertMatrixResponse(t, responses, seen, send(t, ctx, handler, invalid.key, invalid.body), http.StatusBadRequest)
				}
				if probe.reads.Load()+probe.reserves.Load()+probe.commits.Load() != 0 || incidents.Load() != 0 {
					t.Fatal("invalid input reached persistence or reported an incident")
				}

				count := 1
				requestCtx := ctx
				if class.admitted && variant.name == "absent" {
					count = 2
					probe.reserveBarrier = make(chan struct{})
					var cancelRace context.CancelFunc
					requestCtx, cancelRace = context.WithTimeout(ctx, 5*time.Second)
					defer cancelRace()
				}
				var lookup []matrixAccess
				v1 := matrixAccess{"get", table, pk, "V1", true}
				if !class.early {
					lookup = append(lookup, matrixAccess{"get", table, pk, "LEGACY", true})
					if class.name != "opaque" && variant.fault != "legacy-read" &&
						!strings.HasPrefix(variant.seed, "legacy-") && variant.seed != "exclusion" {
						lookup = append(lookup, v1)
					}
				}
				withoutMatch := variant.seed == "" || variant.seed == "other-scope"
				reserves := class.admitted && withoutMatch && !expiresBeforeReserve && !strings.HasSuffix(variant.fault, "-read")
				commits := reserves && variant.fault != "reserve"
				reserve := matrixAccess{operation: "reserve"}
				commit := matrixAccess{operation: "commit"}
				attempt := append([]matrixAccess(nil), lookup...)
				if reserves {
					attempt = append(attempt, reserve)
					if variant.fault == "reserve" || variant.fault == "reserve-response" {
						attempt = append(attempt, v1)
					}
					if commits {
						attempt = append(attempt, commit)
					}
					if variant.fault == "commit" || variant.fault == "commit-response" {
						attempt = append(attempt, v1)
					}
				}

				results := make([]*httptest.ResponseRecorder, count)
				traces := make([][]matrixAccess, count)
				var group sync.WaitGroup
				for i := range results {
					group.Go(func() {
						traceCtx := context.WithValue(requestCtx, matrixTraceKey{}, &traces[i])
						results[i] = send(t, traceCtx, handler, rawKey, matrixIntakeBody)
					})
				}
				group.Wait()
				var losers int
				for i, response := range results {
					assertMatrixResponse(t, responses, seen, response, http.StatusAccepted)
					if count > 1 && reflect.DeepEqual(traces[i], attempt[:len(attempt)-1]) {
						losers++
						continue
					}
					assertMatrixAccess(t, traces[i], attempt)
				}
				wantReserves := matrixCount(reserves) * int32(count)
				if probe.reserves.Load() != wantReserves || probe.commits.Load() != matrixCount(commits) {
					t.Fatalf("unexpected transaction calls: reserve=%d commit=%d", probe.reserves.Load(), probe.commits.Load())
				}
				if count > 1 && (losers != 1 || probe.emptyVersionedReads.Load() != 2 || probe.successfulReserves.Load() != 1) {
					t.Fatalf("expected two misses and one conditional winner: misses=%d successful reserves=%d losers=%d",
						probe.emptyVersionedReads.Load(), probe.successfulReserves.Load(), losers)
				}
				if expiresBeforeReserve && (probe.emptyVersionedReads.Load() != 1 || !requestTime.Equal(now.Add(time.Millisecond))) {
					t.Fatal("expected the clock to cross the admission limit after the versioned miss")
				}

				wantIncident := !class.early && (variant.fault == "legacy-read" ||
					variant.fault == "versioned-read" && class.name != "opaque" ||
					reserves && (variant.fault == "reserve" || variant.fault == "commit"))
				if incidents.Load() != matrixCount(wantIncident) {
					t.Fatalf("unexpected incident count: %d", incidents.Load())
				}

				after := matrixSnapshot(t, ctx, client, table, partitions)
				assertMatrixEffects(t, before, after, pk, commits, variant.fault == "commit")
				if reserves && variant.fault == "reserve-response" {
					sealed := after[matrixPrimary{pk, "V1"}]
					privateKey := reconciliationKey(privacy.Ref(text(sealed, "reconciliationRef")))
					private := after[matrixPrimary{text(privateKey, "PK"), text(privateKey, "SK")}]
					if probe.lostReserveFence == "" || probe.reserves.Load() != 1 ||
						text(sealed, "fence") != probe.lostReserveFence || text(private, "fence") != probe.lostReserveFence ||
						text(sealed, "firstSeen") != timestamp(now).Value || text(private, "firstSeen") != timestamp(now).Value {
						t.Fatal("expected the applied reservation and private work to seal with the original fence and firstSeen")
					}
				}
				retry := func(t *testing.T, body string, expected []matrixAccess) {
					t.Helper()
					var trace []matrixAccess
					requestCtx := context.WithValue(ctx, matrixTraceKey{}, &trace)
					assertMatrixResponse(t, responses, seen, send(t, requestCtx, handler, rawKey, body), http.StatusAccepted)
					assertMatrixAccess(t, trace, expected)
				}
				if reserves && variant.fault == "reserve" {
					probe.fault = ""
					retry(t, matrixIntakeBody, append(append([]matrixAccess(nil), lookup...), reserve, commit))
					recovered := matrixSnapshot(t, ctx, client, table, partitions)
					assertMatrixEffects(t, after, recovered, pk, true, false)
					after = recovered
				}

				if replayBoundary {
					primary := lookup[len(lookup)-1]
					persistedT0, err := time.Parse(time.RFC3339Nano, text(before[matrixPrimary{primary.pk, primary.sk}], "firstSeen"))
					if err != nil || !persistedT0.Equal(firstSeen) {
						t.Fatal("expected persisted firstSeen one millisecond before the replay boundary")
					}
					for _, boundary := range []struct {
						name   string
						offset time.Duration
					}{
						{"before-t0-plus-24h", -time.Millisecond},
						{"at-t0-plus-24h", 0},
						{"after-t0-plus-24h", time.Millisecond},
					} {
						t.Run(boundary.name, func(t *testing.T) {
							requestTime = persistedT0.Add(24*time.Hour + boundary.offset)
							retry(t, matrixIntakeBody, lookup)
							if incidents.Load() != 0 || !reflect.DeepEqual(before, matrixSnapshot(t, ctx, client, table, partitions)) {
								t.Fatal("replay at persisted firstSeen boundary changed durable state or raised an incident")
							}
						})
					}
				}
				for _, body := range []string{matrixIntakeBody, strings.Replace(matrixIntakeBody, "synthetic", "different", 1)} {
					retry(t, body, lookup)
					if !reflect.DeepEqual(after, matrixSnapshot(t, ctx, client, table, partitions)) {
						t.Fatal("retry changed durable state")
					}
				}
			})
		}
	}
}

func matrixCount(condition bool) int32 {
	if condition {
		return 1
	}
	return 0
}

func matrixSeed(t *testing.T, ctx context.Context, client *dynamodb.Client, table string, id domain.KeyID, firstSeen time.Time, seed string, partitions map[string]bool) {
	t.Helper()
	if seed == "" {
		return
	}
	kind := "V1"
	if strings.HasPrefix(seed, "legacy-") || seed == "exclusion" {
		kind = "LEGACY"
	}
	row := attemptKey(id, kind)
	if seed == "other-scope" {
		row["PK"] = stringValue(strings.Replace(text(row, "PK"), "PUBLIC_INTAKE", "OTHER_SCOPE", 1))
	}
	rows := []item{row}
	if seed != "exclusion" {
		fingerprint := hmac.New(sha256.New, make([]byte, 32))
		fingerprint.Write([]byte("public-intake:v1\x00ACCESS\x00EMAIL\x00synthetic@example.test"))
		digest := fingerprint.Sum(nil)
		if seed == "versioned-other-fingerprint" {
			digest[0] ^= 1
		}
		row["fingerprint"] = &types.AttributeValueMemberB{Value: digest}
		row["inventoried"] = &types.AttributeValueMemberBOOL{Value: seed != "legacy-uninventoried"}
		if seed != "legacy-no-t0" {
			row["firstSeen"] = timestamp(firstSeen)
		}
		row["status"] = stringValue("COMMITTED")
		row["fence"] = stringValue(ulid.Make().String())
		row["version"] = number(2)
		if seed == "versioned-pending" || seed == "legacy-no-result" {
			row["status"] = stringValue("PENDING")
			row["version"] = number(1)
		} else {
			reservation, receipt := fixture(t)
			reservation.FirstSeen = firstSeen
			receipt.Request.ReceivedAt = firstSeen
			row["requestRef"] = stringValue(string(receipt.ID))
			store, err := NewDynamoDB(client, table)
			if err != nil {
				t.Fatal(err)
			}
			receiptRows, err := store.receiptRows(reservation, receipt)
			if err != nil {
				t.Fatal(err)
			}
			for _, write := range receiptRows {
				rows = append(rows, write.Put.Item)
			}
			rows = append(rows, requestAuditRow(receipt.ID, 1, receipt.EventID))
		}
	}
	for _, seeded := range rows {
		partitions[text(seeded, "PK")] = true
		if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: seeded}); err != nil {
			t.Fatal(err)
		}
	}
}

type matrixPrimary struct{ pk, sk string }

func matrixWithdrawResult(t *testing.T, ctx context.Context, client *dynamodb.Client, table string, id domain.KeyID, kind string, expected map[matrixPrimary]item, partitions map[string]bool) {
	t.Helper()
	primary := attemptKey(id, kind)
	marker := expected[matrixPrimary{text(primary, "PK"), text(primary, "SK")}]
	if text(marker, "status") != "COMMITTED" || text(marker, "requestRef") == "" {
		t.Fatal("expected a terminal reservation with a result before withdrawal")
	}
	// Model disposition on this synthetic row by removing only its replay reference.
	_, err := client.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: &table, Key: primary,
		UpdateExpression:         aws.String("REMOVE requestRef"),
		ConditionExpression:      aws.String("#status = :committed AND requestRef = :result"),
		ExpressionAttributeNames: map[string]string{"#status": "status"},
		ExpressionAttributeValues: item{
			":committed": stringValue("COMMITTED"),
			":result":    marker["requestRef"],
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	delete(marker, "requestRef")
	if !reflect.DeepEqual(expected, matrixSnapshot(t, ctx, client, table, partitions)) {
		t.Fatal("withdrawing the result must preserve the exclusion marker and all other durable state")
	}
}

func matrixSnapshot(t *testing.T, ctx context.Context, client *dynamodb.Client, table string, partitions map[string]bool) map[matrixPrimary]item {
	t.Helper()
	snapshot := make(map[matrixPrimary]item)
	for pk := range partitions {
		pages := dynamodb.NewQueryPaginator(client, &dynamodb.QueryInput{
			TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
			ExpressionAttributeValues: item{":pk": stringValue(pk)},
		})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range page.Items {
				snapshot[matrixPrimary{pk, text(row, "SK")}] = row
			}
		}
	}
	return snapshot
}

func assertMatrixEffects(t *testing.T, before, after map[matrixPrimary]item, pk string, reserved, pending bool) {
	t.Helper()
	for primary, row := range before {
		if !reflect.DeepEqual(row, after[primary]) {
			t.Fatal("changed an existing row")
		}
	}
	added := len(after) - len(before)
	if !reserved {
		if added != 0 {
			t.Fatalf("expected zero new rows, got %d", added)
		}
		return
	}
	attempt := after[matrixPrimary{pk, "V1"}]
	ref := text(attempt, "reconciliationRef")
	privateKey := reconciliationKey(privacy.Ref(ref))
	private := after[matrixPrimary{text(privateKey, "PK"), text(privateKey, "SK")}]
	if pending {
		if added != 3 || text(attempt, "status") != "PENDING" || !reflect.DeepEqual(attempt["version"], number(1)) ||
			text(private, "status") != "PENDING" ||
			after[matrixPrimary{pendingIntakePK, ref}] == nil || ref == "" {
			t.Fatal("expected only the original pending reservation, recovery payload and job")
		}
		return
	}
	request := text(attempt, "requestRef")
	audit := requestAuditKey(privacy.Ref(request), 1)
	event := text(after[matrixPrimary{text(audit, "PK"), text(audit, "SK")}], "eventRef")
	caseRow := after[matrixPrimary{"REQUEST#" + request, "CASE"}]
	contact := after[matrixPrimary{"CONTACT#" + request, "DECLARED"}]
	outbox := after[matrixPrimary{privacyOutboxPK, event}]
	if added != 6 || ref == "" || request == "" || event == "" || text(attempt, "status") != "COMMITTED" ||
		!reflect.DeepEqual(attempt["version"], number(2)) || text(private, "status") != "COMMITTED" || private["contact"] != nil ||
		text(caseRow, "state") != "RECEIVED" || !reflect.DeepEqual(caseRow["version"], number(1)) ||
		text(contact, "value") != "synthetic@example.test" || text(outbox, "event") == "" ||
		strings.Contains(text(outbox, "event"), "example.test") || after[matrixPrimary{pendingIntakePK, ref}] != nil {
		t.Fatal("expected one sealed intake, case, contact, audit index and private outbox event")
	}
}

type matrixContractObject map[string]any

func (o matrixContractObject) field(name string) matrixContractObject {
	child, _ := o[name].(map[string]any)
	return child
}

func loadIntakeMatrixContract(t *testing.T) matrixContractObject {
	t.Helper()
	data, err := os.ReadFile("../openapi.fragment.json")
	if err != nil {
		t.Fatal(err)
	}
	var document matrixContractObject
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	operation := document.field("paths").field("/privacidad/solicitudes").field("post")
	responses := operation.field("responses")
	schemas := document.field("components").field("schemas")
	assertMatrixRequestContract(t, operation, schemas)
	receipt := schemas.field("IntakeReceipt")
	if receipt["additionalProperties"] != false || !reflect.DeepEqual(receipt["required"], []any{"status"}) ||
		!reflect.DeepEqual(receipt.field("properties").field("status")["enum"], []any{"RECEIVED"}) ||
		responses.field("202").field("content").field("application/json").field("schema")["$ref"] != "#/components/schemas/IntakeReceipt" {
		t.Fatal("OpenAPI receipt differs from the uniform T3 acknowledgment")
	}
	return responses
}

func assertMatrixRequestContract(t *testing.T, operation, schemas matrixContractObject) {
	t.Helper()
	parameters, _ := operation["parameters"].([]any)
	if len(parameters) != 1 {
		t.Fatal("OpenAPI must declare one intake parameter")
	}
	header, _ := parameters[0].(map[string]any)
	wantKey := matrixContractObject{
		"type": "string", "minLength": float64(16), "maxLength": float64(128),
		"pattern": "^[A-Za-z0-9_-]+$",
	}
	if header["name"] != "Idempotency-Key" || header["in"] != "header" || header["required"] != true ||
		!reflect.DeepEqual(matrixContractObject(header).field("schema"), wantKey) {
		t.Fatal("OpenAPI Idempotency-Key differs from the public intake grammar")
	}
	body := operation.field("requestBody")
	content := body.field("content")
	if body["required"] != true || len(content) != 1 ||
		!reflect.DeepEqual(content.field("application/json").field("schema"),
			matrixContractObject{"$ref": "#/components/schemas/IntakeInput"}) {
		t.Fatal("OpenAPI must require the JSON intake body")
	}
	input := schemas.field("IntakeInput")
	properties := input.field("properties")
	contact := properties.field("contactValue")
	if input["type"] != "object" || input["additionalProperties"] != false ||
		!reflect.DeepEqual(input["required"], []any{"right", "contactChannel", "contactValue"}) ||
		len(properties) != 3 ||
		!reflect.DeepEqual(properties.field("right"), matrixContractObject{"$ref": "#/components/schemas/Right"}) ||
		!reflect.DeepEqual(properties.field("contactChannel"), matrixContractObject{"type": "string", "enum": []any{"EMAIL"}}) ||
		contact["type"] != "string" || contact["format"] != "email" ||
		contact["maxLength"] != float64(254) || contact["x-max-utf8-bytes"] != float64(254) {
		t.Fatal("OpenAPI IntakeInput differs from the public body schema")
	}
	right := schemas.field("Right")
	if right["type"] != "string" || !reflect.DeepEqual(right["enum"],
		[]any{"ACCESS", "RECTIFICATION", "ERASURE", "OBJECTION", "PORTABILITY", "RESTRICTION"}) {
		t.Fatal("OpenAPI Right differs from the supported intake rights")
	}
}

func assertMatrixResponse(t *testing.T, responses matrixContractObject, seen map[string]bool, response *httptest.ResponseRecorder, status int) {
	t.Helper()
	if response == nil {
		t.Fatal("missing HTTP response")
	}
	if response.Code != status {
		t.Fatalf("HTTP status = %d, want %d", response.Code, status)
	}
	contract := responses.field(strconv.Itoa(status))
	headers := contract.field("headers")
	if headers.field("Cache-Control")["required"] != true ||
		headers.field("Cache-Control").field("schema")["const"] != "no-store" ||
		headers.field("X-Correlation-Id")["required"] != true ||
		headers.field("X-Correlation-Id").field("schema")["$ref"] != "#/components/schemas/OpaqueRef" ||
		contract.field("content").field("application/json") == nil {
		t.Fatal("OpenAPI response does not describe the public headers and media type")
	}
	correlation := response.Header().Get("X-Correlation-Id")
	id, err := ulid.ParseStrict(correlation)
	if err != nil || id.String() != correlation || seen[correlation] {
		t.Fatal("expected a fresh canonical correlation ULID")
	}
	seen[correlation] = true
	wantHeaders := http.Header{
		"Cache-Control": {"no-store"}, "Content-Type": {"application/json"}, "X-Correlation-Id": {correlation},
	}
	if !reflect.DeepEqual(response.Header(), wantHeaders) {
		t.Fatal("unexpected public response headers")
	}
	if status == http.StatusAccepted {
		if response.Body.String() != `{"status":"RECEIVED"}` {
			t.Fatal("unexpected public acknowledgment")
		}
		return
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal("expected JSON validation error")
	}
	if body["traceId"] != correlation || len(body) != 4 || strings.Contains(response.Body.String(), "example.test") {
		t.Fatal("expected a correlated private validation error")
	}
	schema := contract.field("content").field("application/json").field("schema")
	allOf, _ := schema["allOf"].([]any)
	if len(allOf) != 2 {
		t.Fatal("OpenAPI validation response is missing its error schemas")
	}
	base, _ := allOf[0].(map[string]any)
	restrictions, _ := allOf[1].(map[string]any)
	codes := matrixContractObject(restrictions).field("properties").field("code")["enum"]
	if base["$ref"] != "#/components/schemas/PrivacyError" ||
		!reflect.DeepEqual(codes, []any{"VALIDATION_ERROR", "INVALID_REQUEST_FORMAT"}) {
		t.Fatal("unexpected OpenAPI validation response schema")
	}
	if body["code"] != "VALIDATION_ERROR" && body["code"] != "INVALID_REQUEST_FORMAT" {
		t.Fatalf("unexpected validation error code %v", body["code"])
	}
	if message, ok := body["message"].(string); !ok || message == "" ||
		!reflect.DeepEqual(body["details"], map[string]any{}) {
		t.Fatal("expected a public message and empty validation details")
	}
}

func checkIntakeOpenAPI(t *testing.T, send intakeTransport) {
	responses := loadIntakeMatrixContract(t)
	now := time.UnixMilli(1800000000000).UTC()
	probe := &intakeMatrixClient{fault: "legacy-read", partitions: make(map[string]bool)}
	store, err := NewDynamoDB(probe, "unused")
	if err != nil {
		t.Fatal(err)
	}
	intake, err := domain.NewIntake(store, func() (time.Time, error) { return now, nil },
		func(privacy.Right, time.Time) domain.DeadlinePolicy { return domain.DeadlinePolicy{} },
		make([]byte, 32), func(privacy.Ref, privacy.Code) { t.Error("unexpected incident") })
	if err != nil {
		t.Fatal(err)
	}
	handler := requesthttp.NewIntakeHandler(intake)
	seen := make(map[string]bool)
	const earlyKey = "v1_malformed-suffix"
	for _, test := range []struct {
		key, body string
		status    int
	}{
		{earlyKey, matrixIntakeBody, http.StatusAccepted},
		{"v1_" + strings.Repeat("aA0_-", 2) + "AAA", matrixIntakeBody, http.StatusAccepted},
		{"v1_" + strings.Repeat("_", 125), matrixIntakeBody, http.StatusAccepted},
		{"v1_" + ulid.MustNew(ulid.Timestamp(now.Add(time.Millisecond)), nil).String(), matrixIntakeBody, http.StatusAccepted},
		{"", matrixIntakeBody, http.StatusBadRequest},
		{"v1_" + strings.Repeat("a", 12), matrixIntakeBody, http.StatusBadRequest},
		{"v1_" + strings.Repeat("a", 126), matrixIntakeBody, http.StatusBadRequest},
		{"v1_malformed!suffix", matrixIntakeBody, http.StatusBadRequest},
		{earlyKey, "", http.StatusBadRequest},
		{earlyKey, matrixIntakeBody + "{}", http.StatusBadRequest},
		{earlyKey, strings.Replace(matrixIntakeBody, "ACCESS", "UNKNOWN", 1), http.StatusBadRequest},
		{earlyKey, strings.Replace(matrixIntakeBody, "EMAIL", "SMS", 1), http.StatusBadRequest},
		{earlyKey, strings.Replace(matrixIntakeBody, "synthetic@example.test", "not-an-email", 1), http.StatusBadRequest},
		{earlyKey, strings.TrimSuffix(matrixIntakeBody, "}") + `,"unexpected":"value"}`, http.StatusBadRequest},
		{earlyKey, strings.TrimSuffix(matrixIntakeBody, "}") + `,"right":"ACCESS"}`, http.StatusBadRequest},
		{earlyKey, `{"right":"ACCESS","contactChannel":"EMAIL"}`, http.StatusBadRequest},
	} {
		assertMatrixResponse(t, responses, seen, send(t, context.Background(), handler, test.key, test.body), test.status)
	}

	if probe.reads.Load()+probe.reserves.Load()+probe.commits.Load() != 0 {
		t.Fatal("early discard reached DynamoDB")
	}
}
