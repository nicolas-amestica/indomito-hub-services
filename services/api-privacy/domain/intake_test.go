package domain

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

const intakeJSON = `{"right":"ACCESS","contactChannel":"EMAIL","contactValue":"synthetic@EXAMPLE.test"}`

type testStore struct {
	mu                             sync.Mutex
	reads, reserves, commits       int
	attempt                        *Attempt
	reservation                    Reservation
	receipt                        Receipt
	readErr, reserveErr, commitErr error
}

func (s *testStore) Read(_ context.Context, _ KeyID, _ bool) (*Attempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if s.attempt != nil {
		value := *s.attempt
		return &value, s.readErr
	}
	return nil, s.readErr
}

func (s *testStore) Reserve(_ context.Context, r Reservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attempt != nil {
		return privacy.Conflict
	}
	s.reserves++
	s.reservation = r
	s.attempt = &Attempt{Fingerprint: r.Fingerprint, FirstSeen: r.FirstSeen}
	return s.reserveErr
}

func (s *testStore) Commit(_ context.Context, _ Reservation, receipt Receipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commits++
	s.receipt = receipt
	if s.commitErr == nil {
		s.attempt.Committed = true
	}
	return s.commitErr
}

func datedKey(t *testing.T, now time.Time) string {
	t.Helper()
	id, err := ulid.New(ulid.Timestamp(now), nil)
	if err != nil {
		t.Fatal(err)
	}
	return "v1_" + id.String()
}

func newTestIntake(t *testing.T, store Store, clock Clock, report func(privacy.Ref, privacy.Code)) *Intake {
	t.Helper()
	svc, err := NewIntake(store, clock, func(privacy.Right, time.Time) DeadlinePolicy {
		return DeadlinePolicy{3, 48 * time.Hour, 24 * time.Hour}
	}, make([]byte, 32), report)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func exerciseHTTP(t *testing.T, svc *Intake, keys []string, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/privacidad/solicitudes", strings.NewReader(body))
	for _, key := range keys {
		r.Header.Add("Idempotency-Key", key)
	}
	r.Header.Set("X-Correlation-Id", "01ARZ3NDEKTSV4RRFFQ69G5FAV")
	w := httptest.NewRecorder()
	correlation := privacy.NewCorrelation()
	input, err := DecodeIntake(r.Body, r.Header.Values("Idempotency-Key"))
	if err == nil {
		err = svc.Submit(r.Context(), input, keys[0], correlation)
	}
	if err != nil {
		if err := privacy.WriteError(w, correlation, err.(privacy.Code), 0); err != nil {
			t.Fatal(err)
		}
	} else if err := WriteIntakeReceipt(w, correlation); err != nil {
		t.Fatal(err)
	}

	id := w.Header().Get("X-Correlation-Id")
	parsed, parseErr := ulid.ParseStrict(id)
	if parseErr != nil || parsed.String() != id || id == r.Header.Get("X-Correlation-Id") {
		t.Fatal("missing or untrusted response correlation")
	}
	return w
}

func TestPublicIntakeHTTPContract(t *testing.T) {
	now := time.UnixMilli(1800000000000).UTC()
	fresh := datedKey(t, now)
	pending := &Attempt{FirstSeen: now}
	committed := &Attempt{FirstSeen: now.Add(-time.Hour), Committed: true}
	for _, tc := range []struct {
		name, key                                string
		existing                                 *Attempt
		readErr, reserveErr, commitErr, clockErr error
		reads, writes, incidents                 int
	}{
		{name: "new", key: fresh, reads: 1, writes: 1},
		{name: "pending", key: fresh, existing: pending, reads: 1},
		{name: "terminal with different fingerprint", key: fresh, existing: committed, reads: 1},
		{name: "expired replay", key: datedKey(t, now.Add(-48*time.Hour)), existing: &Attempt{FirstSeen: now.Add(-48 * time.Hour), Committed: true}, reads: 1},
		{name: "legacy exclusion", key: "legacy_1234567890", existing: &Attempt{}, reads: 1},
		{name: "legacy absent", key: "legacy_1234567890", reads: 1},
		{name: "old absent", key: datedKey(t, now.Add(-6*time.Minute)), reads: 1},
		{name: "future", key: datedKey(t, now.Add(time.Millisecond)), existing: committed},
		{name: "malformed reserved prefix", key: "v1_aaaaaaaaaaaaaaaa", existing: committed},
		{name: "read failure", key: fresh, readErr: privacy.Unavailable, reads: 1, incidents: 1},
		{name: "unresolved reservation", key: fresh, reserveErr: privacy.Unavailable, reads: 1, writes: 1, incidents: 1},
		{name: "commit failure", key: fresh, commitErr: privacy.Unavailable, reads: 1, writes: 1, incidents: 1},
		{name: "uncertain clock", key: fresh, clockErr: privacy.Unavailable, incidents: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &testStore{attempt: tc.existing, readErr: tc.readErr, reserveErr: tc.reserveErr, commitErr: tc.commitErr}
			var incidents int
			svc := newTestIntake(t, store, func() (time.Time, error) { return now, tc.clockErr }, func(id privacy.Ref, code privacy.Code) {
				if id == "" || code != privacy.Unavailable {
					t.Fatal("invalid incident")
				}
				incidents++
			})
			first := exerciseHTTP(t, svc, []string{tc.key}, intakeJSON)
			h := first.Header()
			if first.Code != http.StatusAccepted || first.Body.String() != `{"status":"RECEIVED"}` || len(h) != 3 ||
				h.Get("Content-Type") != "application/json" || h.Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected public receipt: %d %s %v", first.Code, first.Body, h)
			}
			wantCommits := tc.writes
			if tc.reserveErr != nil {
				wantCommits = 0
			}
			if store.reads != tc.reads || store.reserves != tc.writes || store.commits != wantCommits || incidents != tc.incidents {
				t.Fatal("unexpected persistence effects or incident")
			}
			retry := exerciseHTTP(t, svc, []string{tc.key}, intakeJSON)
			if retry.Code != first.Code || retry.Body.String() != first.Body.String() ||
				retry.Header().Get("X-Correlation-Id") == h.Get("X-Correlation-Id") || store.commits != wantCommits {
				t.Fatal("retry changed public result, reused correlation or repeated work")
			}
		})
	}
}

