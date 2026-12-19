package privacy

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"io"
	"slices"
	"time"

	"github.com/oklog/ulid/v2"
)

// Domain identifica un propietario admitido en el sobre de auditoría.
type Domain string

const (
	DomainPrivacy        Domain = "PRIVACY"
	DomainIdentity       Domain = "IDENTITY"
	DomainContract       Domain = "CONTRACT"
	DomainProgram        Domain = "PROGRAM"
	DomainPayment        Domain = "PAYMENT"
	DomainInbox          Domain = "INBOX"
	DomainMeet           Domain = "MEET"
	DomainInfrastructure Domain = "INFRASTRUCTURE"
)

func (d Domain) valid() bool {
	switch d {
	case DomainPrivacy, DomainIdentity, DomainContract, DomainProgram, DomainPayment, DomainInbox, DomainMeet, DomainInfrastructure:
		return true
	default:
		return false
	}
}

type EventType string
type Outcome string

const (
	RequestReceived        EventType = "REQUEST_RECEIVED"
	RequestTransitioned    EventType = "REQUEST_TRANSITIONED"
	DomainResultRecorded   EventType = "DOMAIN_RESULT_RECORDED"
	DocumentExportIssued   EventType = "DOCUMENT_EXPORT_ISSUED"
	DeliveryAcknowledged   EventType = "DELIVERY_ACKNOWLEDGED"
	ConsentGranted         EventType = "CONSENT_GRANTED"
	ConsentRevoked         EventType = "CONSENT_REVOKED"
	HoldCreated            EventType = "HOLD_CREATED"
	HoldReleased           EventType = "HOLD_RELEASED"
	RetentionReviewed      EventType = "RETENTION_REVIEWED"
	AccessDenied           EventType = "ACCESS_DENIED"
	ResourceAccessed       EventType = "RESOURCE_ACCESSED"
	DomainFailureEscalated EventType = "DOMAIN_FAILURE_ESCALATED"

	Success Outcome = "SUCCESS"
	Denied  Outcome = "DENIED"
	Failed  Outcome = "FAILED"
	Pending Outcome = "PENDING"
)

func (t EventType) valid() bool {
	switch t {
	case RequestReceived, RequestTransitioned, DomainResultRecorded, DocumentExportIssued,
		DeliveryAcknowledged, ConsentGranted, ConsentRevoked, HoldCreated, HoldReleased,
		RetentionReviewed, AccessDenied, ResourceAccessed, DomainFailureEscalated:
		return true
	default:
		return false
	}
}

// Event es el sobre v1. Sus campos privados requieren validación al construirlo.
type Event struct{ envelope eventEnvelope }

type eventEnvelope struct {
	ID            Ref       `json:"eventId"`
	SchemaVersion uint      `json:"schemaVersion"`
	Type          EventType `json:"type"`
	OccurredAt    time.Time `json:"occurredAt"`
	Aggregate     Ref       `json:"aggregateRef"`
	Version       uint64    `json:"aggregateVersion"`
	Correlation   Ref       `json:"correlationId"`
	Actor         Ref       `json:"actorRef,omitempty"`
	Domain        Domain    `json:"domain"`
	Outcome       Outcome   `json:"outcome"`
}

// NewEvent construye un sobre a partir de referencias opacas asignadas por el
// servidor. Para sesiones neutras el actor debe ser exclusivo de ese evento.
func NewEvent(id, aggregate, actor Ref, correlation Correlation, version uint64, kind EventType, domain Domain, outcome Outcome, now time.Time) (Event, error) {
	if !actor.valid() {
		return Event{}, Invalid
	}
	return newEvent(id, aggregate, actor, correlation, version, kind, domain, outcome, now)
}

// NewAnonymousRequestEvent registra un ingreso explícitamente anónimo.
func NewAnonymousRequestEvent(id, aggregate Ref, correlation Correlation, version uint64, domain Domain, outcome Outcome, now time.Time) (Event, error) {
	return newEvent(id, aggregate, "", correlation, version, RequestReceived, domain, outcome, now)
}

