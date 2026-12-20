package domain

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

const admissionWindow = 5 * time.Minute
const replayWindow = 24 * time.Hour

func validKey(key string) bool {
	if len(key) < 16 || len(key) > 128 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

func keyTime(key string) (time.Time, bool) {
	id, err := ulid.ParseStrict(strings.TrimPrefix(key, "v1_"))
	if err != nil || "v1_"+id.String() != key {
		return time.Time{}, false
	}
	return time.UnixMilli(int64(id.Time())).UTC(), true
}

func admissible(issued, now time.Time) bool {
	return !issued.After(now) && !issued.Before(now.Add(-admissionWindow))
}

// KeyID is the digest of an attempt key within the fixed public intake scope.
type KeyID [sha256.Size]byte

// Reservation identifies the sole owner of an intake attempt.
type Reservation struct {
	Key         KeyID
	Fingerprint [sha256.Size]byte
	Fence       privacy.Ref
	FirstSeen   time.Time
}

// Attempt is the durable state consulted for replay and exclusion.
type Attempt struct {
	Fingerprint [sha256.Size]byte
	FirstSeen   time.Time
	Committed   bool
}

// Replays reports whether a terminal attempt matches inside its original window.
func (a Attempt) Replays(candidate [sha256.Size]byte, now time.Time) bool {
	return a.Committed && !a.FirstSeen.IsZero() && !now.Before(a.FirstSeen) &&
		now.Before(a.FirstSeen.Add(replayWindow)) && hmac.Equal(a.Fingerprint[:], candidate[:])
}

// Store persists intake in the fixed public scope. Read checks the exact legacy
// record before the versioned one. An exclusion is an existing nonterminal attempt.
type Store interface {
	Read(context.Context, KeyID, bool) (*Attempt, error)
	Reserve(context.Context, Reservation) error
	Commit(context.Context, Reservation, Receipt) error
}

// DurableIntakeStore persiste la reserva y el trabajo original de forma atómica.
type DurableIntakeStore interface {
	Store
	Admit(context.Context, Reservation, Receipt, privacy.Correlation) error
}

// Clock supplies trusted server time and reports clock uncertainty.
type Clock func() (time.Time, error)