func TestIntakeRejectsInvalidHTTPInputsBeforeStorage(t *testing.T) {
	now := time.UnixMilli(1800000000000).UTC()
	key := datedKey(t, now)
	for _, tc := range []struct {
		keys []string
		body string
	}{
		{nil, intakeJSON}, {[]string{key, key}, intakeJSON}, {[]string{"invalid*123456789"}, intakeJSON},
		{[]string{key}, intakeJSON + "{}"}, {[]string{key}, `{`},
		{[]string{key}, strings.ReplaceAll(intakeJSON, "ACCESS", "UNKNOWN")},
		{[]string{key}, strings.ReplaceAll(intakeJSON, "contactValue", "ContactValue")},
		{[]string{key}, strings.ReplaceAll(intakeJSON, "synthetic@EXAMPLE.test", "invalid")},
		{[]string{key}, strings.ReplaceAll(intakeJSON, `"right":"ACCESS"`, `"right":"ACCESS","right":"ACCESS"`)},
	} {
		store := &testStore{}
		svc := newTestIntake(t, store, func() (time.Time, error) { return now, nil }, func(privacy.Ref, privacy.Code) { t.Fatal("unexpected incident") })
		w := exerciseHTTP(t, svc, tc.keys, tc.body)
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		if w.Code != 400 || len(envelope) != 4 || string(envelope["details"]) != "{}" ||
			string(envelope["traceId"]) != `"`+w.Header().Get("X-Correlation-Id")+`"` ||
			strings.Contains(w.Body.String(), "EXAMPLE.test") || store.reads != 0 || store.reserves != 0 {
			t.Fatal("validation leaked input or touched persistence")
		}
	}
}

func TestConcurrentIntakeAdmitsOne(t *testing.T) {
	now := time.UnixMilli(1800000000000).UTC()
	key := datedKey(t, now)
	store := &testStore{}
	svc := newTestIntake(t, store, func() (time.Time, error) { return now, nil }, func(privacy.Ref, privacy.Code) { t.Error("unexpected incident") })
	var group sync.WaitGroup
	for range 32 {
		group.Go(func() {
			input, err := DecodeIntake(strings.NewReader(intakeJSON), []string{key})
			if err != nil {
				t.Error(err)
				return
			}
			if err := svc.Submit(context.Background(), input, key, privacy.NewCorrelation()); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if store.commits != 1 || store.reserves != 1 || store.receipt.Request.State != privacy.Received ||
		store.receipt.Request.Version != 1 || store.receipt.ContactValue != "synthetic@example.test" ||
		!store.receipt.Request.ReceivedAt.Equal(now) || store.receipt.Deadline.PolicyVersion != 3 {
		t.Fatal("incorrect committed intake")
	}
}