func newEvent(id, aggregate, actor Ref, correlation Correlation, version uint64, kind EventType, domain Domain, outcome Outcome, now time.Time) (Event, error) {
	if !id.valid() || !aggregate.valid() || !correlation.id.valid() ||
		version == 0 || !kind.valid() || !domain.valid() || now.IsZero() {
		return Event{}, Invalid
	}
	switch outcome {
	case Success, Denied, Failed, Pending:
	default:
		return Event{}, Invalid
	}
	return Event{eventEnvelope{id, 1, kind, now.UTC(), aggregate, version, correlation.id, actor, domain, outcome}}, nil
}

// NeutralEvidence vincula el actor exclusivo con el principal en el almacén privado.
type NeutralEvidence struct {
	EventID, Actor, Principal Ref
}

// NewNeutralEvent asigna un actor nuevo al construir el evento original.
// El adaptador conserva la evidencia privada y el sobre juntos para republicación.
func NewNeutralEvent(id, aggregate, principal Ref, correlation Correlation, version uint64, kind EventType, domain Domain, outcome Outcome, now time.Time) (Event, NeutralEvidence, error) {
	return newNeutralEvent(rand.Reader, id, aggregate, principal, correlation, version, kind, domain, outcome, now)
}

func newNeutralEvent(entropy io.Reader, id, aggregate, principal Ref, correlation Correlation, version uint64, kind EventType, domain Domain, outcome Outcome, now time.Time) (Event, NeutralEvidence, error) {
	if !principal.valid() || principal == aggregate || principal == id || principal == correlation.ID() {
		return Event{}, NeutralEvidence{}, Invalid
	}
	actorID, err := ulid.New(ulid.Now(), entropy)
	if err != nil {
		return Event{}, NeutralEvidence{}, Internal
	}
	actor := Ref(actorID.String())
	event, err := NewEvent(id, aggregate, actor, correlation, version, kind, domain, outcome, now)
	if err != nil {
		return Event{}, NeutralEvidence{}, err
	}
	return event, NeutralEvidence{id, actor, principal}, nil
}

func (e Event) MarshalJSON() ([]byte, error) {
	if e.envelope.SchemaVersion != 1 {
		return nil, Invalid
	}
	return json.Marshal(e.envelope)
}

type AuditOperation string

const (
	AuditWrite     AuditOperation = "WRITE"
	AuditRead      AuditOperation = "READ"
	AuditRetention AuditOperation = "RETENTION"
)

// AuthorizeAudit evalúa el permiso exclusivo y el ámbito resuelto por el servidor.
func AuthorizeAudit(permission, operation AuditOperation, assigned, requested Ref, lookupErr error) error {
	if lookupErr != nil {
		return Unavailable
	}
	switch operation {
	case AuditWrite, AuditRead, AuditRetention:
	default:
		return Forbidden
	}
	if permission != operation {
		return Forbidden
	}
	if !assigned.valid() || assigned != requested {
		return NotFound
	}
	return nil
}

// ProjectHistory calcula el historial válido de un agregado ya autorizado.
// Conserva los huecos y excluye posiciones disputadas. El llamador conserva
// los eventos originales en evidencia privada y deduplica por eventId al escribir.
func ProjectHistory(aggregate Ref, events []Event) []Event {
	ids := make(map[Ref]struct{})
	positions := make(map[uint64]Event)
	disputed := make(map[uint64]bool)
	for _, event := range events {
		entry := event.envelope
		if entry.SchemaVersion != 1 || entry.Aggregate != aggregate {
			continue
		}
		if _, seen := ids[entry.ID]; seen {
			continue
		}
		ids[entry.ID] = struct{}{}
		if _, exists := positions[entry.Version]; exists {
			disputed[entry.Version] = true
			continue
		}
		positions[entry.Version] = event
	}
	history := make([]Event, 0, len(positions))
	for version, event := range positions {
		if !disputed[version] {
			history = append(history, event)
		}
	}
	slices.SortFunc(history, func(a, b Event) int {
		return cmp.Compare(a.envelope.Version, b.envelope.Version)
	})
	return history
}
