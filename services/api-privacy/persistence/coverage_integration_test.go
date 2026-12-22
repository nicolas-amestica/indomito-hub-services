package persistence

import (
	"context"
	"encoding/json"
	"errors"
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

type coveragePublicationClient struct {
	DynamoClient
	beforePublish func([]types.TransactWriteItem)
	afterPublish  func([]types.TransactWriteItem) error
}

func (c coveragePublicationClient) TransactWriteItems(ctx context.Context, input *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if len(input.TransactItems) > 1 && c.beforePublish != nil {
		c.beforePublish(input.TransactItems)
	}
	output, err := c.DynamoClient.TransactWriteItems(ctx, input, options...)
	if err == nil && len(input.TransactItems) > 1 && c.afterPublish != nil {
		return nil, c.afterPublish(input.TransactItems)
	}
	return output, err
}

func (c coveragePublicationClient) TransactGetItems(ctx context.Context, input *dynamodb.TransactGetItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactGetItemsOutput, error) {
	return c.DynamoClient.(requestReadClient).TransactGetItems(ctx, input, options...)
}

func TestDynamoDBLocalCloseCoverage(t *testing.T) {
	ctx, client, table := localDynamoTable(t)
	store, err := NewDynamoDB(client, table)
	if err != nil {
		t.Fatal(err)
	}
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	id, actor := ref(), ref()
	pk := "REQUEST#" + string(id)
	caseKey := key(pk, "CASE")
	put := func(row item) {
		t.Helper()
		if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: row}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(primary item) item {
		t.Helper()
		row, err := store.get(ctx, primary)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	caseRow := key(pk, "CASE")
	caseRow["state"], caseRow["version"] = stringValue(string(privacy.Responded)), number(5)
	caseRow["right"], caseRow["assignedTo"] = stringValue(string(privacy.Access)), stringValue(string(actor))
	caseRow["receivedAt"], caseRow["updatedAt"] = timestamp(time.Now().Add(-time.Hour)), timestamp(time.Now())
	caseRow["decision"] = stringValue(string(domain.Fulfilled))
	put(caseRow)
	original := get(caseKey)
	permission := transitionPermissionKey(actor, domain.Close)
	permission["version"] = number(1)
	put(permission)

	input, err := domain.DecodeTransition(strings.NewReader(`{"type":"CLOSE","expectedVersion":5}`))
	if err != nil {
		t.Fatal(err)
	}
	assertCloseConflict := func() {
		t.Helper()
		view, err := store.ApplyTransition(ctx, id, actor, ref(), input, privacy.NewCorrelation())
		if err != privacy.Conflict || view != (domain.RequestView{}) {
			t.Fatalf("expected CLOSE conflict without projection, got %v", err)
		}
	}
	assertCloseConflict()

	legacy := coverageHead(pk)
	legacyPayload, err := json.Marshal(domain.CoverageManifest{RequestID: id, Right: privacy.Access, Version: 1, Complete: true})
	if err != nil {
		t.Fatal(err)
	}
	legacy["payload"] = stringValue(string(legacyPayload))
	put(legacy)
	current := decodeCase(id, original)
	assertPending := func() {
		t.Helper()
		if guards, _, err := store.closeCoverageConditions(ctx, pk, current); err != privacy.Conflict || len(guards) != 0 {
			t.Fatalf("expected pending coverage, got %d guards and %v", len(guards), err)
		}
	}
	assertPending()

	legacyCoverage, err := store.loadCoverage(ctx, pk, current)
	if err != nil || legacyCoverage.summary.Version != 1 {
		t.Fatalf("genuine legacy head was rejected: %v", err)
	}
	assertNoCAS := func(guards []types.TransactWriteItem, index int) {
		t.Helper()
		probe := key(pk, "LEGACY_CAS_PROBE")
		_, err := client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: append(guards, store.put(probe))})
		var canceled *types.TransactionCanceledException
		if !errors.As(err, &canceled) || len(canceled.CancellationReasons) != len(guards)+1 ||
			aws.ToString(canceled.CancellationReasons[index].Code) != "ConditionalCheckFailed" || len(get(probe)) != 0 {
			t.Fatalf("expected legacy CAS to fail at guard %d: %v", index, err)
		}
	}
	for field, value := range (item{"revision": number(1), "size": number(1), "digest": stringValue("partial")}) {
		partial := coverageHead(pk)
		partial["payload"], partial[field] = legacy["payload"], value
		put(partial)
		if _, err := store.loadCoverage(ctx, pk, current); err != privacy.Conflict {
			t.Fatalf("accepted partial legacy head (%s): %v", field, err)
		}
		assertNoCAS(store.coverageConditions(legacyCoverage), 0)
	}
	for _, invalid := range []string{
		strings.TrimSuffix(string(legacyPayload), "}") + `,"Complete":false}`,
		strings.Replace(string(legacyPayload), `"Complete":true`, `"complete":true`, 1),
		strings.Replace(string(legacyPayload), `"Complete":true`, `"Complete":null`, 1),
		strings.Replace(string(legacyPayload), `,"Complete":true`, "", 1),
		string(legacyPayload) + "{}",
	} {
		ambiguous := coverageHead(pk)
		ambiguous["payload"] = stringValue(invalid)
		put(ambiguous)
		if _, err := store.loadCoverage(ctx, pk, current); err != privacy.Conflict {
			t.Fatalf("accepted invalid legacy JSON: %v", err)
		}
	}
	put(legacy)

	inventory := domain.ApprovedInventory{RequestID: id, Right: privacy.Access, Version: 1}
	for _, category := range domain.CoverageCatalog() {
		inventory.Copies = append(inventory.Copies, domain.InventoryCopy{
			Key: ref(), Category: category, Version: 1, NoApplicableCopies: category.Owner == "infrastructure",
		})
	}
	// Multiple owners contribute enough copies that a reconciled snapshot
	// cannot fit into one DynamoDB item.
	for i := 0; i < 700; i++ {
		owner := []string{"privacy", "meet", "payment"}[i%3]
		inventory.Copies = append(inventory.Copies, domain.InventoryCopy{
			Key: ref(), Category: domain.CoverageCategory{Owner: owner, Class: "primary"}, Version: 1,
		})
	}
	incomplete := inventory
	incomplete.Copies = inventory.Copies[1:]
	if revision, err := store.PublishCoverageManifest(ctx, 0, 2, incomplete); err != nil || revision != 1 {
		t.Fatalf("publish partial inventory: %d %v", revision, err)
	}
	assertPending()
	versioned := get(coverageHead(pk))
	put(legacy)
	if _, err := store.ReadCoverageRevision(ctx, id); err != privacy.Conflict {
		t.Fatalf("downgraded head accepted despite history: %v", err)
	}
	assertNoCAS(store.coverageConditions(legacyCoverage), 1)
	if next, err := store.PublishCoverageManifest(ctx, 0, 2, incomplete); next != 0 || err != privacy.Conflict ||
		!reflect.DeepEqual(get(coverageHead(pk)), legacy) || len(get(coverageRevisionKey(pk, 2))) != 0 {
		t.Fatalf("legacy fallback allowed publication: %d %v", next, err)
	}
	put(versioned)

	inventory.Version++
	if revision, err := store.PublishCoverageManifest(ctx, 1, 3, inventory); err != nil || revision != 2 {
		t.Fatalf("publish full inventory: %d %v", revision, err)
	}
	assertPending()
	manifest, err := domain.BuildCoverageManifest(id, privacy.Access, 3, inventory)
	if err != nil {
		t.Fatal(err)
	}
	byOwner := make(map[string][]domain.CoverageResult)
	for _, binding := range manifest.ExpectedCopies(5) {
		status := domain.CoverageApplied
		if binding.Copy.NoApplicableCopies {
			status = domain.CoverageNotApplicable
		}
		evidence := domain.CoverageEvidence{Ref: ref(), Binding: binding, Status: status, Justification: domain.CoverageNoRelevantCopy}
		owner := binding.Copy.Category.Owner
		byOwner[owner] = append(byOwner[owner], domain.CoverageResult{Binding: binding, Status: status, EvidenceRef: evidence.Ref, Evidence: evidence})
	}

	type writeResult struct {
		revision uint64
		err      error
	}
	start := make(chan struct{})
	race := make(chan writeResult, 2)
	for _, owner := range []string{"privacy", "meet"} {
		go func(owner string) {
			<-start
			revision, err := store.RecordCoverageResults(ctx, id, 2, 3, 5, owner, byOwner[owner])
			race <- writeResult{revision, err}
		}(owner)
	}
	close(start)
	first, second := <-race, <-race
	if first.err != nil {
		first, second = second, first
	}
	if first.revision != 3 || first.err != nil || (second.err != privacy.Conflict && second.err != privacy.Unavailable) {
		t.Fatalf("expected one CAS winner: %+v %+v", first, second)
	}
	revision, err := store.ReadCoverageRevision(ctx, id)
	if err != nil || revision != 3 {
		t.Fatalf("read persisted revision: %d %v", revision, err)
	}
	if _, err := store.RecordCoverageResults(ctx, id, revision, 2, 5, "privacy", byOwner["privacy"]); err != privacy.Conflict {
		t.Fatalf("accepted obsolete manifest: %v", err)
	}
	if _, err := store.RecordCoverageResults(ctx, id, revision, 3, 4, "privacy", byOwner["privacy"]); err != privacy.Conflict {
		t.Fatalf("accepted obsolete response: %v", err)
	}
	if _, err := store.RecordCoverageResults(ctx, id, revision, 3, 5, "meet", byOwner["privacy"]); err != privacy.Conflict {
		t.Fatalf("accepted outcome from different owner: %v", err)
	}
	record := func(owner string, results []domain.CoverageResult) {
		t.Helper()
		next, err := store.RecordCoverageResults(ctx, id, revision, 3, 5, owner, results)
		if err != nil || next != revision+1 {
			t.Fatalf("record owner %s: revision %d, error %v", owner, next, err)
		}
		revision = next
	}
	for owner, results := range byOwner {
		if owner != "infrastructure" {
			record(owner, results)
		}
	}
	assertPending()

	exclusions := byOwner["infrastructure"]
	invalid := append([]domain.CoverageResult(nil), exclusions...)
	invalid[0].Evidence.Justification = "synthetic free-text marker"
	skBefore := get(coverageHead(pk))
	if _, err := store.RecordCoverageResults(ctx, id, revision, 3, 5, "infrastructure", invalid); err != privacy.Invalid {
		t.Fatalf("accepted free-text justification: %v", err)
	}
	if !reflect.DeepEqual(skBefore, get(coverageHead(pk))) {
		t.Fatal("invalid justification changed coverage")
	}
	record("infrastructure", exclusions[1:])
	assertPending()
	firstExclusion := exclusions[0]
	exclusions[0].Evidence.Binding.Copy.Version++
	record("infrastructure", exclusions)
	assertPending()
	exclusions[0] = firstExclusion
	exclusions[0].Evidence.Justification = ""
	record("infrastructure", exclusions)
	assertPending()
	exclusions[0] = firstExclusion
	record("infrastructure", exclusions)

	// Reload from a new adapter. A complete coverage snapshot passes its guard
	// while CLOSE remains blocked by the unimplemented delivery protocol.
	restarted, err := NewDynamoDB(client, table)
	if err != nil {
		t.Fatal(err)
	}
	head := get(coverageHead(pk))
	if unsigned(head, "size") <= 380*1024 {
		t.Fatal("the published snapshot did not exceed 380 KiB")
	}
	fragmentKey := coverageFragmentKey(pk, text(head, "digest"), 1)
	fragment := get(fragmentKey)
	if len(coverageFragment(fragment)) == 0 {
		t.Fatal("expected multiple stored fragments")
	}
	removeFragment := func(primary item) {
		t.Helper()
		if _, err := client.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &table, Key: primary}); err != nil {
			t.Fatal(err)
		}
	}
	removeFragment(fragmentKey)
	assertPending()
	broken := coverageFragmentKey(pk, text(head, "digest"), 1)
	data := append([]byte(nil), coverageFragment(fragment)...)
	data[0] ^= 1
	broken["fragment"] = &types.AttributeValueMemberB{Value: data}
	put(broken)
	assertPending()
	put(fragment)
	guards, _, err := restarted.closeCoverageConditions(ctx, pk, current)
	fragments := int((unsigned(head, "size") + coverageFragmentSize - 1) / coverageFragmentSize)
	if err != nil || len(guards) != 2+fragments {
		t.Fatalf("expected complete coverage guards: %d %v", len(guards), err)
	}
	if _, err := client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: guards}); err != nil {
		t.Fatalf("current coverage CAS: %v", err)
	}
	probe := key(pk, "COVERAGE_CAS_PROBE")
	for _, mutate := range []func(){func() { removeFragment(fragmentKey) }, func() { put(broken) }} {
		mutate()
		_, err := client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: append(guards, store.put(probe))})
		var canceled *types.TransactionCanceledException
		if !errors.As(err, &canceled) || len(canceled.CancellationReasons) != len(guards)+1 ||
			aws.ToString(canceled.CancellationReasons[3].Code) != "ConditionalCheckFailed" || len(get(probe)) != 0 {
			t.Fatalf("expected second fragment to fence CLOSE: %v", err)
		}
		put(fragment)
	}

	for _, mutatePrior := range []bool{true, false} {
		var damaged item
		hooked, err := NewDynamoDB(coveragePublicationClient{DynamoClient: client, beforePublish: func(writes []types.TransactWriteItem) {
			if mutatePrior {
				damaged = fragment
				put(broken)
				return
			}
			nextHead := writes[1].Put.Item
			primary := coverageFragmentKey(pk, text(nextHead, "digest"), 0)
			damaged = get(primary)
			removeFragment(primary)
		}}, table)
		if err != nil {
			t.Fatal(err)
		}
		next, err := hooked.RecordCoverageResults(ctx, id, revision, 3, 5, "infrastructure", exclusions)
		if next != 0 || err != privacy.Conflict || len(coverageFragment(damaged)) == 0 ||
			!reflect.DeepEqual(head, get(coverageHead(pk))) || len(get(coverageRevisionKey(pk, revision+1))) != 0 {
			t.Fatalf("fragment mutation (prior=%t) did not fence publication: %d %v", mutatePrior, next, err)
		}
		put(damaged)
	}
	for _, mode := range []string{"exact", "missing fragment", "altered fragment", "partial history"} {
		var originalRow item
		hooked, err := NewDynamoDB(coveragePublicationClient{DynamoClient: client, afterPublish: func(writes []types.TransactWriteItem) error {
			nextHead := writes[1].Put.Item
			primary := coverageFragmentKey(pk, text(nextHead, "digest"), 1)
			if mode == "partial history" {
				primary = coverageRevisionKey(pk, revision+1)
			}
			originalRow = get(primary)
			switch mode {
			case "missing fragment":
				removeFragment(primary)
			case "altered fragment":
				data := append([]byte(nil), coverageFragment(originalRow)...)
				if len(data) == 0 {
					t.Fatal("missing fragment in fixture")
				}
				data[0] ^= 1
				primary["fragment"] = &types.AttributeValueMemberB{Value: data}
				put(primary)
			case "partial history":
				primary["revision"], primary["digest"] = originalRow["revision"], originalRow["digest"]
				put(primary)
			}
			return errors.New("synthetic lost publication response")
		}}, table)
		if err != nil {
			t.Fatal(err)
		}
		next, err := hooked.RecordCoverageResults(ctx, id, revision, 3, 5, "infrastructure", exclusions)
		if mode == "exact" {
			if next != revision+1 || err != nil {
				t.Fatalf("exact snapshot did not confirm publication: %d %v", next, err)
			}
		} else {
			if next != 0 || err != privacy.Unavailable || len(originalRow) == 0 {
				t.Fatalf("unverifiable snapshot (%s) confirmed publication: %d %v", mode, next, err)
			}
			put(originalRow)
		}
		revision++
		if got, err := store.ReadCoverageRevision(ctx, id); got != revision || err != nil {
			t.Fatalf("committed revision could not be read after confirmation probe: %d %v", got, err)
		}
	}

	assertCloseConflict()
	record("infrastructure", nil)
	assertPending()

	// Mimic a future terminal CAS by trying an unrelated marker write with
	// the previously obtained conditions. A coverage change must fence it.
	_, err = client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: append(guards, store.put(probe)),
	})
	var canceled *types.TransactionCanceledException
	// The coverage head is the first guard and was advanced by record.
	if !errors.As(err, &canceled) || len(canceled.CancellationReasons) != len(guards)+1 ||
		aws.ToString(canceled.CancellationReasons[0].Code) != "ConditionalCheckFailed" {
		t.Fatalf("expected stale coverage head to cancel the transaction: %v", err)
	}
	if len(get(probe)) != 0 {
		t.Fatal("stale coverage CAS wrote the probe")
	}
	if !reflect.DeepEqual(original, get(caseKey)) || len(get(key(pk, "TRANSITION_RESULT#6"))) != 0 ||
		len(get(key(pk, "TRANSITION_DECISION"))) != 0 || len(get(coverageRevisionKey(pk, 1))) == 0 {
		t.Fatal("coverage validation changed the case or lost history")
	}
	outbox, err := client.Query(ctx, &dynamodb.QueryInput{
		TableName: &table, ConsistentRead: aws.Bool(true),
		KeyConditionExpression:    aws.String("PK = :pk"),
		ExpressionAttributeValues: item{":pk": stringValue("OUTBOX#PRIVACY")},
	})
	if err != nil || len(outbox.Items) != 0 {
		t.Fatalf("expected no close outbox events, got %v", err)
	}
}
