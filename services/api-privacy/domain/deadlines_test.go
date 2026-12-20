package domain

import (
	"testing"
	"time"
)

func TestCalculateDeadline(t *testing.T) {
	received := time.Date(2026, 12, 19, 12, 0, 0, 0, time.FixedZone("CL", -3*3600))
	policy := DeadlinePolicy{Version: 2, DueAfter: 48 * time.Hour, AlertAfter: 24 * time.Hour}
	d := CalculateDeadline(received, policy)
	if d.Escalate || d.PolicyVersion != 2 || d.DueAt.Location() != time.UTC ||
		!d.DueAt.Equal(received.Add(policy.DueAfter)) || !d.AlertAt.Equal(received.Add(policy.AlertAfter)) {
		t.Fatalf("unexpected deadline: %+v", d)
	}
	for _, invalid := range []DeadlinePolicy{{}, {1, time.Hour, time.Hour}, {1, time.Hour, -time.Hour}} {
		if got := CalculateDeadline(received, invalid); got != (Deadline{Escalate: true}) {
			t.Fatalf("invalid policy produced a deadline: %+v", got)
		}
	}
}
