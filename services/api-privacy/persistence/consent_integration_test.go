package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

type consentTestClient struct {
	*dynamodb.Client
	beforeProjection func()
	afterProjection  func()
	loseReply        bool
}

func (c *consentTestClient) TransactWriteItems(ctx context.Context, input *dynamodb.TransactWriteItemsInput, options ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	projection := input.TransactItems[0].Put != nil
	if projection && c.beforeProjection != nil {
		c.beforeProjection()
	}
	output, err := c.Client.TransactWriteItems(ctx, input, options...)
	if projection && err == nil && c.afterProjection != nil {
		c.afterProjection()
	}
	if projection && c.loseReply && err == nil {
		return nil, errors.New("synthetic committed reply loss")
	}
	return output, err
}

func TestDynamoDBLocalConsent(t *testing.T) {
	ctx, client, table := localDynamoTable(t)
	now := time.Now().UTC()
	// Give successive versions the same timestamp while keeping a bounded sample.

	fixedTime := func(context.Context) (time.Time, time.Time, error) {
		return now, now.Add(time.Millisecond), nil
	}
	newStore := func(client DynamoClient) *DynamoDB {
		t.Helper()
		store, err := NewDynamoDBWithTransitionTime(client, table, fixedTime)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	store := newStore(client)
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
	ref := func() privacy.Ref { return privacy.NewCorrelation().ID() }
	actor, subject, trip := ref(), ref(), ref()
	session := domain.ReadSession{Actor: actor, ID: ref(), Version: 1, Kind: domain.ReadIndividual}
	credential := key("READ_SESSION#"+string(session.ID), "CURRENT")
	credential["actor"], credential["kind"] = stringValue(string(actor)), stringValue(string(session.Kind))
	credential["expiresAt"], credential["version"] = timestamp(now.Add(time.Hour)), number(1)
	put(credential)
	scope := key("CONSENT_SUBJECT#"+string(subject), "CONSENT_SCOPE")
	scope["trip"] = stringValue(string(trip))
	put(scope)
	authority := privacy.AuthorityRecord{Actor: actor, Scope: privacy.Scope{Subject: subject, Trip: trip},
		Kind: privacy.LegalRepresentative, Version: 1, Evidence: ref(), ValidFrom: now.Add(-time.Minute),
		ExpiresAt: now.Add(time.Hour), Rights: []privacy.Right{}, Purposes: []privacy.Purpose{privacy.OptionalPhoto}}
	authorityKey := transitionAuthorityKey(domain.RequestSnapshot{Claimant: actor, Scope: authority.Scope})
	writeAuthority := func(record privacy.AuthorityRecord) {
		t.Helper()
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		authorityKey["payload"] = stringValue(string(data))
		put(authorityKey)
	}
	writeAuthority(authority)
	policy := key("CONSENT_POLICY", string(privacy.OptionalPhoto))
	policy["approvedVersion"] = number(1)
	put(policy)
	input := domain.GrantConsentInput{SubjectRef: subject, Purpose: privacy.OptionalPhoto, PolicyVersion: 1}
	headKey := consentHeadKey(subject, input.Purpose)
	grant := func(adapter *DynamoDB, sess domain.ReadSession, operation privacy.Ref, i domain.GrantConsentInput) (domain.ConsentView, error) {
		return adapter.GrantConsent(ctx, sess, operation, i, privacy.NewCorrelation())
	}
	revoke := func(adapter *DynamoDB, operation, id privacy.Ref, version uint64) (domain.ConsentView, error) {
		return adapter.RevokeConsent(ctx, session, operation, id, domain.RevokeConsentInput{ExpectedVersion: version}, privacy.NewCorrelation())
	}
	checkError := func(view domain.ConsentView, err error, want privacy.Code) {
		t.Helper()
		if err != want || view != (domain.ConsentView{}) {
			t.Fatalf("expected %v, got %v", want, err)
		}
	}

	incompatible := session
	incompatible.Kind = domain.ReadOperator
	view, err := grant(store, incompatible, ref(), input)
	checkError(view, err, privacy.Forbidden)
	incompatible.Version++
	view, err = grant(store, incompatible, ref(), input)
	checkError(view, err, privacy.Unauthorized)
	wrong := input
	wrong.PolicyVersion++
	view, err = grant(store, session, ref(), wrong)
	checkError(view, err, privacy.Conflict)
	wrong = input
	wrong.Purpose = privacy.OptionalMarketing
	view, err = grant(store, session, ref(), wrong)
	checkError(view, err, privacy.NotFound)
	wrong = input
	wrong.SubjectRef = ref()
	otherScope := key("CONSENT_SUBJECT#"+string(wrong.SubjectRef), "CONSENT_SCOPE")
	otherScope["trip"] = stringValue(string(trip))
	put(otherScope)
	view, err = grant(store, session, ref(), wrong)
	checkError(view, err, privacy.NotFound)
	if len(get(headKey)) != 0 {
		t.Fatal("denied grants created a head")
	}

	// A policy replacement between decision and projection invalidates the grant.
	staleOperation := ref()
	replacedPolicy := key("CONSENT_POLICY", string(input.Purpose))
	replacedPolicy["approvedVersion"] = number(2)
	staleAdapter := newStore(&consentTestClient{Client: client, beforeProjection: func() { put(replacedPolicy) }})
	view, err = grant(staleAdapter, session, staleOperation, input)
	checkError(view, err, privacy.Conflict)
	if len(get(headKey)) != 0 || len(get(key("CONSENT_OPERATION#"+string(staleOperation), "EVIDENCE"))) != 0 {
		t.Fatal("stale policy grant wrote business state")
	}
	put(policy)

	// Both grants reach the same version. Fence the first projection until
	// the second commits, exercising the decision token and head guards.
	firstReady, release := make(chan struct{}), make(chan struct{})
	type result struct {
		view domain.ConsentView
		err  error
	}
	firstResult := make(chan result, 1)
	firstOperation, winner := ref(), ref()
	firstAdapter := newStore(&consentTestClient{Client: client, beforeProjection: func() {
		close(firstReady)
		<-release
	}})
	go func() {
		view, err := grant(firstAdapter, session, firstOperation, input)
		firstResult <- result{view, err}
	}()
	select {
	case <-firstReady:
	case result := <-firstResult:
		t.Fatalf("first grant did not reach projection: %v", result.err)
	case <-ctx.Done():
		t.Fatal("first grant did not reach projection before timeout")
	}
	winnerAdapter := newStore(&consentTestClient{Client: client, loseReply: true, afterProjection: func() {
		put(replacedPolicy)
	}})
	granted, err := grant(winnerAdapter, session, winner, input)
	close(release)
	first := <-firstResult
	checkError(first.view, first.err, privacy.Conflict)
	if err != nil || !granted.Active || granted.Version != 1 || granted.PolicyVersion != 1 {
		t.Fatalf("winning grant: %v", err)
	}
	replayed, err := grant(newStore(client), session, winner, input)
	if err != nil || replayed != granted {
		t.Fatalf("grant replay: %v", err)
	}
	if len(get(key("CONSENT_OPERATION#"+string(firstOperation), "EVIDENCE"))) != 0 {
		t.Fatal("losing grant wrote evidence")
	}
	grantEvidence := get(key("CONSENT_OPERATION#"+string(winner), "EVIDENCE"))

	revokedAuthority := authority
	revokedAuthority.Version++
	revokedAuthority.Revoked = true
	denied := ref()
	revoker := newStore(&consentTestClient{Client: client, beforeProjection: func() { writeAuthority(revokedAuthority) }})
	view, err = revoke(revoker, denied, granted.ID, 1)
	checkError(view, err, privacy.NotFound)
	view, err = grant(store, session, winner, input)
	checkError(view, err, privacy.NotFound)
	if len(get(key("CONSENT_OPERATION#"+string(denied), "EVIDENCE"))) != 0 {
		t.Fatal("revocation with withdrawn authority wrote evidence")
	}
	authority.Version += 2
	writeAuthority(authority)
	replayed, err = grant(store, session, winner, input)
	if err != nil || replayed != granted {
		t.Fatalf("grant replay after restoring authority: %v", err)
	}
	staleGrant := input
	staleGrant.ExpectedVersion = granted.Version
	staleRetry := ref()
	view, err = grant(store, session, staleRetry, staleGrant)
	checkError(view, err, privacy.Conflict)
	if len(get(key("CONSENT_OPERATION#"+string(staleRetry), "EVIDENCE"))) != 0 {
		t.Fatal("new grant under previous policy wrote evidence")
	}
	view, err = revoke(store, ref(), granted.ID, 2)
	checkError(view, err, privacy.Conflict)
	view, err = revoke(store, ref(), ref(), 1)
	checkError(view, err, privacy.NotFound)
	revokeOperation := ref()
	lost := newStore(&consentTestClient{Client: client, loseReply: true})
	revoked, err := revoke(lost, revokeOperation, granted.ID, 1)
	if err != nil || revoked.Active || revoked.Version != 2 || revoked.PolicyVersion != 1 || revoked.ID != granted.ID {
		t.Fatalf("lost reply after revoking previous policy: %v", err)
	}
	replayed, err = revoke(newStore(client), revokeOperation, granted.ID, 1)
	if err != nil || replayed != revoked {
		t.Fatalf("revocation replay: %v", err)
	}
	replayed, err = grant(newStore(client), session, winner, input)
	if err != nil || replayed != granted {
		t.Fatalf("historical grant replay after revocation: %v", err)
	}
	view, err = revoke(store, ref(), granted.ID, 2)
	checkError(view, err, privacy.Conflict)
	revocationEvidenceKey := key("CONSENT_OPERATION#"+string(revokeOperation), "EVIDENCE")
	for field, change := range map[string]func(*privacy.Consent){
		"Granted":          func(c *privacy.Consent) { c.Granted = true },
		"PolicyVersion":    func(c *privacy.Consent) { c.PolicyVersion++ },
		"Actor":            func(c *privacy.Consent) { c.Actor = ref() },
		"Evidence":         func(c *privacy.Consent) { c.Evidence = ref() },
		"AuthorityVersion": func(c *privacy.Consent) { c.AuthorityVersion++ },
		"OccurredAt":       func(c *privacy.Consent) { c.OccurredAt = c.OccurredAt.Add(time.Second) },
	} {
		t.Run("inconsistent head/"+field, func(t *testing.T) {
			original := get(headKey)
			receipt := text(get(revocationEvidenceKey), "payload")
			var record privacy.Consent
			if !decodeConsentRecord(text(original, "payload"), &record) {
				t.Fatal("invalid original head")
			}
			change(&record)
			payload, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			contradictory := get(headKey)
			contradictory["payload"] = stringValue(string(payload))
			put(contradictory)
			defer put(original)

			view, err := revoke(store, revokeOperation, granted.ID, 1)
			checkError(view, err, privacy.Unavailable)
			if text(get(headKey), "payload") != string(payload) ||
				text(get(revocationEvidenceKey), "payload") != receipt {
				t.Fatal("rejected replay changed the head or evidence")
			}
		})
	}
	for _, primary := range []item{headKey, revocationEvidenceKey} {
		original := get(primary)
		payload := text(original, "payload")
		for name, corrupt := range map[string]string{
			"missing Granted":   strings.Replace(payload, `"Granted":false,`, "", 1),
			"null Granted":      strings.Replace(payload, `"Granted":false`, `"Granted":null`, 1),
			"duplicate Granted": strings.Replace(payload, `"Granted":false`, `"Granted":true,"\u0047ranted":false`, 1),
			"case alias":        strings.Replace(payload, `"Granted":false`, `"Granted":false,"granted":false`, 1),
			"wrong type":        strings.Replace(payload, `"Granted":false`, `"Granted":"false"`, 1),
			"trailing value":    payload + " {}",
		} {
			t.Run(text(primary, "SK")+"/"+name, func(t *testing.T) {
				if corrupt == payload {
					t.Fatal("corruption fixture did not change payload")
				}
				broken := get(primary)
				broken["payload"] = stringValue(corrupt)
				put(broken)
				defer put(original)
				view, err := revoke(store, revokeOperation, granted.ID, 1)
				checkError(view, err, privacy.Unavailable)
				if text(get(primary), "payload") != corrupt {
					t.Fatal("rejected revocation changed the corrupt record")
				}
			})
		}
	}
	if text(grantEvidence, "payload") == "" ||
		text(grantEvidence, "payload") != text(get(key("CONSENT_OPERATION#"+string(winner), "EVIDENCE")), "payload") {
		t.Fatal("grant evidence changed")
	}
	out, err := client.Query(ctx, &dynamodb.QueryInput{
		TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
		ExpressionAttributeValues: item{":pk": stringValue("OUTBOX#PRIVACY")},
	})
	if err != nil || len(out.Items) != 2 {
		t.Fatalf("expected exactly two outbox events: %v", err)
	}
	events := map[uint64]privacy.EventType{}
	for _, row := range out.Items {
		raw := text(row, "event")
		var event struct {
			Aggregate privacy.Ref       `json:"aggregateRef"`
			Version   uint64            `json:"aggregateVersion"`
			Type      privacy.EventType `json:"type"`
		}
		if json.Unmarshal([]byte(raw), &event) != nil || event.Aggregate != granted.ID ||
			strings.Contains(raw, string(subject)) || strings.Contains(raw, string(trip)) ||
			strings.Contains(raw, string(authority.Evidence)) || strings.Contains(raw, string(revokeOperation)) {
			t.Fatal("invalid outbox envelope or private fields")
		}
		events[event.Version] = event.Type
	}
	if events[1] != privacy.ConsentGranted || events[2] != privacy.ConsentRevoked {
		t.Fatal("incorrect outbox operations")
	}

	// The same subject can grant a different purpose under a different
	// approved policy without advancing or reactivating the previous head.
	self := domain.ReadSession{Actor: subject, ID: ref(), Version: 1, Kind: domain.ReadIndividual}
	selfCredential := key("READ_SESSION#"+string(self.ID), "CURRENT")
	selfCredential["actor"], selfCredential["kind"] = stringValue(string(subject)), stringValue(string(self.Kind))
	selfCredential["expiresAt"], selfCredential["version"] = timestamp(now.Add(time.Hour)), number(1)
	put(selfCredential)
	selfAuthority := authority
	selfAuthority.Actor, selfAuthority.Kind = subject, privacy.Self
	selfAuthority.Purposes = []privacy.Purpose{privacy.OptionalMarketing}
	raw, err := json.Marshal(selfAuthority)
	if err != nil {
		t.Fatal(err)
	}
	selfRow := transitionAuthorityKey(domain.RequestSnapshot{Claimant: subject, Scope: authority.Scope})
	selfRow["payload"] = stringValue(string(raw))
	put(selfRow)
	marketingPolicy := key("CONSENT_POLICY", string(privacy.OptionalMarketing))
	marketingPolicy["approvedVersion"] = number(4)
	put(marketingPolicy)
	marketing := domain.GrantConsentInput{SubjectRef: subject, Purpose: privacy.OptionalMarketing, PolicyVersion: 4}
	other, err := grant(store, self, ref(), marketing)
	if err != nil || !other.Active || other.Version != 1 || other.ID == revoked.ID || other.Purpose != marketing.Purpose {
		t.Fatalf("independent self grant: %v", err)
	}
	view, err = store.RevokeConsent(ctx, self, ref(), revoked.ID, domain.RevokeConsentInput{ExpectedVersion: 2}, privacy.NewCorrelation())
	checkError(view, err, privacy.NotFound)
	replayed, err = revoke(store, revokeOperation, revoked.ID, 1)
	if err != nil || replayed != revoked {
		t.Fatalf("other purpose changed the revocation: %v", err)
	}

	nextInput := input
	nextInput.ExpectedVersion, nextInput.PolicyVersion = revoked.Version, 2
	nextOperation := ref()
	next, err := grant(store, session, nextOperation, nextInput)
	if err != nil || next.Version != 3 {
		t.Fatalf("grant under new policy: %v", err)
	}
	if replayed, err := revoke(store, revokeOperation, revoked.ID, 1); err != nil || replayed != revoked {
		t.Fatalf("historical revocation after new grant: %v", err)
	}
	if !next.UpdatedAt.Equal(revoked.UpdatedAt) || !next.UpdatedAt.Equal(granted.UpdatedAt) {
		t.Fatal("historical replay fixture did not produce exactly equal timestamps")
	}
	if replayed, err := grant(store, session, winner, input); err != nil || replayed != granted {
		t.Fatalf("historical grant at the current head timestamp: %v", err)
	}
	grantEvidenceKey := key("CONSENT_OPERATION#"+string(winner), "EVIDENCE")
	for _, tc := range []struct {
		name    string
		primary item
		change  func(*privacy.Consent)
		replay  func() (domain.ConsentView, error)
	}{
		{"revocation policy", revocationEvidenceKey, func(c *privacy.Consent) { c.PolicyVersion = 3 },
			func() (domain.ConsentView, error) { return revoke(store, revokeOperation, revoked.ID, 1) }},
		{"revocation date", revocationEvidenceKey, func(c *privacy.Consent) { c.OccurredAt = next.UpdatedAt.Add(time.Nanosecond) },
			func() (domain.ConsentView, error) { return revoke(store, revokeOperation, revoked.ID, 1) }},
		{"grant date", grantEvidenceKey, func(c *privacy.Consent) { c.OccurredAt = next.UpdatedAt.Add(time.Nanosecond) },
			func() (domain.ConsentView, error) { return grant(store, session, winner, input) }},
		{"future head", headKey, func(c *privacy.Consent) { c.OccurredAt = now.Add(time.Hour) },
			func() (domain.ConsentView, error) { return grant(store, session, winner, input) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := get(tc.primary)
			payload := text(original, "payload")
			var corrupted any
			if text(tc.primary, "SK") == "EVIDENCE" {
				var evidence consentEvidence
				if !decodeConsentEvidence(payload, &evidence) {
					t.Fatal("invalid original receipt")
				}
				tc.change(&evidence.Record)
				corrupted = evidence
			} else {
				var record privacy.Consent
				if !decodeConsentRecord(payload, &record) {
					t.Fatal("invalid original head")
				}
				tc.change(&record)
				corrupted = record
			}
			raw, err := json.Marshal(corrupted)
			if err != nil {
				t.Fatal(err)
			}
			row := get(tc.primary)
			row["payload"] = stringValue(string(raw))
			put(row)
			defer put(original)

			head, receipt := text(get(headKey), "payload"), text(get(tc.primary), "payload")
			view, err := tc.replay()
			checkError(view, err, privacy.Unavailable)
			if text(get(headKey), "payload") != head || text(get(tc.primary), "payload") != receipt {
				t.Fatal("rejected historical replay changed the head or receipt")
			}
		})
	}
	out, err = client.Query(ctx, &dynamodb.QueryInput{
		TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
		ExpressionAttributeValues: item{":pk": stringValue("OUTBOX#PRIVACY")},
	})
	if err != nil || len(out.Items) != 4 {
		t.Fatalf("expected one outbox event per successful change: %v", err)
	}

	t.Run("HTTP", func(t *testing.T) {
		grantHandler := requesthttp.NewGrantConsentHandler(store.GrantConsent)
		revokeHandler := requesthttp.NewRevokeConsentHandler(store.RevokeConsent)
		grantOp, revokeOp := ref(), ref()
		grantJSON := fmt.Sprintf(`{"subjectRef":%q,"purpose":%q,"policyVersion":2,"expectedVersion":3}`, subject, input.Purpose)
		revokeJSON := `{"expectedVersion":4}`
		post := func(handler http.Handler, sess domain.ReadSession, op privacy.Ref, body string) *httptest.ResponseRecorder {
			t.Helper()
			req := httptest.NewRequestWithContext(requesthttp.WithConsentAttempt(ctx, sess, op),
				http.MethodPost, "/", strings.NewReader(body))
			req.SetPathValue("id", string(next.ID))
			req.Header.Set("Content-Type", "application/json")
			// Untrusted headers cannot replace the attested attempt.
			req.Header.Set("Idempotency-Key", string(ref()))
			req.Header.Set("X-Correlation-Id", "untrusted")
			req.Header.Set("X-Actor", string(actor))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			return response
		}
		assertSuccess := func(t *testing.T, response *httptest.ResponseRecorder, version uint64, active bool) {
			t.Helper()
			want := domain.ConsentView{ID: next.ID, Purpose: input.Purpose, PolicyVersion: 2,
				Version: version, Active: active, UpdatedAt: now}
			body, err := json.Marshal(want)
			if err != nil || response.Code != http.StatusOK || response.Body.String() != string(body) ||
				response.Header().Get("Cache-Control") != "no-store" ||
				response.Header().Get("Content-Type") != "application/json" ||
				!validOpaqueRef(privacy.Ref(response.Header().Get("X-Correlation-Id"))) {
				t.Fatalf("unexpected consent response (status %d)", response.Code)
			}
		}
		assertSuccess(t, post(grantHandler, session, grantOp, grantJSON), 4, true)
		assertSuccess(t, post(grantHandler, session, grantOp, grantJSON), 4, true)
		forged := session
		forged.Actor = self.Actor
		operator := session
		operator.ID = ref()
		operator.Kind = domain.ReadOperator
		operatorCredential := key("READ_SESSION#"+string(operator.ID), "CURRENT")
		operatorCredential["actor"], operatorCredential["kind"] = credential["actor"], stringValue(string(operator.Kind))
		operatorCredential["version"], operatorCredential["expiresAt"] = credential["version"], credential["expiresAt"]
		put(operatorCredential)
		expired := session
		expired.ID = ref()
		expiredCredential := key("READ_SESSION#"+string(expired.ID), "CURRENT")
		expiredCredential["actor"], expiredCredential["kind"] = credential["actor"], credential["kind"]
		expiredCredential["version"], expiredCredential["expiresAt"] = number(expired.Version), timestamp(now)
		put(expiredCredential)
		for _, tc := range []struct {
			name    string
			handler http.Handler
			session domain.ReadSession
			body    string
			code    privacy.Code
			op      privacy.Ref
		}{
			{"unrelated grant", grantHandler, self, grantJSON, privacy.NotFound, ref()},
			{"unrelated revocation", revokeHandler, self, revokeJSON, privacy.NotFound, ref()},
			{"mismatched session", revokeHandler, forged, revokeJSON, privacy.Unauthorized, ref()},
			{"expired grant session", grantHandler, expired, grantJSON, privacy.Unauthorized, ref()},
			{"expired revocation session", revokeHandler, expired, revokeJSON, privacy.Unauthorized, ref()},
			{"operator grant session", grantHandler, operator, grantJSON, privacy.Forbidden, ref()},
			{"operator revocation session", revokeHandler, operator, revokeJSON, privacy.Forbidden, ref()},
			{"body impersonation", grantHandler, session, strings.TrimSuffix(grantJSON, "}") + fmt.Sprintf(`,"actor":%q}`, self.Actor), privacy.Invalid, ref()},
			{"stale grant", grantHandler, session, grantJSON, privacy.Conflict, ref()},
			{"stale revocation", revokeHandler, session, `{"expectedVersion":3}`, privacy.Conflict, ref()},
			{"grant ID reused for revocation", revokeHandler, session, revokeJSON, privacy.Conflict, grantOp},
		} {
			t.Run(tc.name, func(t *testing.T) {
				before := get(headKey)
				decisionKey := key(text(headKey, "PK"), "DECISION#"+string(input.Purpose))
				decision := get(decisionKey)
				evidenceKey := key("CONSENT_OPERATION#"+string(tc.op), "EVIDENCE")
				evidence := get(evidenceKey)
				assertPrivacyHTTPError(t, post(tc.handler, tc.session, tc.op, tc.body), tc.code)
				if !reflect.DeepEqual(get(headKey), before) || !reflect.DeepEqual(get(decisionKey), decision) ||
					!reflect.DeepEqual(get(evidenceKey), evidence) {
					t.Fatal("rejected command changed consent state")
				}
			})
		}
		assertSuccess(t, post(revokeHandler, session, revokeOp, revokeJSON), 5, false)
		assertSuccess(t, post(revokeHandler, session, revokeOp, revokeJSON), 5, false)
		assertSuccess(t, post(grantHandler, session, grantOp, grantJSON), 4, true)
		out, err := client.Query(ctx, &dynamodb.QueryInput{
			TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
			ExpressionAttributeValues: item{":pk": stringValue("OUTBOX#PRIVACY")},
		})
		if err != nil || len(out.Items) != 6 {
			t.Fatalf("expected outbox additions only for the two HTTP mutations: %v", err)
		}

		t.Run("Gateway", func(t *testing.T) {
			const grantPath = "/privacidad/consentimientos"
			handle := store.NewGatewayHandler(nil)
			for _, tc := range []struct {
				name, path, route, body string
				resource                privacy.Ref
				version                 uint64
				active                  bool
			}{
				{"grant", grantPath, "POST " + grantPath,
					fmt.Sprintf(`{"subjectRef":%q,"purpose":%q,"policyVersion":2,"expectedVersion":5}`, subject, input.Purpose),
					"", 6, true},
				{"revoke", grantPath + "/" + string(next.ID) + "/revocaciones", "POST " + grantPath + "/{id}/revocaciones",
					`{"expectedVersion":6}`, next.ID, 7, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					op := ref()
					addGrant := func(sess domain.ReadSession, resource privacy.Ref, operation privacy.Ref) privacy.Ref {
						t.Helper()
						id := ref()
						row := gatewayGrantRow(id, sess.ID, sess.Actor, resource, string(sess.Kind), tc.route, now.Add(time.Hour))
						row["operationId"] = stringValue(string(operation))
						put(row)
						return id
					}
					post := func(grant privacy.Ref) *httptest.ResponseRecorder {
						t.Helper()
						event := gatewayGrantEvent(http.MethodPost, tc.path, tc.route, grant)
						event.Body = tc.body
						event.Headers = map[string]string{"Content-Type": "application/json", "Idempotency-Key": string(ref())}
						result, err := handle(ctx, event)
						if err != nil {
							t.Fatal(err)
						}
						response := httptest.NewRecorder()
						for name, value := range result.Headers {
							response.Header().Set(name, value)
						}
						response.WriteHeader(result.StatusCode)
						response.Body.WriteString(result.Body)
						return response
					}

					before := get(headKey)
					assertPrivacyHTTPError(t, post(addGrant(operator, tc.resource, ref())), privacy.Unauthorized)
					assertPrivacyHTTPError(t, post(addGrant(session, ref(), ref())), privacy.Unauthorized)
					if !reflect.DeepEqual(before, get(headKey)) {
						t.Fatal("rejected Gateway commands changed the consent head")
					}

					grant := addGrant(session, tc.resource, op)
					assertSuccess(t, post(grant), tc.version, tc.active)
					evidenceKey := key("CONSENT_OPERATION#"+string(op), "EVIDENCE")
					evidence := get(evidenceKey)
					committed := get(headKey)
					if len(evidence) == 0 {
						t.Fatal("missing evidence for the trusted operation ID")
					}
					assertSuccess(t, post(grant), tc.version, tc.active)
					if !reflect.DeepEqual(evidence, get(evidenceKey)) || !reflect.DeepEqual(committed, get(headKey)) {
						t.Fatal("Gateway retry changed consent state or evidence")
					}
				})
			}
			events, err := client.Query(ctx, &dynamodb.QueryInput{
				TableName: &table, ConsistentRead: aws.Bool(true), KeyConditionExpression: aws.String("PK = :pk"),
				ExpressionAttributeValues: item{":pk": stringValue("OUTBOX#PRIVACY")},
			})
			if err != nil || len(events.Items) != len(out.Items)+2 {
				t.Fatalf("expected one outbox event per Gateway consent mutation: %v", err)
			}
		})
	})
}

func assertPrivacyHTTPError(t *testing.T, response *httptest.ResponseRecorder, code privacy.Code) {
	t.Helper()
	correlation := privacy.Ref(response.Header().Get("X-Correlation-Id"))
	var envelope struct {
		Code    privacy.Code    `json:"code"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details"`
		TraceID privacy.Ref     `json:"traceId"`
	}
	decoder := json.NewDecoder(response.Body)
	decoder.DisallowUnknownFields()
	if response.Code != code.HTTPStatus() || response.Header().Get("Cache-Control") != "no-store" ||
		response.Header().Get("Content-Type") != "application/json" || !validOpaqueRef(correlation) ||
		decoder.Decode(&envelope) != nil || envelope.Code != code || envelope.Message == "" ||
		string(envelope.Details) != "{}" || envelope.TraceID != correlation || decoder.Decode(new(any)) != io.EOF {
		t.Fatalf("invalid canonical HTTP response for %s (status %d)", code, response.Code)
	}
}
