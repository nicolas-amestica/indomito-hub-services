package privacy

import "time"

// Right identifica uno de los derechos admitidos.
type Right string

const (
	Access        Right = "ACCESS"
	Rectification Right = "RECTIFICATION"
	Erasure       Right = "ERASURE"
	Objection     Right = "OBJECTION"
	Portability   Right = "PORTABILITY"
	Restriction   Right = "RESTRICTION"
)

func (r Right) Valid() bool {
	switch r {
	case Access, Rectification, Erasure, Objection, Portability, Restriction:
		return true
	default:
		return false
	}
}

// Purpose identifica una finalidad opcional independiente.
type Purpose string

const (
	OptionalMarketing Purpose = "OPTIONAL_MARKETING"
	OptionalPhoto     Purpose = "OPTIONAL_PHOTO"
)

func (p Purpose) Valid() bool { return p == OptionalMarketing || p == OptionalPhoto }

// Scope vincula al titular con el viaje resuelto por el servidor.
type Scope struct{ Subject, Trip Ref }

func (s Scope) valid() bool { return s.Subject.valid() && s.Trip.valid() }

// AuthorityKind identifica la relación que corroboró el servidor.
type AuthorityKind string

const (
	Self                AuthorityKind = "SELF"
	LegalRepresentative AuthorityKind = "LEGAL_REPRESENTATIVE"
)

// AuthorityRecord proviene exclusivamente de una lectura vigente del servidor.
// El adaptador debe resolver la relación civil y la evidencia antes de construir el registro.
type AuthorityRecord struct {
	Actor                Ref
	Scope                Scope
	Kind                 AuthorityKind
	Version              uint64
	Evidence             Ref
	ValidFrom, ExpiresAt time.Time
	Revoked, Ambiguous   bool
	Rights               []Right
	Purposes             []Purpose
}

// AuthorityQuery identifica el alcance exacto y una sola facultad.
type AuthorityQuery struct {
	Actor   Ref
	Scope   Scope
	Right   Right
	Purpose Purpose
}

// Authorize evalúa la autoridad actual. La ausencia y la autoridad ajena
// producen el mismo error. Un fallo de lectura se traduce sin incluir su causa.
func Authorize(now time.Time, query AuthorityQuery, record AuthorityRecord, lookupErr error) error {
	rightQuery := query.Right.Valid() && query.Purpose == ""
	purposeQuery := query.Purpose.Valid() && query.Right == ""
	if !query.Actor.valid() || !query.Scope.valid() || (!rightQuery && !purposeQuery) {
		return Invalid
	}
	if lookupErr != nil || now.IsZero() {
		return Unavailable
	}
	if record.Actor != query.Actor || record.Scope != query.Scope ||
		record.Version == 0 || !record.Evidence.valid() || record.Revoked || record.Ambiguous ||
		record.ValidFrom.IsZero() || record.ExpiresAt.IsZero() || now.Before(record.ValidFrom) || !now.Before(record.ExpiresAt) {
		return NotFound
	}
	switch record.Kind {
	case Self:
		if record.Actor != record.Scope.Subject {
			return NotFound
		}
	case LegalRepresentative:
		if record.Actor == record.Scope.Subject {
			return NotFound
		}
	default:
		return NotFound
	}
	for _, right := range record.Rights {
		if query.Right != "" && right == query.Right {
			return nil
		}
	}
	for _, purpose := range record.Purposes {
		if query.Purpose != "" && purpose == query.Purpose {
			return nil
		}
	}
	return NotFound
}

// AuthorizeRecipient verifica la facultad de acceso o portabilidad para entregar
// una exportación al destinatario designado. El derecho proviene de la decisión vigente.
func AuthorizeRecipient(now time.Time, query AuthorityQuery, record AuthorityRecord, lookupErr error, recipient Ref) error {
	if err := Authorize(now, query, record, lookupErr); err != nil {
		return err
	}
	if (query.Right != Access && query.Right != Portability) || recipient != query.Actor {
		return NotFound
	}
	return nil
}
