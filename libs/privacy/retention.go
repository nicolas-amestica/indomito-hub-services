package privacy

import (
	"time"
)

// Classification clasifica un campo o copia. El valor cero es desconocido.
type Classification string

const (
	Public       Classification = "PUBLIC"
	InternalData Classification = "INTERNAL"
	Personal     Classification = "PERSONAL"
	Restricted   Classification = "RESTRICTED"
)

func (c Classification) Valid() bool {
	return c.rank() > 0
}

func (c Classification) rank() int {
	switch c {
	case Public:
		return 1
	case InternalData:
		return 2
	case Personal:
		return 3
	case Restricted:
		return 4
	default:
		return 0
	}
}

// DataKind describe la naturaleza del dato según el inventario del servidor.
// El valor cero y los valores fuera del catálogo requieren revisión.
type DataKind string

const (
	NonPersonalData    DataKind = "NON_PERSONAL"
	PersonalData       DataKind = "PERSONAL"
	SensitiveData      DataKind = "SENSITIVE"
	HealthData         DataKind = "HEALTH"
	MinorData          DataKind = "MINOR"
	RepresentationData DataKind = "REPRESENTATION"
	EvidenceData       DataKind = "EVIDENCE"
	FinancialData      DataKind = "FINANCIAL"
	CredentialData     DataKind = "CREDENTIAL"
)

func (k DataKind) minimum() Classification {
	switch k {
	case NonPersonalData:
		return Public
	case PersonalData:
		return Personal
	case SensitiveData, HealthData, MinorData, RepresentationData, EvidenceData, FinancialData, CredentialData:
		return Restricted
	default:
		return ""
	}
}

// FieldClassification registra la clasificación de un campo sin incluir su valor.
type FieldClassification struct {
	ID             Ref
	Kind           DataKind
	Classification Classification
}

func (f FieldClassification) valid() bool {
	minimum := f.Kind.minimum().rank()
	return minimum > 0 && f.Classification.rank() >= minimum
}

// Category identifica una categoría del inventario de privacidad.
type Category string

func (c Category) Valid() bool {
	switch c {
	case "contracts", "passengers", "guardian-authority", "payment-confirmed",
		"tax-documents", "payment-attempts", "receipts", "refunds", "inbox",
		"ai-context", "logs", "backups", "privacy-evidence", "meet-calendar", "health", "identity":
		return true
	default:
		return false
	}
}

func (c Category) requiresRestricted() bool {
	switch c {
	case "health", "guardian-authority", "privacy-evidence", "payment-confirmed",
		"tax-documents", "payment-attempts", "receipts", "refunds":
		return true
	default:
		return false
	}
}

// Disposition identifica el destino aprobado de una copia vencida.
type Disposition string

const (
	Block     Disposition = "BLOCK"
	Anonymize Disposition = "ANONYMIZE"
	Delete    Disposition = "DELETE"
)

// CopyShape distingue un valor escalar de una copia con campos inventariados.
type CopyShape string

const (
	ScalarCopy    CopyShape = "SCALAR"
	CompositeCopy CopyShape = "COMPOSITE"
)

// CopySchema describe la estructura esperada, independiente de la copia observada.
type CopySchema struct {
	Shape  CopyShape
	Kind   DataKind
	Fields map[Ref]DataKind
}

