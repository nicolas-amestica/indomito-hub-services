package privacy

import "time"

// Consent es una versión de evidencia del consentimiento por sujeto y finalidad.
type Consent struct {
	Subject                                  Ref
	Purpose                                  Purpose
	Version, PolicyVersion, AuthorityVersion uint64
	Granted                                  bool
	Actor, Evidence                          Ref
	OccurredAt                               time.Time
}

func (c Consent) valid() bool {
	return c.Subject.valid() && c.Purpose.Valid() && c.Version > 0 && c.PolicyVersion > 0 &&
		c.AuthorityVersion > 0 && c.Actor.valid() && c.Evidence.valid() && !c.OccurredAt.IsZero()
}

// ChangeConsent calcula la versión siguiente. El adaptador debe confirmar la
// versión esperada, política y autoridad por CAS junto con la evidencia y outbox.
func ChangeConsent(now time.Time, query AuthorityQuery, authority AuthorityRecord, lookupErr error, current Consent, expected, policyVersion uint64, grant bool, evidence Ref) (Consent, error) {
	if !query.Purpose.Valid() || policyVersion == 0 || !evidence.valid() {
		return Consent{}, Invalid
	}
	if err := Authorize(now, query, authority, lookupErr); err != nil {
		return Consent{}, err
	}
	if current != (Consent{}) &&
		(!current.valid() || current.Subject != query.Scope.Subject || current.Purpose != query.Purpose ||
			policyVersion < current.PolicyVersion || now.Before(current.OccurredAt)) {
		return Consent{}, Conflict
	}
	if expected != current.Version || expected == ^uint64(0) {
		return Consent{}, Conflict
	}
	return Consent{
		Subject: query.Scope.Subject, Purpose: query.Purpose, Version: expected + 1,
		PolicyVersion: policyVersion, AuthorityVersion: authority.Version, Granted: grant,
		Actor: query.Actor, Evidence: evidence, OccurredAt: now.UTC(),
	}, nil
}

// AllowsOptionalUse exige evidencia de otorgamiento en la cabeza vigente y
// para la versión de política aplicable. currentVersion debe provenir de una
// lectura confiable de la cabeza del sujeto y finalidad, independiente de c.
func (c Consent) AllowsOptionalUse(now time.Time, subject Ref, purpose Purpose, policyVersion, currentVersion uint64) bool {
	return !now.IsZero() && c.valid() && !c.OccurredAt.After(now) &&
		c.Version == currentVersion && c.Granted && c.Subject == subject &&
		c.Purpose == purpose && c.PolicyVersion == policyVersion
}
