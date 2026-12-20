package domain

import (
	"testing"
	"time"
)

func TestAdmissionAndReplayBoundaries(t *testing.T) {
	t0 := time.UnixMilli(1800000000000).UTC()
	if !admissible(t0, t0) || !admissible(t0, t0.Add(admissionWindow)) ||
		admissible(t0, t0.Add(-time.Millisecond)) || admissible(t0, t0.Add(admissionWindow+time.Millisecond)) {
		t.Fatal("incorrect admission window")
	}
	attempt := Attempt{Fingerprint: [32]byte{1}, FirstSeen: t0, Committed: true}
	if !attempt.Replays(attempt.Fingerprint, t0) ||
		!attempt.Replays(attempt.Fingerprint, t0.Add(replayWindow-time.Nanosecond)) ||
		attempt.Replays(attempt.Fingerprint, t0.Add(replayWindow)) ||
		attempt.Replays([32]byte{2}, t0) || attempt.Replays(attempt.Fingerprint, t0.Add(-time.Nanosecond)) {
		t.Fatal("incorrect replay window or fingerprint comparison")
	}
	attempt.Committed = false
	if attempt.Replays(attempt.Fingerprint, t0) {
		t.Fatal("pending attempt replayed")
	}
	attempt.Committed = true
	attempt.FirstSeen = time.Time{}
	if attempt.Replays(attempt.Fingerprint, t0) {
		t.Fatal("attempt missing t0 replayed")
	}
}
