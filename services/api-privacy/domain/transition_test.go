package domain

import (
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

const (
	testRequestRef  privacy.Ref = "01J00000000000000000000001"
	testOperatorRef privacy.Ref = "01J00000000000000000000002"
	testEvidenceRef privacy.Ref = "01J00000000000000000000003"
	testSubjectRef  privacy.Ref = "01J00000000000000000000004"
	testTripRef     privacy.Ref = "01J00000000000000000000005"
)

func transitionFixture(action TransitionType, state privacy.RequestState) (RequestSnapshot, TransitionInput, Operator, TransitionFacts, time.Time) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	receivedAt := now.Add(-time.Hour)
	current := RequestSnapshot{
		RequestVersion: privacy.RequestVersion{Right: privacy.Access, State: state, Version: 3, ReceivedAt: receivedAt},
		ID:             testRequestRef, AssignedTo: testOperatorRef, Claimant: testSubjectRef,
		Scope:    privacy.Scope{Subject: testSubjectRef, Trip: testTripRef},
		Deadline: Deadline{PolicyVersion: 1, DueAt: receivedAt.Add(24 * time.Hour), AlertAt: receivedAt.Add(12 * time.Hour)},
	}
	input := TransitionInput{Type: action, ExpectedVersion: current.Version, EvidenceRef: testEvidenceRef}
	if action == Close {
		input.EvidenceRef = ""
	}
	operator := Operator{Actor: testOperatorRef, Permissions: []TransitionType{action}}
	facts := TransitionFacts{
		Evidence: TransitionEvidence{
			Ref: testEvidenceRef, Type: action, RequestID: current.ID, RequestVersion: current.Version,
			ManifestVersion: 2, AuthorityVersion: 1, IdentityVerified: true, DenialCovered: true, NeutralResponse: true,
		},
		Manifest: CoverageManifest{RequestID: current.ID, Right: current.Right, Version: 2, Complete: true},
		Authority: privacy.AuthorityRecord{
			Actor: current.Claimant, Scope: current.Scope, Version: 1, Evidence: testEvidenceRef,
			Kind: privacy.Self, ValidFrom: receivedAt, ExpiresAt: now.Add(time.Hour),
			Rights: []privacy.Right{privacy.Access},
		},
	}
	return current, input, operator, facts, now
}

func TestTransitionStateMatrix(t *testing.T) {
	states := []privacy.RequestState{privacy.Received, privacy.Verifying, privacy.InReview, privacy.Executing, privacy.Responded, privacy.Closed}
	for _, tc := range []struct {
		action   TransitionType
		from, to privacy.RequestState
		decision Decision
	}{
		{BeginVerification, privacy.Received, privacy.Verifying, ""},
		{Verify, privacy.Verifying, privacy.InReview, ""},
		{Start, privacy.InReview, privacy.Executing, ""},
		{DenyUnverified, privacy.Verifying, privacy.Responded, Unverified},
		{Deny, privacy.InReview, privacy.Responded, Refused},
		{Resolve, "", "", ""},
		{Close, "", "", ""},
		{UpdateResponse, "", "", ""},
	} {
		for _, state := range states {
			t.Run(string(tc.action)+"/"+string(state), func(t *testing.T) {
				current, input, actor, facts, now := transitionFixture(tc.action, state)
				next, err := ApplyTransition(current, input, actor, facts, now)
				if state != tc.from {
					if err != privacy.Conflict || next != (RequestSnapshot{}) {
						t.Fatalf("rejection = %v, returned snapshot = %t", err, next != (RequestSnapshot{}))
					}
					return
				}
				want := current
				want.State, want.Version, want.Decision, want.UpdatedAt = tc.to, current.Version+1, tc.decision, now
				if err != nil || next != want {
					t.Fatalf("transition mismatch, error = %v", err)
				}
				if replay, err := ApplyTransition(next, input, actor, facts, now); err != privacy.Conflict || replay != (RequestSnapshot{}) {
					t.Fatalf("stale replay = %v", err)
				}
			})
		}
	}
}

