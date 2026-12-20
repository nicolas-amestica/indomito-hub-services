package domain

import (
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// DeadlinePolicy is supplied by the trusted source of approved policy.
type DeadlinePolicy struct {
	Version    uint64
	DueAfter   time.Duration
	AlertAfter time.Duration
}

// Deadline preserves the policy and timestamps selected at intake.
// Escalate indicates that the deadline needs manual assignment.
type Deadline struct {
	PolicyVersion uint64
	DueAt         time.Time
	AlertAt       time.Time
	Escalate      bool
}

// CalculateDeadline anchors an approved policy to the original receipt time.
func CalculateDeadline(receivedAt time.Time, policy DeadlinePolicy) Deadline {
	if receivedAt.IsZero() || policy.Version == 0 || policy.DueAfter <= 0 ||
		policy.AlertAfter <= 0 || policy.AlertAfter >= policy.DueAfter {
		return Deadline{Escalate: true}
	}
	return Deadline{
		PolicyVersion: policy.Version,
		DueAt:         receivedAt.UTC().Add(policy.DueAfter),
		AlertAt:       receivedAt.UTC().Add(policy.AlertAfter),
	}
}

// DeadlineSource resolves the approved policy for the right at receipt time.
type DeadlineSource func(privacy.Right, time.Time) DeadlinePolicy
