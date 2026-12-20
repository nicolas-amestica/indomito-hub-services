package persistence

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

type loseReserveResponse struct {
	DynamoClient
	fence            string
	failConfirmation bool
	failedReads      int
}

func (c *loseReserveResponse) TransactWriteItems(ctx context.Context, input *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	out, err := c.DynamoClient.TransactWriteItems(ctx, input, options...)
	if err == nil && strings.HasPrefix(aws.ToString(input.ClientRequestToken), "reserve-") {
		c.fence = text(input.TransactItems[1].Put.Item, "fence")
		return nil, errors.New("synthetic response loss after durable reservation")
	}
	return out, err
}

func (c *loseReserveResponse) GetItem(ctx context.Context, input *dynamodb.GetItemInput, options ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if c.failConfirmation && c.fence != "" && c.failedReads < 2 && text(input.Key, "SK") == "V1" {
		c.failedReads++
		return nil, errors.New("synthetic confirmation failure")
	}
	return c.DynamoClient.GetItem(ctx, input, options...)
}

func localEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Port() == "" ||
		u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	addr, err := netip.ParseAddr(u.Hostname())
	return err == nil && addr.IsLoopback() && addr.Zone() == ""
}

func TestDynamoDBLocalEndpointGuard(t *testing.T) {
	for _, address := range []string{"http://127.0.0.1:8000", "http://[::1]:8000"} {
		if !localEndpoint(address) {
			t.Fatal("loopback rejected")
		}
	}
	for _, address := range []string{"https://127.0.0.1:8000", "http://localhost:8000", "http://127.0.0.1@external.test:8000",
		"http://192.0.2.1:8000", "http://127.0.0.1:8000/proxy", "http://localhost:8000?endpoint=external.test"} {
		if localEndpoint(address) {
			t.Fatal("nonlocal or ambiguous endpoint accepted")
		}
	}
}

func localDynamoTable(t *testing.T) (context.Context, *dynamodb.Client, string) {
	t.Helper()
	endpoint := os.Getenv("DYNAMODB_LOCAL_ENDPOINT")
	if endpoint == "" {
		t.Skip("DYNAMODB_LOCAL_ENDPOINT is unset")
	}
	if !localEndpoint(endpoint) {
		t.Fatal("DYNAMODB_LOCAL_ENDPOINT must be an HTTP loopback IP and port")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	// No proxy, credential discovery or redirects. Independently constrain
	// the dialer to the configured endpoint.
	target, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal("invalid local endpoint")
	}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != target.Host {
			return nil, privacy.Unavailable
		}
		return dialer.DialContext(ctx, network, address)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	client := dynamodb.New(dynamodb.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(endpoint),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "local", SecretAccessKey: "local", Source: "DynamoDB Local fixture"}, nil
		}),
		HTTPClient: &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	})
	table := "privacy_test_" + ulid.Make().String()
	_, err = client.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName: &table, BillingMode: types.BillingModePayPerRequest,
		AttributeDefinitions: []types.AttributeDefinition{{AttributeName: aws.String("PK"), AttributeType: types.ScalarAttributeTypeS}, {AttributeName: aws.String("SK"), AttributeType: types.ScalarAttributeTypeS}},
		KeySchema:            []types.KeySchemaElement{{AttributeName: aws.String("PK"), KeyType: types.KeyTypeHash}, {AttributeName: aws.String("SK"), KeyType: types.KeyTypeRange}},
	})
	if err != nil {
		t.Fatalf("create local test table: %v", err)
	}
	if err := dynamodb.NewTableExistsWaiter(client).Wait(ctx, &dynamodb.DescribeTableInput{TableName: &table}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := client.DeleteTable(cleanupCtx, &dynamodb.DeleteTableInput{TableName: &table}); err != nil {
			t.Error("could not remove local test table")
		}
	})
	return ctx, client, table
}