func (s CopySchema) valid() bool {
	if s.Kind.minimum() == "" {
		return false
	}
	switch s.Shape {
	case ScalarCopy:
		return len(s.Fields) == 0
	case CompositeCopy:
		if len(s.Fields) == 0 {
			return false
		}
		for id, kind := range s.Fields {
			if !id.valid() || kind.minimum() == "" {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// RetentionPolicy contiene la regla y el inventario aprobados por el servidor.
type RetentionPolicy struct {
	Version                        uint64
	Domain                         Domain
	Category                       Category
	Owner, Purpose, Basis, Trigger Ref
	Disposition                    Disposition
	Copies                         []Ref
	Schemas                        map[Ref]CopySchema
	Approval                       Ref
	Duration                       time.Duration
}

func (p RetentionPolicy) inventoryValid() bool {
	if len(p.Copies) == 0 || len(p.Copies) != len(p.Schemas) {
		return false
	}
	seen := make(map[Ref]struct{}, len(p.Copies))
	for _, id := range p.Copies {
		if !id.valid() || !p.Schemas[id].valid() {
			return false
		}
		if _, duplicate := seen[id]; duplicate {
			return false
		}
		seen[id] = struct{}{}
	}
	return true
}

// RetentionCopy identifica una copia exacta y su disparador observado.
// Kind y Fields provienen del inventario del servidor para esta versión.
// Para copias compuestas, Fields debe incluir todos los campos inventariados.
type RetentionCopy struct {
	Category           Category
	ID, Owner, Trigger Ref
	Domain             Domain
	Version            uint64
	Classification     Classification
	Kind               DataKind
	Shape              CopyShape
	Fields             []FieldClassification
	TriggeredAt        time.Time
}

func (c RetentionCopy) classificationValid(schema CopySchema) bool {
	copyData := FieldClassification{Kind: c.Kind, Classification: c.Classification}
	if !copyData.valid() || (c.Category.requiresRestricted() && c.Classification != Restricted) {
		return false
	}
	if c.Shape != schema.Shape || c.Kind != schema.Kind || len(c.Fields) != len(schema.Fields) {
		return false
	}
	rank := c.Classification.rank()
	seen := make(map[Ref]struct{}, len(c.Fields))
	for _, field := range c.Fields {
		if !field.ID.valid() || schema.Fields[field.ID] != field.Kind ||
			!field.valid() || field.Classification.rank() > rank {
			return false
		}
		if _, duplicate := seen[field.ID]; duplicate {
			return false
		}
		seen[field.ID] = struct{}{}
	}
	return true
}

// LegalHold describe una orden aplicable a una copia. La liberación se
// carga del registro autorizado, al igual que la referencia al fundamento.
type LegalHold struct {
	ID, Copy, PrivateBasis, Owner, Release Ref
	ActiveFrom, ReleasedAt                 time.Time
}

// HoldSnapshot representa una consulta completa para la copia y versión indicadas.
type HoldSnapshot struct {
	Copy        Ref
	CopyVersion uint64
	Revision    uint64
	Complete    bool
	Holds       []LegalHold
}

type RetentionDecision string

const (
	ReviewRequired  RetentionDecision = "REVIEW_REQUIRED"
	PreserveHeld    RetentionDecision = "PRESERVE_HELD"
	PreserveCurrent RetentionDecision = "PRESERVE_CURRENT"
	DryRunCandidate RetentionDecision = "DRY_RUN_CANDIDATE"
)

// ReviewRetention evalúa una copia sin producir efectos. Una orden se conserva
// hasta acreditar su liberación efectiva, incluso si pasó un plazo de revisión.
// currentHoldRevision debe provenir de la guardia vigente del registro de
// Legal Holds para la copia, incluso cuando la consulta no contiene órdenes.
func ReviewRetention(now time.Time, copy RetentionCopy, policy RetentionPolicy, snapshot HoldSnapshot, currentHoldRevision uint64, lookupErr error) RetentionDecision {
	if lookupErr != nil || now.IsZero() || !copy.ID.valid() || copy.Version == 0 ||
		!snapshot.Complete || snapshot.Copy != copy.ID || snapshot.CopyVersion != copy.Version ||
		currentHoldRevision == 0 || snapshot.Revision != currentHoldRevision {
		return ReviewRequired
	}
	for _, hold := range snapshot.Holds {
		if hold.Copy != copy.ID || !hold.ID.valid() || !hold.PrivateBasis.valid() ||
			!hold.Owner.valid() || hold.ActiveFrom.IsZero() {
			return ReviewRequired
		}
		if !hold.Release.valid() || hold.ReleasedAt.IsZero() || hold.ReleasedAt.Before(hold.ActiveFrom) || now.Before(hold.ReleasedAt) {
			return PreserveHeld
		}
	}
	if !policy.inventoryValid() || !copy.classificationValid(policy.Schemas[copy.ID]) ||
		copy.TriggeredAt.IsZero() || copy.TriggeredAt.After(now) ||
		!copy.Domain.valid() || !copy.Category.Valid() || !copy.Owner.valid() || !copy.Trigger.valid() ||
		policy.Domain != copy.Domain || policy.Category != copy.Category || policy.Owner != copy.Owner ||
		policy.Trigger != copy.Trigger || !policy.Purpose.valid() || !policy.Basis.valid() ||
		!policy.Approval.valid() || policy.Version == 0 || policy.Duration <= 0 {
		return ReviewRequired
	}
	switch policy.Disposition {
	case Block, Anonymize, Delete:
	default:
		return ReviewRequired
	}
	if now.Before(copy.TriggeredAt.Add(policy.Duration)) {
		return PreserveCurrent
	}
	return DryRunCandidate
}
