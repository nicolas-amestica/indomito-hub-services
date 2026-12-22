package persistence

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

func producerCase(f deliveryFixture) item {
	current := f.current
	row := key(f.pk, "CASE")
	row["state"], row["version"] = stringValue(string(current.State)), number(current.Version)
	row["decision"], row["right"] = stringValue(string(current.Decision)), stringValue(string(current.Right))
	row["subject"], row["trip"] = stringValue(string(current.Scope.Subject)), stringValue(string(current.Scope.Trip))
	row["updatedAt"] = timestamp(current.UpdatedAt)
	return row
}

func TestPrivateDeliveryDecisionProducer(t *testing.T) {
	for _, scenario := range []string{"create", "neutral", "replay", "advance", "stale", "substitution", "missing authority", "expired", "late confirmation", "backend error"} {
		t.Run(scenario, func(t *testing.T) {
			mode, neutral := "SINGLE", scenario == "neutral"
			if neutral {
				mode = "NONE"
			}
			f := newDeliveryFixture(t, mode, neutral, 1)
			caseRow := producerCase(f)
			f.rows[deliveryRowIndex(caseRow)] = caseRow
			decisionIndex := deliveryRowIndex(f.decisionRow)
			delete(f.rows, decisionIndex)
			now := f.now
			switch scenario {
			case "missing authority":
				delete(f.rows, deliveryRowIndex(f.authority))
			case "expired":
				now = now.Add(time.Hour)
			case "replay":
				f.rows[decisionIndex] = f.decisionRow
			case "advance", "stale", "substitution":
				var previous privateDeliveryDecision
				decodeDeliveryFixture(t, f.decisionRow, &previous)
				previous.Channel = privacy.NewCorrelation().ID()
				if scenario != "substitution" {
					previous.ResponseVersion--
				}
				if scenario == "advance" {
					previous.Version--
				}
				f.rows[decisionIndex] = deliveryRow(t, f.decisionRow, previous)
			}
			calls := 0
			store, err := NewDynamoDBWithTransitionTime(testClient{
				get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
					return &dynamodb.GetItemOutput{Item: f.rows[deliveryRowIndex(in.Key)]}, nil
				},
				write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
					calls++
					if scenario == "backend error" {
						return nil, errors.New("synthetic private diagnostic")
					}
					writes := in.TransactItems
					guards := 3
					if neutral {
						guards++
					}
					if !reflect.DeepEqual(writes[guards-1].ConditionCheck.Key, key(f.pk, "CASE")) {
						t.Fatal("expected response, authority and CASE checks")
					}
					for _, write := range writes[:guards-1] {
						check := write.ConditionCheck
						if check == nil || !reflect.DeepEqual(check.ExpressionAttributeValues[":read"], f.rows[deliveryRowIndex(check.Key)]["payload"]) {
							t.Fatal("private source must be fenced by its exact payload")
						}
					}
					write := writes[len(writes)-1]
					if scenario == "replay" {
						if len(writes) != guards+2 || write.ConditionCheck == nil ||
							!reflect.DeepEqual(write.ConditionCheck.Key, deliveryDecisionKey(f.pk)) {
							t.Fatal("replay must check the decision and its proof without writing")
						}
						return &dynamodb.TransactWriteItemsOutput{}, nil
					}
					if calls == 1 {
						switch scenario {
						case "advance":
							if write.Update == nil {
								t.Fatal("expected a conditional update")
							}
							f.rows[decisionIndex] = maps.Clone(f.rows[decisionIndex])
							f.rows[decisionIndex]["payload"] = write.Update.ExpressionAttributeValues[":next"]
						default:
							if write.Put == nil || text(write.Put.Item, "SK") != "PRIVATE_DELIVERY_DECISION" {
								t.Fatal("expected a provisional private decision")
							}
							f.rows[decisionIndex] = write.Put.Item
						}
						if scenario == "late confirmation" {
							now = now.Add(time.Hour)
						}
					} else {
						if write.Put == nil || !strings.HasPrefix(text(write.Put.Item, "SK"), "PRIVATE_DELIVERY_CONFIRMATION#DECISION#") {
							t.Fatal("expected a separate decision confirmation")
						}
						f.rows[deliveryRowIndex(write.Put.Item)] = write.Put.Item
					}
					return &dynamodb.TransactWriteItemsOutput{}, nil
				},
			}, "test", func(context.Context) (time.Time, time.Time, error) { return now, now, nil })
			if err != nil {
				t.Fatal(err)
			}
			err = store.ProducePrivateDeliveryDecision(context.Background(), f.current.ID, f.current.Version, 3)
			var want error
			wantCalls := 2
			switch scenario {
			case "replay":
				wantCalls = 1
			case "backend error":
				want, wantCalls = privacy.Unavailable, 1
			case "late confirmation":
				want, wantCalls = privacy.Conflict, 1
			case "stale", "substitution":
				want, wantCalls = privacy.Conflict, 0
			case "missing authority", "expired":
				want, wantCalls = privacy.Conflict, 0
			}
			if err != want || calls != wantCalls {
				t.Fatalf("got %v with %d transactions, want %v with %d", err, calls, want, wantCalls)
			}
			switch scenario {
			case "create", "neutral":
				now = now.Add(time.Hour)
			case "late confirmation":
				if f.rows[decisionIndex] == nil {
					t.Fatal("test must persist the late provisional decision")
				}
				now = f.now
				if err := store.ProducePrivateDeliveryDecision(context.Background(), f.current.ID, f.current.Version, 3); err != privacy.Conflict {
					t.Fatalf("retry certified an earlier write: %v", err)
				}
			default:
				return
			}
			if err := store.ConsumePrivateResolution(context.Background(), f.current.ID, f.current.Version, 3); err != privacy.Conflict || calls != wantCalls {
				t.Fatalf("consumer must reject without writing, got %v with %d transactions", err, calls)
			}
		})
	}
}

