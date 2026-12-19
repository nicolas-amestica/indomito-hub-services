package privacy

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
)

const synthetic = "synthetic-run:00.000.000-0;phone:+56000000000;token:fixture;provider:{fixture}"

func ref() Ref { return NewCorrelation().ID() }

func TestAuthorityAndConsent(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	q := AuthorityQuery{Actor: ref(), Scope: Scope{ref(), ref()}, Purpose: OptionalPhoto}
	record := AuthorityRecord{
		Actor: q.Actor, Scope: q.Scope, Kind: LegalRepresentative, Version: 1,
		Evidence: ref(), ValidFrom: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
		Purposes: []Purpose{OptionalPhoto},
	}
	for _, tc := range []struct {
		name   string
		change func(*AuthorityRecord)
	}{
		{"other subject", func(r *AuthorityRecord) { r.Scope.Subject = ref() }},
		{"other trip", func(r *AuthorityRecord) { r.Scope.Trip = ref() }},
		{"other actor", func(r *AuthorityRecord) { r.Actor = ref() }},
		{"not yet valid", func(r *AuthorityRecord) { r.ValidFrom = now.Add(time.Second) }},
		{"expired", func(r *AuthorityRecord) { r.ExpiresAt = now }},
		{"revoked", func(r *AuthorityRecord) { r.Revoked = true }},
		{"ambiguous", func(r *AuthorityRecord) { r.Ambiguous = true }},
		{"course", func(r *AuthorityRecord) { r.Kind = "COURSE_COORDINATOR" }},
		{"legacy", func(r *AuthorityRecord) { *r = AuthorityRecord{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := record
			tc.change(&changed)
			if err := Authorize(now, q, changed, nil); err != NotFound {
				t.Fatalf("got %v, want uniform not found", err)
			}
		})
	}
	if err := Authorize(now, q, record, errors.New(synthetic)); err != Unavailable {
		t.Fatalf("lookup error: %v", err)
	}
	missingExpiry := record
	missingExpiry.ValidFrom = time.Time{}.Add(-2 * time.Hour)
	missingExpiry.ExpiresAt = time.Time{}
	if err := Authorize(time.Time{}.Add(-time.Hour), q, missingExpiry, nil); err != NotFound {
		t.Fatalf("missing expiry with pre-zero clock: %v", err)
	}
	legacy := Consent{}
	if legacy.AllowsOptionalUse(now, q.Scope.Subject, q.Purpose, 1, 1) {
		t.Fatal("missing consent allowed optional use")
	}
	first, err := ChangeConsent(now, q, record, nil, legacy, 0, 1, true, ref())
	if err != nil || !first.AllowsOptionalUse(now, q.Scope.Subject, q.Purpose, 1, 1) ||
		first.AllowsOptionalUse(now, q.Scope.Subject, OptionalMarketing, 1, 1) ||
		first.AllowsOptionalUse(now, q.Scope.Subject, q.Purpose, 2, 1) {
		t.Fatalf("invalid grant: %v", err)
	}

	if first.AllowsOptionalUse(now.Add(-time.Nanosecond), q.Scope.Subject, q.Purpose, 1, 1) ||
		first.AllowsOptionalUse(time.Time{}, q.Scope.Subject, q.Purpose, 1, 1) ||
		first.AllowsOptionalUse(now, q.Scope.Subject, q.Purpose, 1, 0) {
		t.Fatal("optional use allowed without current time or version evidence")
	}

	// Simula la frontera CAS del futuro adaptador con dos candidatos sobre v1.
	var head atomic.Pointer[Consent]
	head.Store(&first)
	var winners atomic.Int32
	var group sync.WaitGroup
	for range 2 {
		group.Go(func() {
			revoked, err := ChangeConsent(now.Add(time.Second), q, record, nil, first, 1, 1, false, ref())
			if err != nil {
				t.Error(err)
				return
			}
			if head.CompareAndSwap(&first, &revoked) {
				winners.Add(1)
			}
		})
	}
	group.Wait()
	revoked := head.Load()
	afterRevocation := now.Add(time.Second)
	if winners.Load() != 1 || revoked.Version != 2 ||
		revoked.AllowsOptionalUse(afterRevocation, q.Scope.Subject, q.Purpose, 1, revoked.Version) ||
		first.AllowsOptionalUse(afterRevocation, q.Scope.Subject, q.Purpose, 1, revoked.Version) || !first.Granted {
		t.Fatal("expected one revocation and preserved grant evidence")
	}
	if _, err := ChangeConsent(now, q, record, nil, *head.Load(), 1, 1, true, ref()); err != Conflict {
		t.Fatalf("stale version: %v", err)
	}
}

func TestAuthorizeRecipient(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	actor, other := ref(), ref()
	scope := Scope{ref(), ref()}
	record := AuthorityRecord{
		Actor: actor, Scope: scope, Kind: LegalRepresentative, Version: 1,
		Evidence: ref(), ValidFrom: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour),
		Rights:   []Right{Access, Portability, Rectification, Erasure, Objection, Restriction},
		Purposes: []Purpose{OptionalPhoto, OptionalMarketing},
	}
	for _, tc := range []struct {
		name      string
		right     Right
		purpose   Purpose
		recipient Ref
		want      error
	}{
		{"access", Access, "", actor, nil},
		{"portability", Portability, "", actor, nil},
		{"wrong recipient", Access, "", other, NotFound},
		{"missing recipient", Access, "", "", NotFound},
		{"rectification", Rectification, "", actor, NotFound},
		{"erasure", Erasure, "", actor, NotFound},
		{"objection", Objection, "", actor, NotFound},
		{"restriction", Restriction, "", actor, NotFound},
		{"photo", "", OptionalPhoto, actor, NotFound},
		{"marketing", "", OptionalMarketing, actor, NotFound},
		{"mixed", Access, OptionalPhoto, actor, Invalid},
		{"missing", "", "", actor, Invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := AuthorityQuery{Actor: actor, Scope: scope, Right: tc.right, Purpose: tc.purpose}
			if err := AuthorizeRecipient(now, query, record, nil, tc.recipient); err != tc.want {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	query := AuthorityQuery{Actor: actor, Scope: scope, Right: Access}
	portabilityOnly := record
	portabilityOnly.Rights = []Right{Portability}
	if err := AuthorizeRecipient(now, query, portabilityOnly, nil, actor); err != NotFound {
		t.Fatalf("different delivery right: %v", err)
	}
	if err := AuthorizeRecipient(now, query, record, errors.New(synthetic), actor); err != Unavailable {
		t.Fatalf("lookup failure: %v", err)
	}

	record.Revoked = true
	if err := AuthorizeRecipient(now, query, record, nil, actor); err != NotFound {
		t.Fatalf("revoked recipient: %v", err)
	}
}

func TestRetentionDryRun(t *testing.T) {
	now := time.Now().UTC()
	copy := RetentionCopy{
		ID: ref(), Category: "privacy-evidence", Owner: ref(), Trigger: ref(), Domain: DomainPrivacy,
		Version: 1, Classification: Restricted, Kind: EvidenceData, Shape: ScalarCopy, TriggeredAt: now.Add(-time.Hour),
	}
	policy := RetentionPolicy{
		Version: 1, Domain: copy.Domain, Category: copy.Category, Owner: copy.Owner,
		Purpose: ref(), Basis: ref(), Trigger: copy.Trigger, Disposition: Delete,
		Copies: []Ref{copy.ID}, Approval: ref(), Duration: time.Hour,
		Schemas: map[Ref]CopySchema{copy.ID: {Shape: ScalarCopy, Kind: EvidenceData}},
	}
	const currentHoldRevision = 2
	holds := HoldSnapshot{Copy: copy.ID, CopyVersion: copy.Version, Revision: currentHoldRevision, Complete: true}
	if got := ReviewRetention(now, copy, policy, holds, currentHoldRevision, nil); got != DryRunCandidate {
		t.Fatalf("got %s", got)
	}
	for _, revisions := range [][2]uint64{{0, 0}, {0, 2}, {1, 2}, {3, 2}, {2, 0}} {
		empty := holds
		empty.Revision = revisions[0]
		if got := ReviewRetention(now, copy, policy, empty, revisions[1], nil); got != ReviewRequired {
			t.Errorf("empty snapshot revision %d, current revision %d: %s", revisions[0], revisions[1], got)
		}
	}
	unapproved := policy
	unapproved.Approval = ""
	if got := ReviewRetention(now, copy, unapproved, holds, currentHoldRevision, nil); got != ReviewRequired {
		t.Fatalf("unapproved policy: %s", got)
	}
	incomplete := holds
	incomplete.Complete = false
	if got := ReviewRetention(now, copy, policy, incomplete, currentHoldRevision, nil); got != ReviewRequired {
		t.Fatalf("incomplete hold snapshot: %s", got)
	}
	if got := ReviewRetention(now, copy, policy, holds, currentHoldRevision, errors.New(synthetic)); got != ReviewRequired {
		t.Fatalf("lookup failure: %s", got)
	}
	legacy := copy
	legacy.Classification = ""
	if got := ReviewRetention(now, legacy, policy, holds, currentHoldRevision, nil); got != ReviewRequired {
		t.Fatalf("legacy classification: %s", got)
	}
	holds.Holds = []LegalHold{{ID: ref(), Copy: copy.ID, PrivateBasis: ref(), Owner: ref(), ActiveFrom: now.Add(-time.Hour)}}
	if got := ReviewRetention(now, copy, policy, holds, currentHoldRevision, nil); got != PreserveHeld {
		t.Fatalf("active hold: %s", got)
	}
	holds.Holds[0].Release = ref()
	originalStart := holds.Holds[0].ActiveFrom
	holds.Holds[0].ActiveFrom = time.Time{}.Add(-time.Second)
	if got := ReviewRetention(now, copy, policy, holds, currentHoldRevision, nil); got != PreserveHeld {
		t.Fatalf("missing release date with pre-zero start: %s", got)
	}
	holds.Holds[0].ActiveFrom = originalStart
	for _, releaseTime := range []time.Time{now.Add(time.Hour), now.Add(-2 * time.Hour), {}} {
		holds.Holds[0].ReleasedAt = releaseTime
		if got := ReviewRetention(now, copy, policy, holds, currentHoldRevision, nil); got != PreserveHeld {
			t.Fatalf("ineffective release at %v: %s", releaseTime, got)
		}
	}
	holds.Holds[0].ReleasedAt = now
	if got := ReviewRetention(now, copy, policy, holds, currentHoldRevision, nil); got != DryRunCandidate {
		t.Fatalf("released hold: %s", got)
	}
	if got := ReviewRetention(now, copy, policy, holds, currentHoldRevision+1, nil); got != ReviewRequired {
		t.Fatalf("stale release snapshot: %s", got)
	}
	holds.CopyVersion++
	if got := ReviewRetention(now, copy, policy, holds, currentHoldRevision, nil); got != ReviewRequired {
		t.Fatalf("stale hold snapshot: %s", got)
	}
}

func TestEventActor(t *testing.T) {
	id, aggregate, actor := ref(), ref(), ref()
	correlation, now := NewCorrelation(), time.Now()
	for _, kind := range []EventType{RequestReceived, DeliveryAcknowledged, RetentionReviewed} {
		for _, invalid := range []Ref{"", Ref(synthetic)} {
			if _, err := NewEvent(id, aggregate, invalid, correlation, 1, kind, DomainPrivacy, Success, now); err != Invalid {
				t.Fatalf("%s accepted invalid actor: %v", kind, err)
			}
		}
		event, err := NewEvent(id, aggregate, actor, correlation, 1, kind, DomainPrivacy, Success, now)
		if err != nil || event.envelope.Actor != actor {
			t.Fatalf("%s did not retain valid actor: %v", kind, err)
		}
	}
	event, err := NewAnonymousRequestEvent(id, aggregate, correlation, 1, DomainPrivacy, Success, now)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(event)
	if err != nil || strings.Contains(string(body), "actorRef") || event.envelope.Type != RequestReceived {
		t.Fatalf("invalid anonymous event: %s, %v", body, err)
	}
}

func TestNeutralEventEntropy(t *testing.T) {
	id, aggregate, principal := ref(), ref(), ref()
	correlation, now := NewCorrelation(), time.Now()
	first := [10]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	second := [10]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 11}
	entropy := bytes.NewReader(append(first[:], second[:]...))

	for version, want := range [][10]byte{first, second} {
		eventID := ref()
		event, evidence, err := newNeutralEvent(entropy, eventID, aggregate, principal, correlation,
			uint64(version+1), DeliveryAcknowledged, DomainPrivacy, Success, now)
		if err != nil {
			t.Fatal(err)
		}
		actor, err := ulid.ParseStrict(string(evidence.Actor))
		if err != nil || !bytes.Equal(actor.Entropy(), want[:]) || event.envelope.Actor != evidence.Actor ||
			evidence.EventID != eventID || evidence.Principal != principal {
			t.Fatal("expected independent entropy and matching private evidence")
		}
	}

	event, evidence, err := newNeutralEvent(bytes.NewReader(first[:9]), id, aggregate, principal, correlation,
		3, DeliveryAcknowledged, DomainPrivacy, Success, now)
	if err != Internal || event != (Event{}) || evidence != (NeutralEvidence{}) {
		t.Fatal("incomplete entropy must fail without an event or private evidence")
	}
}

func TestNeutralAuditHistory(t *testing.T) {
	aggregate, principal := ref(), ref()
	build := func(aggregate Ref, version uint64) (Event, NeutralEvidence) {
		t.Helper()
		event, evidence, err := NewNeutralEvent(ref(), aggregate, principal, NewCorrelation(),
			version, DeliveryAcknowledged, DomainPrivacy, Success, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return event, evidence
	}
	first, private := build(aggregate, 1)
	second, nextPrivate := build(aggregate, 2)
	disputed, _ := build(aggregate, 1)
	foreign, _ := build(ref(), 3)
	if private.Actor == nextPrivate.Actor || private.Principal != principal {
		t.Fatal("invalid neutral binding")
	}
	body, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 10 || strings.Contains(string(body), string(principal)) ||
		!strings.Contains(string(body), string(private.Actor)) {
		t.Fatalf("invalid event envelope %s", body)
	}
	if _, err := NewAnonymousRequestEvent(Ref(synthetic), aggregate, NewCorrelation(), 1,
		DomainPrivacy, Success, time.Now()); err != Invalid {
		t.Fatalf("unsafe input: %v", err)
	}
	history := ProjectHistory(aggregate, []Event{second, first, first, foreign})
	if len(history) != 2 || history[0] != first || history[1] != second {
		t.Fatal("history lost a version or included a duplicate or foreign event")
	}
	history = ProjectHistory(aggregate, []Event{second, disputed, first, disputed})
	if len(history) != 1 || history[0] != second {
		t.Fatal("contested version became visible")
	}
	for _, perm := range []AuditOperation{AuditRead, AuditWrite, AuditRetention} {
		for _, operation := range []AuditOperation{AuditRead, AuditWrite, AuditRetention} {
			err := AuthorizeAudit(perm, operation, aggregate, aggregate, nil)
			if (perm == operation && err != nil) || (perm != operation && err != Forbidden) {
				t.Fatalf("%s/%s: %v", perm, operation, err)
			}
		}
	}
	if err := AuthorizeAudit(AuditRead, AuditRead, aggregate, ref(), nil); err != NotFound {
		t.Fatalf("cross-scope audit: %v", err)
	}
}

func TestErrorHTTPContract(t *testing.T) {
	cases := map[Code]int{Invalid: 400, Malformed: 400, Unauthorized: 401,
		TokenExpired: 401, Forbidden: 403, NotFound: 404, Conflict: 409, Internal: 500,
		TooLarge: 413, UnsupportedMedia: 415, RateLimited: 429, Unavailable: 503,
		UpstreamError: 502, UpstreamTimeout: 502, Code(synthetic): 500}
	for code, status := range cases {
		t.Run(code.Error(), func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			forged := string(ref())
			request.Header.Add("X-Correlation-Id", forged)
			request.Header.Add("X-Correlation-Id", synthetic)
			request.Header.Set("Traceparent", synthetic)
			w := httptest.NewRecorder()
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, key := range []string{"Location", "Content-Disposition", "Content-Length",
					"ETag", "Last-Modified", "Set-Cookie", "X-Arbitrary", "Trailer", "Retry-After",
					"Content-Type", "Cache-Control", "X-Correlation-Id"} {
					w.Header().Add(key, synthetic)
					w.Header().Add(key, synthetic)
				}
				w.Header()["etag"] = []string{synthetic}
				if err := WriteError(w, NewCorrelation(), code, 3); err != nil {
					t.Fatal(err)
				}
			})
			handler.ServeHTTP(w, request)
			result := w.Result()
			defer func() {
				if err := result.Body.Close(); err != nil {
					t.Error(err)
				}
			}()
			headers := result.Header
			trace := Ref(headers.Get("X-Correlation-Id"))
			if result.StatusCode != status || !trace.valid() || string(trace) == forged ||
				w.Header().Get("Trailer") != "" {
				t.Fatalf("invalid HTTP response: %d %v", result.StatusCode, headers)
			}
			wantHeaders := http.Header{
				"Cache-Control": {"no-store"}, "Content-Type": {"application/json"},
				"X-Correlation-Id": {string(trace)},
			}
			if code == RateLimited || code == Unavailable {
				wantHeaders.Set("Retry-After", "3")
			}
			if !reflect.DeepEqual(headers, wantHeaders) {
				t.Fatalf("headers = %v, want %v", headers, wantHeaders)
			}
			var fields map[string]json.RawMessage
			if err := json.NewDecoder(result.Body).Decode(&fields); err != nil {
				t.Fatal(err)
			}
			if len(fields) != 4 || string(fields["details"]) != "{}" ||
				string(fields["code"]) != `"`+code.Error()+`"` ||
				string(fields["traceId"]) != `"`+string(trace)+`"` || len(fields["message"]) < 3 ||
				strings.Contains(w.Body.String(), "fixture") {
				t.Fatalf("invalid error envelope: %s", w.Body.String())
			}
		})
	}
}

func TestErrorRetryWithoutEstimate(t *testing.T) {
	for code, want := range map[Code]string{RateLimited: "1", Unavailable: ""} {
		w := httptest.NewRecorder()
		w.Header().Set("Retry-After", "99")
		if err := WriteError(w, NewCorrelation(), code, 0); err != nil {
			t.Fatal(err)
		}
		if got := w.Header().Get("Retry-After"); got != want {
			t.Errorf("%s: Retry-After = %q, want %q", code, got, want)
		}
	}
}

func TestRequestVersion(t *testing.T) {
	current := RequestVersion{Right: Access, State: Received, Version: 1, ReceivedAt: time.Now()}
	if err := current.CheckVersion(1); err != nil {
		t.Fatal(err)
	}
	if err := current.CheckVersion(0); err != Conflict {
		t.Fatalf("stale version: %v", err)
	}
	current.Right = "unknown"
	if err := current.CheckVersion(1); err != Invalid {
		t.Fatalf("unknown right: %v", err)
	}
}
