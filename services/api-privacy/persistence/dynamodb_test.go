package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

type testClient struct {
	get   func(*dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error)
	write func(*dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error)
}

func (c testClient) GetItem(_ context.Context, input *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return c.get(input)
}

func (c testClient) TransactWriteItems(_ context.Context, input *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return c.write(input)
}

func TestReadLegacyPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		row       item
		err       error
		versioned bool
		calls     int
		found     bool
	}{
		{name: "unverified legacy blocks fallback", row: item{"status": stringValue("COMMITTED")}, versioned: true, calls: 1, found: true},
		{name: "legacy miss", calls: 1},
		{name: "versioned fallback", versioned: true, calls: 2, found: true},
		{name: "unavailable inventory", err: errors.New("synthetic SDK error"), versioned: true, calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			store, err := NewDynamoDB(testClient{get: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
				calls++
				sk := "LEGACY"
				row := tc.row
				if calls == 2 {
					sk = "V1"
					row = item{"status": stringValue("PENDING")}
				}
				if !aws.ToBool(input.ConsistentRead) || text(input.Key, "SK") != sk ||
					!strings.HasPrefix(text(input.Key, "PK"), "IDEMPOTENCY#PUBLIC_INTAKE#") {
					t.Fatal("incorrect read scope, order or consistency")
				}
				return &dynamodb.GetItemOutput{Item: row}, tc.err
			}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			attempt, err := store.Read(context.Background(), domain.KeyID{1}, tc.versioned)
			if calls != tc.calls || (attempt != nil) != tc.found || (tc.err != nil && err != privacy.Unavailable) ||
				(tc.err == nil && err != nil) || (attempt != nil && attempt.Committed) {
				t.Fatalf("unexpected resolution: %d %v %v", calls, attempt, err)
			}
		})
	}
}

func TestReserveChecksBothNamespaces(t *testing.T) {
	store, err := NewDynamoDB(testClient{write: func(input *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
		writes := input.TransactItems
		if len(writes) != 2 || text(writes[0].ConditionCheck.Key, "SK") != "LEGACY" ||
			aws.ToString(writes[0].ConditionCheck.ConditionExpression) != "attribute_not_exists(PK)" ||
			text(writes[1].Put.Item, "SK") != "V1" || text(writes[1].Put.Item, "status") != "PENDING" ||
			aws.ToString(writes[1].Put.ConditionExpression) != "attribute_not_exists(PK)" {
			t.Fatal("missing atomic namespace guards")
		}
		return nil, &types.TransactionCanceledException{CancellationReasons: []types.CancellationReason{{Code: aws.String("ConditionalCheckFailed")}}}
	}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	attempt, _ := fixture(t)
	if err := store.Reserve(context.Background(), attempt); err != privacy.Conflict {
		t.Fatalf("expected conflict, got %v", err)
	}
}

func TestReserveRequiresExactPendingProofAfterUncertainWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		field   string
		value   types.AttributeValue
		failed  int
		wantErr error
	}{
		{name: "exact proof"},
		{name: "transient read failure", failed: 1},
		{name: "persistent read failure", failed: 2, wantErr: privacy.Unavailable},
		{name: "different fence", field: "fence", value: stringValue("other"), wantErr: privacy.Unavailable},
		{name: "different fingerprint", field: "fingerprint", value: &types.AttributeValueMemberB{Value: make([]byte, 32)}, wantErr: privacy.Unavailable},
		{name: "different time", field: "firstSeen", value: timestamp(time.Unix(1, 0)), wantErr: privacy.Unavailable},
		{name: "different version", field: "version", value: number(2), wantErr: privacy.Unavailable},
		{name: "committed", field: "status", value: stringValue("COMMITTED"), wantErr: privacy.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt, _ := fixture(t)
			lost := errors.New("synthetic transport failure")
			var row item
			var reads, writes int
			store, err := NewDynamoDB(testClient{
				write: func(input *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
					writes++
					row = input.TransactItems[1].Put.Item
					if tc.field != "" {
						row[tc.field] = tc.value
					}
					return nil, lost
				},
				get: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
					reads++
					if !aws.ToBool(input.ConsistentRead) || text(input.Key, "PK") != text(row, "PK") || text(input.Key, "SK") != "V1" {
						t.Fatal("reconciliation must read the exact V1 key consistently")
					}
					if reads <= tc.failed {
						return nil, lost
					}
					return &dynamodb.GetItemOutput{Item: row}, nil
				},
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Reserve(context.Background(), attempt); err != tc.wantErr {
				t.Fatalf("Reserve returned %v, want %v", err, tc.wantErr)
			}
			if writes != 1 || reads != min(tc.failed+1, 2) {
				t.Fatalf("unexpected reconciliation calls: %d writes, %d reads", writes, reads)
			}
			if tc.failed == 2 {
				if err := store.ConfirmPending(context.Background(), attempt); err != nil || writes != 1 || reads != 3 {
					t.Fatalf("original attempt did not reconcile read-only: %v, %d writes, %d reads", err, writes, reads)
				}
			}
		})
	}
}

