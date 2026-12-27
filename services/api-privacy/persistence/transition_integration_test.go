package persistence

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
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
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

type transitionClient struct {
	DynamoClient
	beforeProjection  func()
	lateDecision      item
	loseReply         bool
	loseDecisionReply bool
	decisionExpiry    time.Time
	blockReads        bool
	written           bool
}

func (c *transitionClient) TransactWriteItems(ctx context.Context, input *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	projection := input.TransactItems[1].Update != nil
	if projection && c.beforeProjection != nil {
		c.beforeProjection()
	}
	if c.lateDecision != nil && input.TransactItems[2].Put != nil && !projection {
		<-ctx.Done()
		time.Sleep(time.Until(c.decisionExpiry))
		maps.Copy(c.lateDecision, input.TransactItems[2].Put.Item)
		ctx = context.WithoutCancel(ctx)
	}
	out, err := c.DynamoClient.TransactWriteItems(ctx, input, options...)
	if err == nil && (c.loseReply && projection || c.loseDecisionReply && !projection && input.TransactItems[2].Put != nil) {
		c.written = true
		return nil, errors.New("synthetic transition reply loss")
	}
	return out, err
}

func (c *transitionClient) GetItem(ctx context.Context, input *dynamodb.GetItemInput, options ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if c.written && c.blockReads {
		return nil, errors.New("synthetic confirmation failure")
	}
	return c.DynamoClient.GetItem(ctx, input, options...)
}

func syntheticTransitionTime(context.Context) (time.Time, time.Time, error) {
	now := time.Now().UTC()
	return now, now, nil
}