func TestDynamoDBLocalPrivateDeliveryDecisionProducer(t *testing.T) {
	ctx, client, table := localDynamoTable(t)
	for _, race := range []string{"", "neutral", "active", "case", "response", "authority", "decision", "late decision", "late binding", "expired consumer"} {
		name := race
		if name == "" {
			name = "produce-consume-replay"
		}
		t.Run(name, func(t *testing.T) {
			neutral := race == "neutral" || race == "active"
			mode := "SINGLE"
			if neutral {
				mode = "NONE"
			}
			f := newDeliveryFixture(t, mode, neutral, 1)
			caseRow := producerCase(f)
			response := f.rows[deliveryRowIndex(key(f.pk, "DELIVERY_RESPONSE"))]
			put := func(row item) {
				t.Helper()
				if _, err := client.PutItem(ctx, &dynamodb.PutItemInput{TableName: &table, Item: row}); err != nil {
					t.Fatal(err)
				}
			}
			for index, row := range f.rows {
				if index != deliveryRowIndex(f.decisionRow) && !strings.HasPrefix(text(row, "SK"), "PRIVATE_DELIVERY_CONFIRMATION#") {
					put(row)
				}
			}
			put(caseRow)
			var backend DynamoClient = client
			now := f.now
			switch race {
			case "late decision", "late binding":
				backend = beforeDecisionWrite{DynamoClient: client, before: func(in *dynamodb.TransactWriteItemsInput) {
					last := in.TransactItems[len(in.TransactItems)-1]
					if (race == "late decision" && last.Put != nil && text(last.Put.Item, "SK") == "PRIVATE_DELIVERY_DECISION") ||
						(race == "late binding" && last.Update != nil && text(last.Update.Key, "SK") == "CASE") {
						now = now.Add(time.Hour)
					}
				}}
			case "case", "response", "authority", "decision", "active":
				backend = beforeDeliveryWrite{client, func() {
					switch race {
					case "case":
						changed := maps.Clone(caseRow)
						changed["version"] = number(f.current.Version + 1)
						put(changed)
					default:
						active := f.rows[deliveryRowIndex(key(f.pk, "DELIVERY_ACTIVE"))]
						source := map[string]item{"response": response, "authority": f.authority, "decision": f.decisionRow, "active": active}[race]
						changed := maps.Clone(source)
						changed["payload"] = stringValue("{}")
						put(changed)
					}
				}}
			}
			store, err := NewDynamoDBWithTransitionTime(backend, table, func(context.Context) (time.Time, time.Time, error) {
				return now, now, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			consume := func() error {
				return store.ConsumePrivateResolution(ctx, f.current.ID, f.current.Version, 3)
			}
			close := func(row item) error {
				coverage := coverageRevision{Revision: 10, ManifestVersion: 7, ResponseVersion: f.current.Version}
				_, err := store.closeDeliveryConditions(ctx, f.pk, f.current, row, coverage)
				return err
			}
			assertProvisional := func(row item, phase string) privateDeliveryDecision {
				t.Helper()
				var decision privateDeliveryDecision
				decodeDeliveryFixture(t, row, &decision)
				if !decision.hasEvidence() {
					t.Fatal("missing provisional decision token")
				}
				proof, err := store.get(ctx, decision.confirmationKey(f.pk, phase))
				if err != nil || len(proof) != 0 {
					t.Fatal("late write must have no durable confirmation")
				}
				return decision
			}
			produce := func() error {
				return store.ProducePrivateDeliveryDecision(ctx, f.current.ID, f.current.Version, 3)
			}
			err = produce()
			switch race {
			case "case", "response", "authority", "decision", "active":
				if err != privacy.Conflict {
					t.Fatalf("expected CAS conflict, got %v", err)
				}
				row, err := store.get(ctx, deliveryDecisionKey(f.pk))
				if err != nil || (race != "decision" && len(row) != 0) || (race == "decision" && text(row, "payload") != "{}") {
					t.Fatal("producer wrote a decision after a CAS loss")
				}
				return
			case "late decision":
				row, readErr := store.get(ctx, deliveryDecisionKey(f.pk))
				if err != privacy.Conflict || readErr != nil || len(row) == 0 {
					t.Fatal("the real late decision write must persist provisionally")
				}
				decision := assertProvisional(row, "DECISION")
				now = f.now // Prove that rejection depends on durable evidence, even with a fresh clock.
				if produce() != privacy.Conflict || consume() != privacy.Conflict || consume() != privacy.Conflict {
					t.Fatal("a late decision must stay provisional across retries")
				}
				unbound, err := store.get(ctx, key(f.pk, "CASE"))
				if err != nil || !reflect.DeepEqual(unbound, caseRow) || close(unbound) != privacy.Conflict {
					t.Fatal("a late decision was bound or available to CLOSE")
				}
				// Supply a matching CASE token to exercise CLOSE's decision confirmation check.
				maps.Copy(unbound, f.caseBinding)
				unbound["decisionBindingToken"] = stringValue(string(decision.Evidence.Token))
				if close(unbound) != privacy.Conflict {
					t.Fatal("a matching CASE token cannot confirm a late decision")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if race == "expired consumer" {
				now = now.Add(time.Hour)
				if err := store.ConsumePrivateResolution(ctx, f.current.ID, f.current.Version, 3); err != privacy.Conflict {
					t.Fatalf("expected expired authority conflict, got %v", err)
				}
				row, err := store.get(ctx, key(f.pk, "CASE"))
				if err != nil || unsigned(row, "decisionVersion") != 0 {
					t.Fatal("expired decision was bound")
				}
				return
			}
			if race == "late binding" {
				err := consume()
				row, readErr := store.get(ctx, key(f.pk, "CASE"))
				published, decisionErr := store.get(ctx, deliveryDecisionKey(f.pk))
				if err != privacy.Conflict || readErr != nil || decisionErr != nil {
					t.Fatal("expected a confirmed decision and a rejected late CASE write")
				}
				decision := assertProvisional(published, "BINDING")
				now = f.now
				if !decision.matchesConfirmedBinding(row) || close(row) != privacy.Conflict ||
					consume() != privacy.Conflict || produce() != privacy.Conflict {
					t.Fatal("a late binding must stay provisional for CLOSE and retries")
				}
				return
			}
			if err := store.ConsumePrivateResolution(ctx, f.current.ID, f.current.Version, 3); err != nil {
				t.Fatal(err)
			}
			published, err := store.get(ctx, deliveryDecisionKey(f.pk))
			if err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Second)
			if err := produce(); err != nil {
				t.Fatal(err)
			}
			replayed, err := store.get(ctx, deliveryDecisionKey(f.pk))
			if err != nil || !reflect.DeepEqual(published, replayed) {
				t.Fatal("exact replay must preserve the published evidence")
			}
			row, err := store.get(ctx, key(f.pk, "CASE"))
			var decision privateDeliveryDecision
			decodeDeliveryFixture(t, f.decisionRow, &decision)
			if err != nil || !decision.matchesCase(row) {
				t.Fatal("consumer did not bind the produced decision")
			}
			coverage := coverageRevision{Revision: 10, ManifestVersion: 7, ResponseVersion: f.current.Version}
			if _, err := store.closeDeliveryConditions(ctx, f.pk, f.current, row, coverage); err != nil {
				t.Fatalf("confirmed binding unavailable to CLOSE: %v", err)
			}
			if err := store.ConsumePrivateResolution(ctx, f.current.ID, f.current.Version, 3); err != nil {
				t.Fatalf("consumer replay: %v", err)
			}
			if neutral {
				return
			}
			var replacement deliveryResponse
			decodeDeliveryFixture(t, response, &replacement)
			replacement.Channel = privacy.NewCorrelation().ID()
			replacement.DecisionVersion++
			put(deliveryRow(t, response, replacement))
			if err := store.ProducePrivateDeliveryDecision(ctx, f.current.ID, f.current.Version, replacement.DecisionVersion); err != privacy.Conflict {
				t.Fatalf("expected same-response replacement to fail, got %v", err)
			}

			replacement.ResponseVersion++
			row["version"] = number(replacement.ResponseVersion)
			put(row)
			put(deliveryRow(t, response, replacement))
			if err := store.ProducePrivateDeliveryDecision(ctx, f.current.ID, replacement.ResponseVersion, replacement.DecisionVersion); err != nil {
				t.Fatal(err)
			}
			if err := store.ConsumePrivateResolution(ctx, f.current.ID, f.current.Version, 3); err != privacy.Conflict {
				t.Fatalf("expected stale notification to fail, got %v", err)
			}
			if err := store.ConsumePrivateResolution(ctx, f.current.ID, replacement.ResponseVersion, replacement.DecisionVersion); err != nil {
				t.Fatal(err)
			}
			row, err = store.get(ctx, key(f.pk, "CASE"))
			decision.ResponseVersion, decision.Version, decision.Channel = replacement.ResponseVersion, replacement.DecisionVersion, replacement.Channel
			if err != nil || !decision.matchesCase(row) {
				t.Fatal("consumer did not bind the newer response")
			}
		})
	}
}

type beforeDecisionWrite struct {
	DynamoClient
	before func(*dynamodb.TransactWriteItemsInput)
}

func (c beforeDecisionWrite) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	c.before(in)
	return c.DynamoClient.TransactWriteItems(ctx, in, options...)
}

func TestPrivateDeliveryBindingConfirmation(t *testing.T) {
	for _, scenario := range []string{"confirmed", "neutral", "late", "ambiguous", "invalid proof", "active replaced"} {
		t.Run(scenario, func(t *testing.T) {
			neutral := scenario == "neutral" || scenario == "active replaced"
			mode := "SINGLE"
			if neutral {
				mode = "NONE"
			}
			f := newDeliveryFixture(t, mode, neutral, 1)
			caseRow := producerCase(f)
			caseIndex := deliveryRowIndex(caseRow)
			f.rows[caseIndex] = caseRow
			delete(f.rows, deliveryRowIndex(f.decisionRow))
			now := f.now
			bindingWrites := 0
			client := testClient{
				get: func(in *dynamodb.GetItemInput) (*dynamodb.GetItemOutput, error) {
					return &dynamodb.GetItemOutput{Item: f.rows[deliveryRowIndex(in.Key)]}, nil
				},
				write: func(in *dynamodb.TransactWriteItemsInput) (*dynamodb.TransactWriteItemsOutput, error) {
					for _, action := range in.TransactItems {
						if action.Put != nil {
							row := action.Put.Item
							f.rows[deliveryRowIndex(row)] = row
						}
						if update := action.Update; update != nil {
							if text(update.Key, "SK") != "CASE" {
								t.Fatal("unexpected update")
							}
							bindingWrites++
							bound := maps.Clone(caseRow)
							maps.Copy(bound, f.caseBinding)
							bound["decisionBindingToken"] = update.ExpressionAttributeValues[":token"]
							f.rows[caseIndex] = bound
							switch scenario {
							case "late":
								now = now.Add(time.Hour)
							case "ambiguous":
								return nil, errors.New("synthetic private diagnostic")
							}
						}
					}
					return &dynamodb.TransactWriteItemsOutput{}, nil
				},
			}
			ctx := context.Background()
			store, err := NewDynamoDBWithTransitionTime(client, "test", func(context.Context) (time.Time, time.Time, error) {
				return now, now, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.ProducePrivateDeliveryDecision(ctx, f.current.ID, f.current.Version, 3); err != nil {
				t.Fatal(err)
			}
			consume := func() error {
				return store.ConsumePrivateResolution(ctx, f.current.ID, f.current.Version, 3)
			}
			want := error(nil)
			switch scenario {
			case "late":
				want = privacy.Conflict
			case "ambiguous":
				want = privacy.Unavailable
			}
			if err := consume(); err != want || bindingWrites != 1 {
				t.Fatalf("consume = %v, want %v, writes = %d", err, want, bindingWrites)
			}
			bound := f.rows[caseIndex]
			var decision privateDeliveryDecision
			decodeDeliveryFixture(t, f.rows[deliveryRowIndex(f.decisionRow)], &decision)
			if scenario == "invalid proof" {
				proofKey := decision.confirmationKey(f.pk, "BINDING")
				var proof deliveryConfirmation
				decodeDeliveryFixture(t, f.rows[deliveryRowIndex(proofKey)], &proof)
				proof.Digest[0] ^= 1
				f.rows[deliveryRowIndex(proofKey)] = deliveryRow(t, proofKey, proof)
			}
			if scenario == "active replaced" {
				var active activeDelivery
				decodeDeliveryFixture(t, f.active, &active)
				active.Generation++
				f.rows[deliveryRowIndex(f.active)] = deliveryRow(t, f.active, active)
			}
			if scenario != "confirmed" && scenario != "neutral" {
				want = privacy.Conflict
			}
			now = f.now
			coverage := coverageRevision{Revision: 10, ManifestVersion: 7, ResponseVersion: f.current.Version}
			if _, err := store.closeDeliveryConditions(ctx, f.pk, f.current, bound, coverage); err != want {
				t.Fatalf("CLOSE evidence = %v, want %v", err, want)
			}
			if err := consume(); err != want || bindingWrites != 1 {
				t.Fatalf("consumer replay = %v, want %v, writes = %d", err, want, bindingWrites)
			}
			if err := store.ProducePrivateDeliveryDecision(ctx, f.current.ID, f.current.Version, 3); err != want {
				t.Fatalf("producer replay = %v, want %v", err, want)
			}
		})
	}
}
