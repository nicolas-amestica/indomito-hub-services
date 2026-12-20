package domain

import (
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// Decision identifica el resultado mínimo visible del expediente.
type Decision string

const (
	Fulfilled  Decision = "FULFILLED"
	Partial    Decision = "PARTIAL"
	Refused    Decision = "REFUSED"
	Unverified Decision = "UNVERIFIED"
)

// RequestSnapshot reúne el expediente y su contexto privado resuelto por el servidor.
type RequestSnapshot struct {
	privacy.RequestVersion
	ID         privacy.Ref
	AssignedTo privacy.Ref
	Claimant   privacy.Ref
	Scope      privacy.Scope
	Deadline   Deadline
	UpdatedAt  time.Time
	Decision   Decision
}

// RequestView es la proyección permitida tras autorizar el acceso al expediente.
type RequestView struct {
	ID         privacy.Ref          `json:"id"`
	Right      privacy.Right        `json:"right"`
	State      privacy.RequestState `json:"state"`
	Version    uint64               `json:"version"`
	ReceivedAt time.Time            `json:"receivedAt"`
	UpdatedAt  time.Time            `json:"updatedAt"`
	Decision   Decision             `json:"decision,omitempty"`
}

// View proyecta el expediente y usa la recepción como actualización inicial.
func (r RequestSnapshot) View() RequestView {
	updatedAt := r.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = r.ReceivedAt
	}
	return RequestView{
		ID: r.ID, Right: r.Right, State: r.State, Version: r.Version,
		ReceivedAt: r.ReceivedAt.UTC(), UpdatedAt: updatedAt.UTC(), Decision: r.Decision,
	}
}

// Operator contiene el actor individual autenticado y permisos vigentes por acción.
type Operator struct {
	Actor       privacy.Ref
	Permissions []TransitionType
}

// CoverageManifest acredita un inventario verificado contra el catálogo aprobado.
// Un inventario completo puede contener entradas pendientes de conciliación.
type CoverageManifest struct {
	RequestID privacy.Ref
	Right     privacy.Right
	Version   uint64
	Complete  bool
}

// TransitionEvidence es evidencia privada prevalidada por el servidor para el
// tipo indicado. El adaptador verifica su contenido y resuelve los vínculos.
type TransitionEvidence struct {
	Ref              privacy.Ref
	Type             TransitionType
	RequestID        privacy.Ref
	RequestVersion   uint64
	ManifestVersion  uint64
	AuthorityVersion uint64
	IdentityVerified bool
	DenialCovered    bool // Decisiones terminales fundamentadas en todo el catálogo.
	NeutralResponse  bool // Intentos documentados y respuesta neutra prevalidada.
}

// TransitionFacts reúne las lecturas privadas vigentes necesarias para decidir.
type TransitionFacts struct {
	Evidence  TransitionEvidence
	Authority privacy.AuthorityRecord
	Manifest  CoverageManifest
}

// ApplyTransition calcula la siguiente versión. El llamador debe confirmar después
// la versión y las guardas de persistencia antes de publicar el resultado.
func ApplyTransition(current RequestSnapshot, input TransitionInput, operator Operator, facts TransitionFacts, now time.Time) (RequestSnapshot, error) {
	if !validRef(operator.Actor) {
		return RequestSnapshot{}, privacy.Unauthorized
	}
	if !hasPermission(operator.Permissions, input.Type) {
		return RequestSnapshot{}, privacy.Forbidden
	}
	if !validRef(current.ID) || current.AssignedTo != operator.Actor {
		return RequestSnapshot{}, privacy.NotFound
	}
	if !input.valid() {
		return RequestSnapshot{}, privacy.Invalid
	}
	if err := current.CheckVersion(input.ExpectedVersion); err != nil {
		return RequestSnapshot{}, err
	}

	var from, to privacy.RequestState
	var decision Decision
	switch input.Type {
	case BeginVerification:
		from, to = privacy.Received, privacy.Verifying
	case Verify:
		from, to = privacy.Verifying, privacy.InReview
	case Start:
		from, to = privacy.InReview, privacy.Executing
	case DenyUnverified:
		from, to, decision = privacy.Verifying, privacy.Responded, Unverified
	case Deny:
		from, to, decision = privacy.InReview, privacy.Responded, Refused
	default:
		return RequestSnapshot{}, privacy.Conflict
	}
	if current.State != from || current.Decision != "" {
		return RequestSnapshot{}, privacy.Conflict
	}
	evidence := facts.Evidence
	if evidence.Ref != input.EvidenceRef || evidence.Type != input.Type ||
		evidence.RequestID != current.ID || evidence.RequestVersion != current.Version {
		return RequestSnapshot{}, privacy.Conflict
	}
	if now.IsZero() || now.Before(current.ReceivedAt) || now.Before(current.UpdatedAt) {
		return RequestSnapshot{}, privacy.Unavailable
	}

	if input.Type != BeginVerification {
		manifest := facts.Manifest
		if !manifest.Complete || manifest.RequestID != current.ID ||
			manifest.Right != current.Right || manifest.Version == 0 ||
			manifest.Version != evidence.ManifestVersion {
			return RequestSnapshot{}, privacy.Conflict
		}
	}
	switch input.Type {
	case Verify, Start:
		if !evidence.IdentityVerified || facts.Authority.Version != evidence.AuthorityVersion {
			return RequestSnapshot{}, privacy.Conflict
		}
		query := privacy.AuthorityQuery{Actor: current.Claimant, Scope: current.Scope, Right: current.Right}
		if err := privacy.Authorize(now, query, facts.Authority, nil); err != nil {
			return RequestSnapshot{}, err
		}
	case Deny, DenyUnverified:
		if !evidence.DenialCovered || (input.Type == DenyUnverified && !evidence.NeutralResponse) {
			return RequestSnapshot{}, privacy.Conflict
		}
	}

	current.State = to
	current.Version++
	current.UpdatedAt = now.UTC()
	current.Decision = decision
	return current, nil
}

func hasPermission(permissions []TransitionType, action TransitionType) bool {
	for _, permission := range permissions {
		if permission == action {
			return true
		}
	}
	return false
}