func TestTransitionGuards(t *testing.T) {
	type fixture struct {
		current RequestSnapshot
		input   TransitionInput
		actor   Operator
		facts   TransitionFacts
		now     time.Time
	}
	for _, tc := range []struct {
		name   string
		change func(*fixture)
		code   privacy.Code
		status int
	}{
		{"session", func(f *fixture) { f.actor.Actor = "" }, privacy.Unauthorized, 401},
		{"permission", func(f *fixture) { f.actor.Permissions = []TransitionType{Start} }, privacy.Forbidden, 403},
		{"assignment", func(f *fixture) { f.current.AssignedTo = testSubjectRef }, privacy.NotFound, 404},
		{"missing object", func(f *fixture) { f.current.ID = "" }, privacy.NotFound, 404},
		{"future version", func(f *fixture) { f.input.ExpectedVersion++ }, privacy.Conflict, 409},
		{"overflow", func(f *fixture) { f.current.Version = ^uint64(0); f.input.ExpectedVersion = f.current.Version }, privacy.Conflict, 409},
		{"wrong evidence reference", func(f *fixture) { f.input.EvidenceRef = testTripRef }, privacy.Conflict, 409},
		{"wrong evidence type", func(f *fixture) { f.facts.Evidence.Type = Start }, privacy.Conflict, 409},
		{"wrong evidence object", func(f *fixture) { f.facts.Evidence.RequestID = testTripRef }, privacy.Conflict, 409},
		{"stale evidence", func(f *fixture) { f.facts.Evidence.RequestVersion-- }, privacy.Conflict, 409},
		{"identity", func(f *fixture) { f.facts.Evidence.IdentityVerified = false }, privacy.Conflict, 409},
		{"authority version", func(f *fixture) { f.facts.Authority.Version++ }, privacy.Conflict, 409},
		{"revoked authority", func(f *fixture) { f.facts.Authority.Revoked = true }, privacy.NotFound, 404},
		{"ambiguous authority", func(f *fixture) { f.facts.Authority.Ambiguous = true }, privacy.NotFound, 404},
		{"expired authority", func(f *fixture) { f.facts.Authority.ExpiresAt = f.now }, privacy.NotFound, 404},
		{"wrong right", func(f *fixture) { f.facts.Authority.Rights = []privacy.Right{privacy.Erasure} }, privacy.NotFound, 404},
		{"wrong scope", func(f *fixture) { f.facts.Authority.Scope.Trip = testRequestRef }, privacy.NotFound, 404},
		{"unknown relationship", func(f *fixture) { f.facts.Authority.Kind = "COURSE_COORDINATOR" }, privacy.NotFound, 404},
		{"incomplete manifest", func(f *fixture) { f.facts.Manifest.Complete = false }, privacy.Conflict, 409},
		{"stale manifest", func(f *fixture) { f.facts.Manifest.Version++ }, privacy.Conflict, 409},
		{"wrong manifest right", func(f *fixture) { f.facts.Manifest.Right = privacy.Erasure }, privacy.Conflict, 409},
		{"wrong manifest object", func(f *fixture) { f.facts.Manifest.RequestID = testTripRef }, privacy.Conflict, 409},
		{"backward clock", func(f *fixture) { f.now = f.current.ReceivedAt.Add(-time.Second) }, privacy.Unavailable, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current, input, actor, facts, now := transitionFixture(Verify, privacy.Verifying)
			f := fixture{current, input, actor, facts, now}
			tc.change(&f)
			before := f.current
			next, err := ApplyTransition(f.current, f.input, f.actor, f.facts, f.now)
			if err != tc.code || next != (RequestSnapshot{}) || f.current != before {
				t.Fatalf("rejection = %v, want %v without state change", err, tc.code)
			}
			response := httptest.NewRecorder()
			correlation := privacy.NewCorrelation()
			if err := privacy.WriteError(response, correlation, tc.code, 0); err != nil {
				t.Fatal(err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if response.Code != tc.status || len(body) != 4 || string(body["code"]) != `"`+string(tc.code)+`"` ||
				len(body["message"]) == 0 || string(body["details"]) != "{}" ||
				string(body["traceId"]) != `"`+string(correlation.ID())+`"` ||
				response.Header().Get("X-Correlation-Id") != string(correlation.ID()) ||
				response.Header().Get("Cache-Control") != "no-store" ||
				strings.Contains(response.Body.String(), string(testEvidenceRef)) {
				t.Fatalf("unexpected HTTP error contract: %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestTransitionRevalidatesAuthorityAndDenial(t *testing.T) {
	current, input, actor, facts, now := transitionFixture(Start, privacy.InReview)
	facts.Authority.Revoked = true
	if next, err := ApplyTransition(current, input, actor, facts, now); err != privacy.NotFound || next != (RequestSnapshot{}) {
		t.Fatalf("START with revoked authority = %v", err)
	}
	for _, action := range []TransitionType{Deny, DenyUnverified} {
		state := privacy.InReview
		if action == DenyUnverified {
			state = privacy.Verifying
		}
		current, input, actor, facts, now := transitionFixture(action, state)
		facts.Evidence.DenialCovered = false
		if next, err := ApplyTransition(current, input, actor, facts, now); err != privacy.Conflict || next != (RequestSnapshot{}) {
			t.Fatalf("%s without denial coverage = %v", action, err)
		}
	}
	current, input, actor, facts, now = transitionFixture(DenyUnverified, privacy.Verifying)
	facts.Evidence.NeutralResponse = false
	if next, err := ApplyTransition(current, input, actor, facts, now); err != privacy.Conflict || next != (RequestSnapshot{}) {
		t.Fatalf("DENY_UNVERIFIED without neutral response = %v", err)
	}
}

func TestDecodeTransitionHTTPBody(t *testing.T) {
	evidence := `"evidenceRef":"` + string(testEvidenceRef) + `"`
	valid := `{"type":"VERIFY","expectedVersion":3,` + evidence + `}`
	for _, tc := range []struct {
		body string
		want TransitionInput
	}{
		{valid, TransitionInput{Verify, 3, testEvidenceRef}},
		{`{"type":"CLOSE","expectedVersion":3}`, TransitionInput{Close, 3, ""}},
	} {
		if got, err := DecodeTransition(strings.NewReader(tc.body)); err != nil || got != tc.want {
			t.Fatalf("valid input: got %+v, error %v", got, err)
		}
	}
	for _, body := range []string{
		`[]`, `null`, `{}`, valid + `{}`, valid[:len(valid)-1],
		`{"type":"VERIFY","expectedVersion":3}`,
		`{"type":"verify","expectedVersion":3,` + evidence + `}`,
		`{"Type":"VERIFY","expectedVersion":3,` + evidence + `}`,
		`{"type":"VERIFY","expectedVersion":3,"expectedVersion":3,` + evidence + `}`,
		`{"type":"VERIFY","expectedVersion":3,` + evidence + `,"actor":"private"}`,
		`{"type":"VERIFY","expectedVersion":3,"evidenceRef":"private"}`,
		`{"type":"CLOSE","expectedVersion":3,` + evidence + `}`,
		`{"type":"CLOSE","expectedVersion":3,"evidenceRef":null}`,
		`{"type":"CLOSE","expectedVersion":3,"evidenceRef":""}`,
	} {
		if got, err := DecodeTransition(strings.NewReader(body)); (err != privacy.Invalid && err != privacy.Malformed) || got != (TransitionInput{}) {
			t.Fatalf("invalid input %q: got %+v, error %v", body, got, err)
		}
	}
	for _, version := range []string{`"3"`, "null", "0", "-1", "1.5", "3.0", "3e0", "18446744073709551616"} {
		body := `{"type":"VERIFY","expectedVersion":` + version + "," + evidence + "}"
		if _, err := DecodeTransition(strings.NewReader(body)); err != privacy.Invalid {
			t.Fatalf("version %s: error = %v", version, err)
		}
	}
}

func TestRequestViewHTTPBody(t *testing.T) {
	current, input, actor, facts, now := transitionFixture(DenyUnverified, privacy.Verifying)
	next, err := ApplyTransition(current, input, actor, facts, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		snapshot RequestSnapshot
		want     map[string]any
	}{
		{current, map[string]any{"id": string(current.ID), "right": "ACCESS", "state": "VERIFYING", "version": float64(3),
			"receivedAt": "2026-01-02T11:00:00Z", "updatedAt": "2026-01-02T11:00:00Z"}},
		{next, map[string]any{"id": string(current.ID), "right": "ACCESS", "state": "RESPONDED", "version": float64(4),
			"receivedAt": "2026-01-02T11:00:00Z", "updatedAt": "2026-01-02T12:00:00Z", "decision": "UNVERIFIED"}},
	} {
		wire, err := json.Marshal(tc.snapshot.View())
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(wire, &got); err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("RequestView JSON = %s, error = %v", wire, err)
		}
	}
}