func TestDynamoDBLocalTransitions(t *testing.T) {
	ctx, client, table := localDynamoTable(t)
	store, err := NewDynamoDBWithTransitionTime(client, table, syntheticTransitionTime)
	if err != nil {
		t.Fatal(err)
	}
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Millisecond)
	svc, err := domain.NewIntake(store, func() (time.Time, error) { return now, nil },
		func(privacy.Right, time.Time) domain.DeadlinePolicy {
			return domain.DeadlinePolicy{Version: 2, DueAfter: 48 * time.Hour, AlertAfter: 24 * time.Hour}
		}, make([]byte, 32), func(privacy.Ref, privacy.Code) {})
	if err != nil {
		t.Fatal(err)
	}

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
	payload := func(primary item, record any) item {
		t.Helper()
		row := maps.Clone(primary)
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		row["payload"] = stringValue(string(data))
		return row
	}
	actor, claimant := ref(), ref()
	session := domain.ReadSession{Actor: actor, ID: ref(), Version: 1, Kind: domain.ReadOperator}
	credential := key("READ_SESSION#"+string(session.ID), "CURRENT")
	credential["actor"] = stringValue(string(actor))
	permission := key("ACTOR#"+string(actor), "READ_PERMISSION")
	for _, row := range []item{credential, permission} {
		row["kind"], row["version"] = stringValue(string(session.Kind)), number(session.Version)
		row["expiresAt"] = timestamp(now.Add(time.Hour))
		put(row)
	}
	scope := privacy.Scope{Subject: ref(), Trip: ref()}
	authority := privacy.AuthorityRecord{
		Actor: claimant, Scope: scope, Kind: privacy.LegalRepresentative, Version: 1, Evidence: ref(),
		ValidFrom: now, ExpiresAt: now.Add(time.Hour), Rights: []privacy.Right{privacy.Access},
		Purposes: []privacy.Purpose{},
	}
	authorityKey := transitionAuthorityKey(domain.RequestSnapshot{Claimant: claimant, Scope: scope})
	put(payload(authorityKey, authority))
	for _, action := range []domain.TransitionType{domain.BeginVerification, domain.Verify, domain.Start, domain.Deny, domain.DenyUnverified} {
		row := transitionPermissionKey(actor, action)
		row["version"] = number(1)
		put(row)
	}

	type testCase struct {
		id privacy.Ref
		pk string
	}
	intake := func(versioned bool) testCase {
		t.Helper()
		issued, err := ulid.New(ulid.Timestamp(now), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		rawKey := "v1_" + issued.String()
		err = svc.Submit(ctx, domain.IntakeInput{Right: privacy.Access, ContactChannel: "EMAIL", ContactValue: "synthetic@example.test"}, rawKey, privacy.NewCorrelation())
		if err != nil {
			t.Fatal(err)
		}
		attempt := get(attemptKey(domain.KeyID(sha256.Sum256([]byte(rawKey))), "V1"))
		id := privacy.Ref(text(attempt, "requestRef"))
		if id == "" {
			t.Fatal("intake did not create a case")
		}
		pk := "REQUEST#" + string(id)
		row := get(key(pk, "CASE"))
		row["assignedTo"], row["claimant"] = stringValue(string(actor)), stringValue(string(claimant))
		row["subject"], row["trip"] = stringValue(string(scope.Subject)), stringValue(string(scope.Trip))
		put(row)
		if versioned {
			inventory := domain.ApprovedInventory{RequestID: id, Right: privacy.Access, Version: 1}
			for _, category := range domain.CoverageCatalog() {
				inventory.Copies = append(inventory.Copies, domain.InventoryCopy{Key: ref(), Category: category, Version: 1})
			}
			if revision, err := store.PublishCoverageManifest(ctx, 0, 1, inventory); err != nil || revision != 1 {
				t.Fatalf("publish versioned inventory: %d %v", revision, err)
			}
		} else {
			put(payload(key(pk, "COVERAGE_MANIFEST"), domain.CoverageManifest{RequestID: id, Right: privacy.Access, Version: 1, Complete: true}))
		}
		return testCase{id, pk}
	}
	inputFor := func(c testCase, action domain.TransitionType, version uint64) domain.TransitionInput {
		t.Helper()
		input := domain.TransitionInput{Type: action, ExpectedVersion: version, EvidenceRef: ref()}
		put(payload(key(c.pk, "TRANSITION_EVIDENCE#"+string(input.EvidenceRef)), transitionEvidenceRecord{
			TransitionEvidence: domain.TransitionEvidence{
				Ref: input.EvidenceRef, Type: action, RequestID: c.id, RequestVersion: version,
				ManifestVersion: 1, AuthorityVersion: 1, IdentityVerified: true, DenialCovered: true, NeutralResponse: true,
			}, ExpiresAt: now.Add(time.Hour),
		}))
		return input
	}
	apply := func(s *DynamoDB, c testCase, command domain.TransitionInput, op privacy.Ref) (domain.RequestView, error) {
		return s.ApplyTransition(ctx, c.id, actor, op, command, privacy.NewCorrelation())
	}
	requireSuccess := func(c testCase, action domain.TransitionType, version uint64, state privacy.RequestState, decision domain.Decision) {
		t.Helper()
		view, err := apply(store, c, inputFor(c, action, version), ref())
		if err != nil || view.Version != version+1 || view.State != state || view.Decision != decision || !view.ReceivedAt.Equal(now) {
			t.Fatalf("unexpected transition result for %s: %v", action, err)
		}
	}
	checkUndecidedRead := func(c testCase, state privacy.RequestState, version uint64) {
		t.Helper()
		view, err := store.ReadRequest(ctx, c.id, session)
		if err != nil || view.State != state || view.Version != version || view.Decision != "" || !view.ReceivedAt.Equal(now) {
			t.Fatalf("read after transition to %s: unexpected projection or error %v", state, err)
		}
		data, err := json.Marshal(view)
		var fields map[string]json.RawMessage
		if err != nil || json.Unmarshal(data, &fields) != nil || fields["decision"] != nil {
			t.Fatalf("read after transition to %s must omit decision from JSON", state)
		}
	}

	c := intake(false)
	primary := key(c.pk, "CASE")
	initial := get(primary)
	begin := inputFor(c, domain.BeginVerification, 1)
	first, second := ref(), ref()
	if _, err := store.ApplyTransition(ctx, c.id, ref(), first, begin, privacy.NewCorrelation()); err != privacy.Forbidden {
		t.Fatal("unpermitted actor was accepted")
	}

	var race sync.WaitGroup
	results := make(chan error, 2)
	for _, operation := range []privacy.Ref{first, second} {
		race.Go(func() {
			_, err := apply(store, c, begin, operation)
			results <- err
		})
	}
	race.Wait()
	close(results)
	successes := 0
	for err := range results {
		switch err {
		case nil:
			successes++
		case privacy.Conflict, privacy.Unavailable:
		default:
			t.Fatalf("unexpected race error: %v", err)
		}
	}
	if successes != 1 {
		t.Fatal("concurrent commands did not produce exactly one transition")
	}
	afterBegin := get(primary)
	checkUndecidedRead(c, privacy.Verifying, 2)
	verify := inputFor(c, domain.Verify, 2)
	evidenceKey := key(c.pk, "TRANSITION_EVIDENCE#"+string(verify.EvidenceRef))
	manifestKey := key(c.pk, "COVERAGE_MANIFEST")
	permissionKey := transitionPermissionKey(actor, domain.Verify)

	checkMalformedAuthority := func(action domain.TransitionInput, nextVersion string) {
		t.Helper()
		t.Run("malformed authority blocks "+string(action.Type), func(t *testing.T) {
			original := get(authorityKey)
			t.Cleanup(func() { put(original) })
			before := get(primary)
			decisionKey := key(c.pk, "TRANSITION_DECISION")
			beforeDecision := get(decisionKey)
			for name, data := range malformedAuthorityPayloads(text(original, "payload")) {
				invalid := maps.Clone(original)
				invalid["payload"] = stringValue(data)
				put(invalid)
				view, err := apply(store, c, action, ref())
				if err != privacy.NotFound || view != (domain.RequestView{}) {
					t.Fatalf("%s: expected absent authority, got %v", name, err)
				}
			}
			if !reflect.DeepEqual(before, get(primary)) || !reflect.DeepEqual(beforeDecision, get(decisionKey)) ||
				len(get(key(c.pk, "TRANSITION_RESULT#"+nextVersion))) != 0 {
				t.Fatal("malformed authority mutated the case, decision slot, or result")
			}
		})
	}
	checkMalformedAuthority(verify, "3")

	for _, tc := range []struct {
		name    string
		primary item
		change  func(item)
		want    error
	}{
		{"evidence", evidenceKey, func(row item) { row["payload"] = stringValue("{}") }, privacy.Conflict},
		{"manifest", manifestKey, func(row item) { row["payload"] = stringValue("{}") }, privacy.Conflict},
		{"authority", authorityKey, func(row item) {
			revoked := authority
			revoked.Version++
			revoked.Revoked = true
			maps.Copy(row, payload(authorityKey, revoked))
		}, privacy.Conflict},
		{"permission", permissionKey, func(row item) { row["version"] = number(0) }, privacy.Forbidden},
		{"assignment", primary, func(row item) { row["assignedTo"] = stringValue(string(ref())) }, privacy.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := get(tc.primary)
			changed := maps.Clone(original)
			tc.change(changed)
			hooked := &transitionClient{DynamoClient: client, beforeProjection: func() { put(changed) }}
			adapter, err := NewDynamoDBWithTransitionTime(hooked, table, syntheticTransitionTime)
			if err != nil {
				t.Fatal(err)
			}
			view, err := apply(adapter, c, verify, ref())
			if err != tc.want || view != (domain.RequestView{}) {
				t.Fatalf("expected rejected concurrent change: %v", err)
			}
			after := get(primary)
			if unsigned(after, "version") != 2 || text(after, "state") != string(privacy.Verifying) ||
				len(get(key(c.pk, "TRANSITION_RESULT#3"))) != 0 {
				t.Fatal("rejected transaction mutated the case or wrote a result")
			}
			put(original)
		})
	}

	for _, tc := range []struct {
		name      string
		primary   item
		setExpiry func(*testing.T, item, time.Time) item
		want      privacy.Code
	}{
		{"evidence expires in flight", evidenceKey, func(t *testing.T, row item, expiry time.Time) item {
			var evidence transitionEvidenceRecord
			if err := json.Unmarshal([]byte(text(row, "payload")), &evidence); err != nil {
				t.Fatal(err)
			}
			evidence.ExpiresAt = expiry
			return payload(evidenceKey, evidence)
		}, privacy.Conflict},
		{"authority expires in flight", authorityKey, func(_ *testing.T, _ item, expiry time.Time) item {
			expiring := authority
			expiring.ExpiresAt = expiry
			return payload(authorityKey, expiring)
		}, privacy.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := get(tc.primary)
			defer put(original)
			expiry := time.Now().UTC().Add(1500 * time.Millisecond)
			put(tc.setExpiry(t, original, expiry))
			late := &transitionClient{DynamoClient: client, lateDecision: make(item), decisionExpiry: expiry}
			adapter, err := NewDynamoDBWithTransitionTime(late, table, syntheticTransitionTime)
			if err != nil {
				t.Fatal(err)
			}
			view, err := apply(adapter, c, verify, ref())
			if err != tc.want || view != (domain.RequestView{}) {
				t.Fatalf("late decision returned a result or the wrong error: %v", err)
			}
			eventID := text(late.lateDecision, "token")
			if eventID == "" || !reflect.DeepEqual(get(key(c.pk, text(late.lateDecision, "SK"))), late.lateDecision) {
				t.Fatal("private decision did not persist after cancellation")
			}
			if !reflect.DeepEqual(get(primary), afterBegin) ||
				len(get(key(c.pk, "TRANSITION_RESULT#3"))) != 0 ||
				len(get(requestAuditKey(c.id, 3))) != 0 ||
				len(get(key("OUTBOX#PRIVACY", eventID))) != 0 {
				t.Fatal("late private decision produced a visible effect")
			}
		})
	}

	for _, tc := range []struct {
		name                          string
		blockRead                     bool
		afterOffset, afterUncertainty time.Duration
		want                          privacy.Code
	}{
		{name: "lost decision reply with unreadable proof", blockRead: true, want: privacy.Unavailable},
		{name: "lost decision reply with uncertain proof", afterUncertainty: 2 * time.Second, want: privacy.Unavailable},
		{name: "lost decision reply with late proof", afterOffset: 2 * time.Hour, want: privacy.Conflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clientWithLoss := &transitionClient{DynamoClient: client, loseDecisionReply: true, blockReads: tc.blockRead}
			samples := 0
			source := func(context.Context) (time.Time, time.Time, error) {
				at := time.Now().UTC()
				samples++
				if samples == 1 {
					return at, at, nil
				}
				at = at.Add(tc.afterOffset)
				return at, at.Add(tc.afterUncertainty), nil
			}
			adapter, err := NewDynamoDBWithTransitionTime(clientWithLoss, table, source)
			if err != nil {
				t.Fatal(err)
			}
			view, err := apply(adapter, c, verify, ref())
			if err != tc.want || view != (domain.RequestView{}) {
				t.Fatalf("unproven decision returned a result or the wrong error: %v", err)
			}
			token := text(get(key(c.pk, "TRANSITION_DECISION")), "token")
			if !clientWithLoss.written || token == "" ||
				!reflect.DeepEqual(get(primary), afterBegin) ||
				len(get(key(c.pk, "TRANSITION_RESULT#3"))) != 0 ||
				len(get(key("OUTBOX#PRIVACY", token))) != 0 {
				t.Fatal("expected a durable private decision without visible effects")
			}
		})
	}

	operation := ref()
	endpoint, roots := trustedTimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		nonce := readTimeNonce(t, r)
		at := time.Now().UTC()
		writeTimeReply(w, nonce, at, at)
	})
	options := client.Options()
	restarted, err := OpenDynamoDBWithTransitionTime(aws.Config{
		Region: options.Region, Credentials: options.Credentials, BaseEndpoint: options.BaseEndpoint, HTTPClient: options.HTTPClient,
	}, table, endpoint, roots)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("replaced private token blocks projection", func(t *testing.T) {
		paused, resume := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(resume) })
		defer release()
		hooked := &transitionClient{DynamoClient: restarted.client, beforeProjection: func() {
			close(paused)
			<-resume
		}}
		adapter, err := NewDynamoDBWithTransitionTime(hooked, table, restarted.transitionTime)
		if err != nil {
			t.Fatal(err)
		}
		type outcome struct {
			view domain.RequestView
			err  error
		}
		done := make(chan outcome, 1)
		go func() {
			view, err := apply(adapter, c, verify, operation)
			done <- outcome{view, err}
		}()
		select {
		case <-paused:
		case result := <-done:
			t.Fatalf("transition exited before projection: %v", result.err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		decisionKey := key(c.pk, "TRANSITION_DECISION")
		oldToken := text(get(decisionKey), "token")
		if oldToken == "" {
			t.Fatal("missing private decision at projection barrier")
		}
		replacement := maps.Clone(decisionKey)
		replacement["token"] = stringValue(string(ref()))
		put(replacement)
		release()
		result := <-done
		if result.err != privacy.Conflict || result.view != (domain.RequestView{}) {
			t.Fatalf("replaced token allowed projection: %v", result.err)
		}
		if !reflect.DeepEqual(get(primary), afterBegin) ||
			!reflect.DeepEqual(get(decisionKey), replacement) ||
			len(get(key(c.pk, "TRANSITION_RESULT#3"))) != 0 ||
			len(get(key("OUTBOX#PRIVACY", oldToken))) != 0 {
			t.Fatal("stale projection changed persisted data")
		}
	})
	loser := &transitionClient{DynamoClient: restarted.client, loseReply: true, blockReads: true}
	adapter, err := NewDynamoDBWithTransitionTime(loser, table, restarted.transitionTime)
	if err != nil {
		t.Fatal(err)
	}
	if view, err := apply(adapter, c, verify, operation); err != privacy.Unavailable || view != (domain.RequestView{}) {
		t.Fatalf("unconfirmed operation returned a result: %v", err)
	}
	view, err := apply(restarted, c, verify, operation)
	if err != nil || view.State != privacy.InReview || view.Version != 3 {
		t.Fatalf("restart failed to recover the exact result: %v", err)
	}
	checkUndecidedRead(c, privacy.InReview, 3)
	if _, err := apply(restarted, c, verify, ref()); err != privacy.Conflict {
		t.Fatalf("another attempt replayed the result: %v", err)
	}

	start := inputFor(c, domain.Start, 3)
	checkMalformedAuthority(start, "4")
	expired := authority
	expired.ExpiresAt = now.Add(time.Second)
	put(payload(authorityKey, expired))
	if view, err := apply(restarted, c, start, ref()); err != privacy.NotFound || view != (domain.RequestView{}) {
		t.Fatalf("expired legal representation was accepted: %v", err)
	}
	put(payload(authorityKey, authority))
	replyLost := &transitionClient{DynamoClient: client, loseDecisionReply: true}
	adapter, err = NewDynamoDBWithTransitionTime(replyLost, table, syntheticTransitionTime)
	if err != nil {
		t.Fatal(err)
	}
	if view, err := apply(adapter, c, start, ref()); err != nil || view.Version != 4 || view.State != privacy.Executing {
		t.Fatalf("consistent read failed to confirm the lost reply: %v", err)
	}
	checkUndecidedRead(c, privacy.Executing, 4)

	final := get(primary)
	for _, field := range []string{"receivedAt", "deadlinePolicyVersion", "deadlineEscalation", "dueAt", "alertAt"} {
		if !reflect.DeepEqual(initial[field], final[field]) || !reflect.DeepEqual(afterBegin[field], final[field]) {
			t.Fatalf("original case field changed: %s", field)
		}
	}
	for _, action := range []domain.TransitionType{domain.DenyUnverified, domain.Deny} {
		denied := intake(true)
		requireSuccess(denied, domain.BeginVerification, 1, privacy.Verifying, "")
		if action == domain.Deny {
			requireSuccess(denied, domain.Verify, 2, privacy.InReview, "")
			requireSuccess(denied, action, 3, privacy.Responded, domain.Refused)
		} else {
			requireSuccess(denied, action, 2, privacy.Responded, domain.Unverified)
		}
	}

	out, err := client.Query(ctx, &dynamodb.QueryInput{
		TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
		ExpressionAttributeValues: item{":pk": stringValue("OUTBOX#PRIVACY")},
	})
	if err != nil {
		t.Fatal(err)
	}
	requestEvents := map[uint64]bool{}
	for _, row := range out.Items {
		raw := text(row, "event")
		var event struct {
			Aggregate privacy.Ref       `json:"aggregateRef"`
			Version   uint64            `json:"aggregateVersion"`
			Type      privacy.EventType `json:"type"`
		}
		if json.Unmarshal([]byte(raw), &event) != nil ||
			strings.Contains(raw, "example.test") || strings.Contains(raw, string(claimant)) ||
			strings.Contains(raw, string(verify.EvidenceRef)) || strings.Contains(raw, string(scope.Subject)) {
			t.Fatal("invalid or private transition event")
		}
		indexed, err := restarted.ReadRequestAuditRef(ctx, event.Aggregate, event.Version)
		if err != nil || string(indexed) != text(row, "SK") {
			t.Fatalf("expected the original event reference for version %d: %v", event.Version, err)
		}
		if event.Aggregate == c.id && event.Type == privacy.RequestTransitioned {
			if requestEvents[event.Version] {
				t.Fatal("duplicate transition event")
			}
			requestEvents[event.Version] = true
		}
	}
	if len(out.Items) != 11 || len(requestEvents) != 3 || !requestEvents[2] || !requestEvents[3] || !requestEvents[4] {
		t.Fatal("incorrect outbox count or versions")
	}

	outbox := func(t *testing.T) []item {
		t.Helper()
		rows, err := client.Query(ctx, &dynamodb.QueryInput{TableName: &table, ConsistentRead: aws.Bool(true),
			KeyConditionExpression: aws.String("PK = :pk"), ExpressionAttributeValues: item{":pk": stringValue("OUTBOX#PRIVACY")}})
		if err != nil {
			t.Fatal(err)
		}
		return rows.Items
	}
	t.Run("Gateway grant retries", func(t *testing.T) {
		c := intake(false)
		initialEvents := outbox(t)
		const route = "POST /privacidad/solicitudes/{id}/transiciones"
		grant := ref()
		row := gatewayGrantRow(grant, session.ID, actor, c.id, string(session.Kind), route, now.Add(time.Hour))
		row["operationId"] = stringValue(string(ref()))
		put(row)
		event := gatewayGrantEvent(http.MethodPost, "/privacidad/solicitudes/"+string(c.id)+"/transiciones", route, grant)
		event.Headers = map[string]string{"Content-Type": "application/json"}
		command := inputFor(c, domain.BeginVerification, 1)
		setBody := func(input domain.TransitionInput) {
			t.Helper()
			body, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			event.Body = string(body)
		}
		handle := store.NewGatewayHandler(svc)
		call := func(want int) domain.RequestView {
			t.Helper()
			response, err := handle(ctx, event)
			if err != nil || response.StatusCode != want {
				t.Fatalf("Gateway status = %d, want %d, error = %v", response.StatusCode, want, err)
			}
			var view domain.RequestView
			if want == http.StatusOK && json.Unmarshal([]byte(response.Body), &view) != nil {
				t.Fatal("invalid transition projection")
			}
			return view
		}
		setBody(command)
		first, retry := call(http.StatusOK), call(http.StatusOK)
		if first.Version != 2 || first.State != privacy.Verifying || !reflect.DeepEqual(first, retry) {
			t.Fatal("retry did not return the original transition")
		}
		changed := command
		changed.EvidenceRef = ref()
		setBody(changed)
		call(http.StatusConflict)
		row["status"] = stringValue("REVOKED")
		put(row)
		setBody(command)
		call(http.StatusUnauthorized)
		if version := unsigned(get(key(c.pk, "CASE")), "version"); version != 2 {
			t.Fatalf("retries changed the case version to %d", version)
		}
		if events := outbox(t); len(events) != len(initialEvents)+1 {
			t.Fatal("expected exactly one transition event after Gateway retries")
		}
	})
	t.Run("HTTP contract", func(t *testing.T) {
		c := intake(false)
		begin := inputFor(c, domain.BeginVerification, 1)
		operation := ref()
		handler := requesthttp.NewTransitionHandler(store.ApplyTransition)
		post := func(requestCtx context.Context, input domain.TransitionInput, suppliedOperation privacy.Ref) *httptest.ResponseRecorder {
			t.Helper()
			body, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body))).WithContext(requestCtx)
			req.SetPathValue("id", string(c.id))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Operator", string(actor))
			req.Header.Set("Idempotency-Key", string(suppliedOperation))
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			return res
		}
		expectError := func(res *httptest.ResponseRecorder, want privacy.Code) {
			t.Helper()
			var envelope struct {
				Code    privacy.Code
				TraceID string
			}
			if res.Code != want.HTTPStatus() || json.Unmarshal(res.Body.Bytes(), &envelope) != nil ||
				envelope.Code != want || envelope.TraceID == "" || envelope.TraceID != res.Header().Get("X-Correlation-Id") ||
				res.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("expected %s, got HTTP %d", want, res.Code)
			}
		}
		caseKey := key(c.pk, "CASE")
		resultKey := key(c.pk, "TRANSITION_RESULT#2")
		decisionKey := key(c.pk, "TRANSITION_DECISION")
		initial, initialEvents := get(caseKey), outbox(t)
		expectError(post(ctx, begin, operation), privacy.Unauthorized)
		expectError(post(requesthttp.WithTransitionAttempt(ctx, ref(), operation), begin, operation), privacy.Forbidden)
		if !reflect.DeepEqual(initial, get(caseKey)) || len(get(resultKey)) != 0 ||
			len(get(decisionKey)) != 0 || !reflect.DeepEqual(initialEvents, outbox(t)) {
			t.Fatal("denied HTTP commands mutated persistence")
		}

		trusted := requesthttp.WithTransitionAttempt(ctx, actor, operation)
		firstResponse := post(trusted, begin, ref())
		var view domain.RequestView
		if firstResponse.Code != http.StatusOK || json.Unmarshal(firstResponse.Body.Bytes(), &view) != nil ||
			view.ID != c.id || view.State != privacy.Verifying || view.Version != 2 ||
			firstResponse.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected HTTP transition: %d", firstResponse.Code)
		}
		committed, result, decision, events := get(caseKey), get(resultKey), get(decisionKey), outbox(t)
		if unsigned(committed, "version") != 2 || len(result) == 0 || len(events) != len(initialEvents)+1 {
			t.Fatal("expected one committed transition with its result and audit event")
		}
		replay := post(trusted, begin, ref())
		if replay.Code != http.StatusOK || replay.Body.String() != firstResponse.Body.String() {
			t.Fatal("expected the original result on replay with the same trusted operation")
		}
		expectError(post(requesthttp.WithTransitionAttempt(ctx, actor, ref()), begin, operation), privacy.Conflict)

		closePermission := transitionPermissionKey(actor, domain.Close)
		closePermission["version"] = number(1)
		put(closePermission)
		blocked := requesthttp.WithTransitionAttempt(ctx, actor, ref())
		expectError(post(blocked, domain.TransitionInput{Type: domain.Close, ExpectedVersion: 2}, ref()), privacy.Conflict)
		for _, action := range []domain.TransitionType{domain.Resolve, domain.UpdateResponse} {
			expectError(post(blocked, domain.TransitionInput{Type: action, ExpectedVersion: 2, EvidenceRef: ref()}, ref()), privacy.Conflict)
		}
		if !reflect.DeepEqual(committed, get(caseKey)) || !reflect.DeepEqual(result, get(resultKey)) ||
			!reflect.DeepEqual(decision, get(decisionKey)) || !reflect.DeepEqual(events, outbox(t)) ||
			len(get(key(c.pk, "TRANSITION_RESULT#3"))) != 0 {
			t.Fatal("replay or rejected HTTP commands mutated persistence")
		}
	})
	checkProjectionConflict := func(t *testing.T, c testCase, command domain.TransitionInput, mutate func()) {
		t.Helper()
		primary := key(c.pk, "CASE")
		result := key(c.pk, "TRANSITION_RESULT#"+strconv.FormatUint(command.ExpectedVersion+1, 10))
		before, events := get(primary), outbox(t)
		if len(get(result)) != 0 {
			t.Fatal("unexpected result before projection")
		}
		reachedProjection := false
		hooked := &transitionClient{DynamoClient: client, beforeProjection: func() {
			reachedProjection = true
			mutate()
		}}
		adapter, err := NewDynamoDBWithTransitionTime(hooked, table, syntheticTransitionTime)
		if err != nil {
			t.Fatal(err)
		}
		if view, err := apply(adapter, c, command, ref()); !reachedProjection || err != privacy.Conflict || view != (domain.RequestView{}) {
			t.Fatalf("expected conflict during %s projection, reached=%t: %v", command.Type, reachedProjection, err)
		}
		if !reflect.DeepEqual(before, get(primary)) || len(get(result)) != 0 || !reflect.DeepEqual(events, outbox(t)) {
			t.Fatalf("fenced %s mutated case, result or outbox", command.Type)
		}
	}
	t.Run("audit index collision rolls back projection", func(t *testing.T) {
		c := intake(true)
		original, err := store.ReadRequestAuditRef(ctx, c.id, 1)
		if err != nil {
			t.Fatal(err)
		}
		collision := requestAuditRow(c.id, 2, ref())
		checkProjectionConflict(t, c, inputFor(c, domain.BeginVerification, 1), func() {
			put(collision)
		})
		if !reflect.DeepEqual(collision, get(requestAuditKey(c.id, 2))) {
			t.Fatal("projection changed the occupied audit index")
		}
		if got, err := store.ReadRequestAuditRef(ctx, c.id, 1); err != nil || got != original {
			t.Fatalf("projection changed the original audit reference: %v", err)
		}
	})
	t.Run("new coverage revision fences VERIFY", func(t *testing.T) {
		c := intake(true)
		requireSuccess(c, domain.BeginVerification, 1, privacy.Verifying, "")
		command := inputFor(c, domain.Verify, 2)
		inventory := domain.ApprovedInventory{RequestID: c.id, Right: privacy.Access, Version: 2}
		for _, category := range domain.CoverageCatalog() {
			inventory.Copies = append(inventory.Copies, domain.InventoryCopy{Key: ref(), Category: category, Version: 1})
		}
		checkProjectionConflict(t, c, command, func() {
			if revision, err := store.PublishCoverageManifest(ctx, 1, 2, inventory); err != nil || revision != 2 {
				t.Fatalf("advance coverage revision: %d %v", revision, err)
			}
		})
	})
	for _, action := range []domain.TransitionType{domain.Verify, domain.Start, domain.Deny, domain.DenyUnverified} {
		for _, mutation := range []string{"delete", "alter"} {
			t.Run(string(action)+"/"+mutation+" coverage fragment", func(t *testing.T) {
				c := intake(true)
				requireSuccess(c, domain.BeginVerification, 1, privacy.Verifying, "")
				version := uint64(2)
				if action == domain.Start || action == domain.Deny {
					requireSuccess(c, domain.Verify, version, privacy.InReview, "")
					version++
				}
				command := inputFor(c, action, version)
				head := get(key(c.pk, "COVERAGE_MANIFEST"))
				fragmentKey := coverageFragmentKey(c.pk, text(head, "digest"), 0)
				fragment := get(fragmentKey)
				data := append([]byte(nil), coverageFragment(fragment)...)
				if len(data) == 0 {
					t.Fatal("expected published coverage fragment")
				}
				checkProjectionConflict(t, c, command, func() {
					if mutation == "delete" {
						if _, err := client.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: &table, Key: fragmentKey}); err != nil {
							t.Fatal(err)
						}
						return
					}
					data[0] ^= 1
					fragment["fragment"] = &types.AttributeValueMemberB{Value: data}
					put(fragment)
				})
			})
		}
	}

}