func TestDynamoDBLocalIntake(t *testing.T) {
	ctx, client, table := localDynamoTable(t)
	store, err := NewDynamoDB(client, table)
	if err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(1800000000000).UTC()
	id, err := ulid.New(ulid.Timestamp(now), nil)
	if err != nil {
		t.Fatal(err)
	}
	rawKey := "v1_" + id.String()
	keyID := domain.KeyID(sha256.Sum256([]byte(rawKey)))

	losingClient := &loseReserveResponse{DynamoClient: client}
	recoveringStore, err := NewDynamoDB(losingClient, table)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := domain.NewIntake(recoveringStore, func() (time.Time, error) { return now, nil },
		func(privacy.Right, time.Time) domain.DeadlinePolicy {
			return domain.DeadlinePolicy{Version: 1, DueAfter: 48 * time.Hour, AlertAfter: 24 * time.Hour}
		},
		make([]byte, 32), func(privacy.Ref, privacy.Code) {})
	if err != nil {
		t.Fatal(err)
	}

	submit := func(contact string) {
		if err := svc.Submit(ctx, domain.IntakeInput{Right: privacy.Access, ContactChannel: "EMAIL", ContactValue: contact}, rawKey, privacy.NewCorrelation()); err != nil {
			t.Error(err)
		}
	}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() { submit("synthetic@example.test") })
	}
	group.Wait()
	submit("other@example.test")

	row, err := store.get(ctx, attemptKey(keyID, "V1"))
	if err != nil || text(row, "status") != "COMMITTED" || text(row, "firstSeen") != now.Format(time.RFC3339Nano) {
		t.Fatal("missing sealed reservation or altered t0")
	}
	if losingClient.fence == "" || text(row, "fence") != losingClient.fence {
		t.Fatal("reservation was not recovered using its original fence")
	}
	ref := text(row, "requestRef")
	request, err := store.get(ctx, key("REQUEST#"+ref, "CASE"))
	version, _ := request["version"].(*types.AttributeValueMemberN)
	if err != nil || text(request, "state") != "RECEIVED" || version == nil || version.Value != "1" ||
		text(request, "dueAt") != now.Add(48*time.Hour).Format(time.RFC3339Nano) || request["value"] != nil {
		t.Fatal("incorrect initial case")
	}
	contact, err := store.get(ctx, key("CONTACT#"+ref, "DECLARED"))
	if err != nil || text(contact, "value") != "synthetic@example.test" {
		t.Fatal("missing or overwritten declared contact")
	}

	stale, staleReceipt := fixture(t)
	stale.Key = domain.KeyID{9}
	if err := store.Reserve(ctx, stale); err != nil {
		t.Fatal(err)
	}
	stale.Fence = privacy.Ref(ulid.Make().String())
	if err := store.Commit(ctx, stale, staleReceipt); err != privacy.Unavailable {
		t.Fatalf("wrong fence was accepted: %v", err)
	}
	missing, err := store.get(ctx, key("REQUEST#"+string(staleReceipt.ID), "CASE"))
	if err != nil || len(missing) != 0 {
		t.Fatal("failed CAS created a case")
	}

	events, err := client.Query(ctx, &dynamodb.QueryInput{
		TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
		ExpressionAttributeValues: item{":pk": stringValue("OUTBOX#PRIVACY")},
	})
	if err != nil || len(events.Items) != 1 || strings.Contains(text(events.Items[0], "event"), "example.test") ||
		!strings.Contains(text(events.Items[0], "event"), string(privacy.RequestReceived)) {
		t.Fatal("expected one anonymous intake event without contact data")
	}

	id, err = ulid.New(ulid.Timestamp(now.Add(time.Millisecond)), nil)
	if err != nil {
		t.Fatal(err)
	}
	rawKey = "v1_" + id.String()
	keyID = domain.KeyID(sha256.Sum256([]byte(rawKey)))
	now = now.Add(time.Millisecond)
	originalTime := now
	correlation := privacy.NewCorrelation()
	losingClient = &loseReserveResponse{DynamoClient: client, failConfirmation: true}
	recoveringStore, err = NewDynamoDB(losingClient, table)
	if err != nil {
		t.Fatal(err)
	}
	svc, err = domain.NewIntake(recoveringStore, func() (time.Time, error) { return now, nil },
		func(privacy.Right, time.Time) domain.DeadlinePolicy {
			return domain.DeadlinePolicy{Version: 3, DueAfter: 72 * time.Hour, AlertAfter: 48 * time.Hour}
		}, make([]byte, 32), func(privacy.Ref, privacy.Code) {})
	if err != nil {
		t.Fatal(err)
	}
	input := domain.IntakeInput{Right: privacy.Access, ContactChannel: "EMAIL", ContactValue: "restart@example.test"}
	if err := svc.Submit(ctx, input, rawKey, correlation); err != nil {
		t.Fatal(err)
	}
	if losingClient.failedReads != 2 {
		t.Fatal("Submit did not lose both confirmation reads")
	}
	row, err = store.get(ctx, attemptKey(keyID, "V1"))
	if err != nil || text(row, "status") != "PENDING" || text(row, "fence") != losingClient.fence ||
		row["contact"] != nil || row["value"] != nil {
		t.Fatal("expected an isolated pending reservation")
	}
	originalFence := losingClient.fence
	// A second uncertain submission makes discovery cross a page boundary.
	id[15]++
	secondKey := "v1_" + id.String()
	secondKeyID := domain.KeyID(sha256.Sum256([]byte(secondKey)))
	losingClient.fence = ""
	losingClient.failedReads = 0
	if err := svc.Submit(ctx, input, secondKey, privacy.NewCorrelation()); err != nil {
		t.Fatal(err)
	}
	if losingClient.failedReads != 2 || losingClient.fence == "" || losingClient.fence == originalFence {
		t.Fatal("expected both confirmation reads to fail after the second reservation obtained its own fence")
	}
	secondRow, err := store.get(ctx, attemptKey(secondKeyID, "V1"))
	if err != nil || text(secondRow, "status") != "PENDING" || text(secondRow, "fence") != losingClient.fence {
		t.Fatal("expected a second durable pending reservation with its own fence")
	}
	now = now.Add(48 * time.Hour)
	submit("different@example.test")
	row, err = store.get(ctx, attemptKey(keyID, "V1"))
	if err != nil || text(row, "status") != "PENDING" {
		t.Fatal("public replay changed the pending reservation")
	}

	// A fresh adapter starts without any correlation from the incident sink.
	restarted, err := NewDynamoDB(client, table)
	if err != nil {
		t.Fatal(err)
	}
	page, cursor, err := restarted.ListPendingIntakes(ctx, "", 1)
	if err != nil || len(page) != 1 || cursor != page[0] {
		t.Fatal("expected a full page and a continuation")
	}
	reconcile := func(ref privacy.Ref) {
		t.Helper()
		for range 8 {
			group.Go(func() {
				if err := restarted.ReconcileIntake(ctx, ref); err != nil && err != privacy.Unavailable {
					t.Error(err)
				}
			})
		}
		group.Wait()
		if err := restarted.ReconcileIntake(ctx, ref); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(page[0])
	page, _, err = restarted.ListPendingIntakes(ctx, cursor, 1)
	if err != nil || len(page) != 1 || page[0] <= cursor {
		t.Fatal("expected the next page after deleting the preceding marker")
	}
	reconcile(page[0])
	page, cursor, err = restarted.ListPendingIntakes(ctx, "", 1)
	if err != nil || len(page) != 0 || cursor != "" {
		t.Fatal("recovery must remove all committed markers")
	}
	row, err = restarted.get(ctx, attemptKey(keyID, "V1"))
	if err != nil || text(row, "status") != "COMMITTED" || text(row, "fence") != originalFence ||
		text(row, "firstSeen") != originalTime.Format(time.RFC3339Nano) {
		t.Fatal("recovery did not seal the original reservation")
	}
	ref = text(row, "requestRef")
	request, err = restarted.get(ctx, key("REQUEST#"+ref, "CASE"))
	policyVersion, _ := request["deadlinePolicyVersion"].(*types.AttributeValueMemberN)
	if err != nil || text(request, "receivedAt") != originalTime.Format(time.RFC3339Nano) ||
		text(request, "dueAt") != originalTime.Add(72*time.Hour).Format(time.RFC3339Nano) ||
		text(request, "alertAt") != originalTime.Add(48*time.Hour).Format(time.RFC3339Nano) ||
		policyVersion == nil || policyVersion.Value != "3" || request["value"] != nil {
		t.Fatal("recovery changed the deadline, receipt time or contact isolation")
	}
	contact, err = restarted.get(ctx, key("CONTACT#"+ref, "DECLARED"))
	if err != nil || text(contact, "value") != input.ContactValue {
		t.Fatal("recovery changed the original contact")
	}
	private, err := restarted.get(ctx, reconciliationKey(correlation.ID()))
	if err != nil || text(private, "status") != "COMMITTED" || private["contact"] != nil {
		t.Fatal("recovery retained a duplicate contact")
	}
	events, err = client.Query(ctx, &dynamodb.QueryInput{
		TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
		ExpressionAttributeValues: item{":pk": stringValue("OUTBOX#PRIVACY")},
	})
	if err != nil || len(events.Items) != 3 {
		t.Fatal("expected one event per reservation")
	}
	matches := 0
	for _, event := range events.Items {
		payload := text(event, "event")
		if strings.Contains(payload, "example.test") {
			t.Fatal("event exposed private contact")
		}
		if strings.Contains(payload, string(correlation.ID())) && strings.Contains(payload, ref) {
			matches++
		}
	}
	if matches != 1 {
		t.Fatal("expected one event with the original correlation and case")
	}
}
