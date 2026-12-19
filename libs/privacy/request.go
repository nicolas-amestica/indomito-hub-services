package privacy

import "time"

type RequestState string

const (
	Received  RequestState = "RECEIVED"
	Verifying RequestState = "VERIFYING"
	InReview  RequestState = "IN_REVIEW"
	Executing RequestState = "EXECUTING"
	Responded RequestState = "RESPONDED"
	Closed    RequestState = "CLOSED"
)

// RequestVersion es la cabecera de dominio que el adaptador debe comparar
// al confirmar una transición con su evidencia.
type RequestVersion struct {
	Right      Right
	State      RequestState
	Version    uint64
	ReceivedAt time.Time
}

// CheckVersion rechaza registros incompletos y escrituras sobre versiones obsoletas.
func (r RequestVersion) CheckVersion(expected uint64) error {
	if !r.Right.Valid() || r.ReceivedAt.IsZero() || r.Version == 0 {
		return Invalid
	}
	switch r.State {
	case Received, Verifying, InReview, Executing, Responded, Closed:
	default:
		return Invalid
	}
	if r.Version != expected || r.Version == ^uint64(0) {
		return Conflict
	}
	return nil
}
