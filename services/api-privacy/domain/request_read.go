package domain

import (
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// ReadSessionKind identifies the ordinary individual session attested by the authorizer.
type ReadSessionKind string

const (
	ReadOperator   ReadSessionKind = "OPERATOR"
	ReadIndividual ReadSessionKind = "INDIVIDUAL"
)

// ReadSession comes from the trusted authorizer context. Only the request ID
// comes from the HTTP path. The adapter resolves all object scope itself.
type ReadSession struct {
	Actor, ID privacy.Ref
	Version   uint64
	Kind      ReadSessionKind
}

// CheckIdentity validates the shape of the attested credentials.
func (s ReadSession) CheckIdentity() error {
	if !validRef(s.Actor) || !validRef(s.ID) || s.Version == 0 {
		return privacy.Unauthorized
	}
	return nil
}

// ReadView validates the public projection after object access has been authorized.
func (r RequestSnapshot) ReadView() (RequestView, error) {
	if !validRef(r.ID) || !r.Right.Valid() || r.Version == 0 || r.ReceivedAt.IsZero() ||
		r.UpdatedAt.IsZero() || r.UpdatedAt.Before(r.ReceivedAt) {
		return RequestView{}, privacy.Unavailable
	}
	switch r.State {
	case privacy.Received, privacy.Verifying, privacy.InReview, privacy.Executing:
		if r.Decision != "" {
			return RequestView{}, privacy.Unavailable
		}
	case privacy.Responded, privacy.Closed:
		switch r.Decision {
		case Fulfilled, Partial, Refused, Unverified:
		default:
			return RequestView{}, privacy.Unavailable
		}
	default:
		return RequestView{}, privacy.Unavailable
	}
	return r.View(), nil
}

// CheckReadAuthority verifies that the entire trusted time interval and exact
// case scope are covered by a current, verified individual authority.
func (r RequestSnapshot) CheckReadAuthority(actor privacy.Ref, record privacy.AuthorityRecord, earliest, latest time.Time) error {
	if !validRef(r.Scope.Subject) || !validRef(r.Scope.Trip) || !r.Right.Valid() ||
		!validRef(record.Evidence) || !latest.Before(record.ExpiresAt) {
		return privacy.NotFound
	}
	return privacy.Authorize(earliest, privacy.AuthorityQuery{
		Actor: actor, Scope: r.Scope, Right: r.Right,
	}, record, nil)
}