func fixture(t *testing.T) (domain.Reservation, domain.Receipt) {
	t.Helper()
	now := time.UnixMilli(1800000000000).UTC()
	id, eventID := privacy.Ref(ulid.Make().String()), privacy.Ref(ulid.Make().String())
	event, err := privacy.NewAnonymousRequestEvent(eventID, id, privacy.NewCorrelation(), 1, privacy.DomainPrivacy, privacy.Success, now)
	if err != nil {
		t.Fatal(err)
	}
	return domain.Reservation{
			Key: domain.KeyID{1}, Fingerprint: [32]byte{2}, Fence: privacy.Ref(ulid.Make().String()), FirstSeen: now,
		}, domain.Receipt{
			ID: id, Request: privacy.RequestVersion{Right: privacy.Access, State: privacy.Received, Version: 1, ReceivedAt: now},
			ContactChannel: "EMAIL", ContactValue: "synthetic@example.test", Deadline: domain.Deadline{Escalate: true},
			EventID: eventID, Event: event,
		}
}

func TestCommitRequiresExactProofAfterUncertainWrite(t *testing.T) {
	for _, exact := range []bool{false, true} {
		attempt, receipt := fixture(t)
		fence := string(attempt.Fence)
		if !exact {
			fence = ulid.Make().String()
		}
		store, err := NewDynamoDB(testClient{
			write: func(input *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
				writes := input.TransactItems
				if len(writes) != 5 || text(writes[4].Put.Item, "eventRef") != string(receipt.EventID) || !strings.Contains(aws.ToString(writes[0].Update.ConditionExpression), "#version = :previous") ||
					text(writes[0].Update.ExpressionAttributeValues, ":fence") != string(attempt.Fence) ||
					writes[1].Put.Item["value"] != nil || text(writes[2].Put.Item, "value") != receipt.ContactValue ||
					strings.Contains(text(writes[3].Put.Item, "event"), receipt.ContactValue) {
					t.Fatal("missing CAS or contact isolation")
				}
				return nil, errors.New("synthetic lost response")
			},
			get: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
				if !aws.ToBool(input.ConsistentRead) {
					t.Fatal("proof must be read consistently")
				}
				return &dynamodb.GetItemOutput{Item: item{
					"status": stringValue("COMMITTED"), "version": number(2), "fence": stringValue(fence),
					"requestRef": stringValue(string(receipt.ID)), "firstSeen": timestamp(attempt.FirstSeen),
					"fingerprint": &types.AttributeValueMemberB{Value: attempt.Fingerprint[:]},
				}}, nil
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		err = store.Commit(context.Background(), attempt, receipt)
		if exact && err != nil || !exact && err != privacy.Unavailable {
			t.Fatalf("proof exact=%v: %v", exact, err)
		}
	}
}

type pendingQueryClient struct {
	testClient
	query func(*dynamodb.QueryInput) (*dynamodb.QueryOutput, error)
}

func (c pendingQueryClient) Query(_ context.Context, input *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return c.query(input)
}

func TestListPendingIntakes(t *testing.T) {
	const after privacy.Ref = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	const next privacy.Ref = "01ARZ3NDEKTSV4RRFFQ69G5FAW"
	calls := 0
	store, err := NewDynamoDB(pendingQueryClient{
		query: func(input *dynamodb.QueryInput) (*dynamodb.QueryOutput, error) {
			calls++
			if !aws.ToBool(input.ConsistentRead) || aws.ToInt32(input.Limit) != 1 ||
				aws.ToString(input.KeyConditionExpression) != "PK = :pk" ||
				text(input.ExpressionAttributeValues, ":pk") != pendingIntakePK ||
				text(input.ExclusiveStartKey, "PK") != pendingIntakePK ||
				text(input.ExclusiveStartKey, "SK") != string(after) ||
				aws.ToString(input.ProjectionExpression) != "SK" {
				t.Fatal("expected a bounded consistent query of internal references")
			}
			if calls == 2 {
				return nil, errors.New("synthetic query failure")
			}
			return &dynamodb.QueryOutput{
				Items:            []item{{"SK": stringValue(string(next))}},
				LastEvaluatedKey: key(pendingIntakePK, string(next)),
			}, nil
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, limit := range []int32{-1, 0, MaxPendingIntakePage + 1} {
		if _, _, err := store.ListPendingIntakes(ctx, "", limit); err != privacy.Invalid {
			t.Fatal("accepted an invalid page size")
		}
	}
	if _, _, err := store.ListPendingIntakes(ctx, "invalid", 1); err != privacy.Invalid || calls != 0 {
		t.Fatal("invalid pagination reached the database")
	}
	refs, cursor, err := store.ListPendingIntakes(ctx, after, 1)
	if err != nil || len(refs) != 1 || refs[0] != next || cursor != next {
		t.Fatal("incorrect references or continuation")
	}
	if refs, cursor, err := store.ListPendingIntakes(ctx, after, 1); err != privacy.Unavailable || refs != nil || cursor != "" {
		t.Fatal("query failure must return only the canonical error")
	}
}

func TestReconcileIntakeUsesOriginalDurableWork(t *testing.T) {
	ctx := context.Background()
	attempt, receipt := fixture(t)
	correlation := privacy.NewCorrelation()
	var snapshot item
	failedReads := 0
	store, err := NewDynamoDB(testClient{
		write: func(input *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			if len(input.TransactItems) != 4 {
				t.Fatal("reservation must persist private work in the same transaction")
			}
			pending := input.TransactItems[1].Put.Item
			if pending["contact"] != nil || text(pending, "reconciliationRef") != string(correlation.ID()) {
				t.Fatal("reservation must reference isolated work")
			}
			snapshot = input.TransactItems[2].Put.Item
			marker := input.TransactItems[3].Put.Item
			if len(marker) != 2 || text(marker, "PK") != pendingIntakePK || text(marker, "SK") != string(correlation.ID()) {
				t.Fatal("discovery marker must contain only its keys")
			}
			return nil, errors.New("synthetic lost reservation response")
		},
		get: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			failedReads++
			return nil, errors.New("synthetic read failure")
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Admit(ctx, attempt, receipt, correlation); err != privacy.Unavailable || failedReads != 2 {
		t.Fatalf("expected uncertain reservation after two failed reads: %v", err)
	}
	restarted, err := NewDynamoDB(testClient{
		get: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			if !aws.ToBool(input.ConsistentRead) || text(input.Key, "PK") != text(snapshot, "PK") {
				t.Fatal("expected consistent read by internal correlation")
			}
			return &dynamodb.GetItemOutput{Item: snapshot}, nil
		},
		write: func(input *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			writes := input.TransactItems
			if len(writes) != 7 || text(writes[6].Put.Item, "eventRef") != string(receipt.EventID) || aws.ToString(input.ClientRequestToken) != string(attempt.Fence) {
				t.Fatal("expected a single fenced commit of the original work")
			}
			update := writes[0].Update
			values := update.ExpressionAttributeValues
			if text(update.Key, "PK") != text(attemptKey(attempt.Key, "V1"), "PK") ||
				text(values, ":firstSeen") != timestamp(attempt.FirstSeen).Value ||
				text(values, ":request") != string(receipt.ID) ||
				text(values, ":ref") != string(correlation.ID()) ||
				text(writes[2].Put.Item, "value") != receipt.ContactValue ||
				text(writes[3].Put.Item, "SK") != string(receipt.EventID) ||
				!strings.Contains(aws.ToString(writes[4].Update.UpdateExpression), "REMOVE") ||
				text(writes[5].Delete.Key, "PK") != pendingIntakePK ||
				text(writes[5].Delete.Key, "SK") != string(correlation.ID()) {
				t.Fatal("recovery did not preserve the original work or clear its private copy")
			}
			return &dynamodb.TransactWriteItemsOutput{}, nil
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.ReconcileIntake(ctx, correlation.ID()); err != nil {
		t.Fatal(err)
	}
}

func TestTransitionRecoversOnlyItsCommittedCommand(t *testing.T) {
	now := time.Now().UTC().Add(-time.Minute)
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	id, actor, operation, evidence := ref(), ref(), ref(), ref()
	command := domain.TransitionInput{Type: domain.BeginVerification, ExpectedVersion: 1, EvidenceRef: evidence}
	receipt, err := json.Marshal(transitionEvidenceRecord{
		TransitionEvidence: domain.TransitionEvidence{
			Ref: evidence, RequestID: id, Type: command.Type, RequestVersion: 1,
		}, ExpiresAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	var decision, committed item
	var proofFailure string
	decisions, commits, replayChecks := 0, 0, 0
	client := testClient{
		get: func(input *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
			if !aws.ToBool(input.ConsistentRead) {
				t.Fatal("transition used an eventually consistent read")
			}
			var row item
			switch text(input.Key, "SK") {
			case "TRANSITION#BEGIN_VERIFICATION":
				row = item{"version": number(1)}
			case "CASE":
				row = item{"assignedTo": stringValue(string(actor)), "right": stringValue("ACCESS"),
					"state": stringValue("RECEIVED"), "version": number(1), "receivedAt": timestamp(now)}
				if committed != nil {
					row["state"], row["version"] = stringValue("VERIFYING"), number(2)
				}
			case "TRANSITION_EVIDENCE#" + string(evidence):
				row = item{"payload": stringValue(string(receipt))}
			case "TRANSITION_RESULT#2":
				row = committed
			default:
				if decision == nil || text(input.Key, "SK") != text(decision, "SK") {
					t.Fatal("unexpected lookup")
				}
				switch proofFailure {
				case "missing":
					row = nil
				case "different":
					row = item{"token": stringValue(string(ref()))}
				case "unreadable":
					return nil, errors.New("synthetic decision read failure")
				default:
					row = decision
				}
			}
			return &dynamodb.GetItemOutput{Item: row}, nil
		},
		write: func(input *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
			writes := input.TransactItems
			if len(writes) == 3 {
				replayChecks++
				if writes[0].ConditionCheck == nil || writes[1].ConditionCheck == nil || writes[2].ConditionCheck == nil {
					t.Fatal("replay must check permission, assignment and result without mutation")
				}
				return &dynamodb.TransactWriteItemsOutput{}, nil
			}
			if len(writes) == 4 && writes[1].ConditionCheck != nil && writes[2].Put != nil {
				decisions++
				decision = writes[2].Put.Item
				return nil, errors.New("synthetic decision reply loss")
			}
			commits++
			if len(writes) != 7 || text(writes[6].Put.Item, "eventRef") != text(writes[3].Put.Item, "SK") || writes[0].ConditionCheck == nil || writes[1].Update == nil ||
				writes[2].Put == nil || writes[3].Put == nil || writes[4].ConditionCheck == nil || writes[5].ConditionCheck == nil {
				t.Fatal("expected a single transaction with guards, case CAS, result and outbox")
			}
			committed = writes[2].Put.Item
			return nil, errors.New("synthetic SDK reply loss")
		},
	}
	store, err := NewDynamoDBWithTransitionTime(client, "test", syntheticTransitionTime)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(op privacy.Ref) (domain.RequestView, error) {
		return store.ApplyTransition(context.Background(), id, actor, op, command, privacy.NewCorrelation())
	}
	for _, tc := range []struct {
		name, proof   string
		before, after time.Duration
		uncertainty   time.Duration
		noSource      bool
		want          privacy.Code
		writes        int
	}{
		{name: "missing source", noSource: true, want: privacy.Unavailable},
		{name: "clock behind case", before: -time.Second, want: privacy.Unavailable},
		{name: "uncertain before write", uncertainty: 2 * time.Second, want: privacy.Unavailable},
		{name: "missing proof", proof: "missing", want: privacy.Unavailable, writes: 1},
		{name: "different proof", proof: "different", want: privacy.Unavailable, writes: 1},
		{name: "unreadable proof", proof: "unreadable", want: privacy.Unavailable, writes: 1},
		{name: "clock regressed after exact read", after: -time.Second, want: privacy.Unavailable, writes: 1},
		{name: "exact proof after expiry", after: time.Hour, want: privacy.Conflict, writes: 1},
		{name: "proof window crosses expiry", after: time.Hour - 100*time.Millisecond, uncertainty: 200 * time.Millisecond, want: privacy.Conflict, writes: 1},
		{name: "uncertain after exact read", after: time.Second, uncertainty: 2 * time.Second, want: privacy.Unavailable, writes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proofFailure = tc.proof
			decisions, decision = 0, nil
			samples := 0
			store.transitionTime = func(context.Context) (time.Time, time.Time, error) {
				samples++
				if samples == 1 {
					at := now.Add(tc.before)
					if tc.writes == 0 {
						return at, at.Add(tc.uncertainty), nil
					}
					return at, at, nil
				}
				at := now.Add(tc.after)
				return at, at.Add(tc.uncertainty), nil
			}
			if tc.noSource {
				store.transitionTime = nil
			}
			view, err := apply(operation)
			if err != tc.want || view != (domain.RequestView{}) || decisions != tc.writes || commits != 0 {
				t.Fatalf("view=%+v error=%v decisions=%d projections=%d", view, err, decisions, commits)
			}
		})
	}
	proofFailure = ""
	decisions, decision = 0, nil
	store.transitionTime = syntheticTransitionTime

	view, err := apply(operation)
	if err != nil || view.ReceivedAt != now.Round(0) || view.State != privacy.Verifying || view.Version != 2 {
		t.Fatalf("wrong sealed result: %v", err)
	}
	if replay, err := apply(operation); err != nil || replay != view {
		t.Fatalf("retry did not recover the original result: %v", err)
	}
	if view, err := apply(ref()); err != privacy.Conflict || view != (domain.RequestView{}) {
		t.Fatalf("returned another operation's result: %v", err)
	}
	if decisions != 1 || commits != 1 || replayChecks != 2 {
		t.Fatal("retry repeated an effect or skipped authorization")
	}
}
