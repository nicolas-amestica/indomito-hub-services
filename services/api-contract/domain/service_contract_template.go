package domain

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// TemplateType identifica la familia de documentos configurables.
type TemplateType string

const (
	// TemplateTypeServiceContract identifica contratos de prestación de servicios.
	TemplateTypeServiceContract TemplateType = "SERVICE_CONTRACT"
)

// TemplateStatus representa el ciclo de vida de una revisión de plantilla.
type TemplateStatus string

const (
	TemplateStatusDraft    TemplateStatus = "DRAFT"
	TemplateStatusApproved TemplateStatus = "APPROVED"
)

// TemplateClause contiene una cláusula ordenada con identidad estable.
type TemplateClause struct {
	ID      string `json:"id" dynamodbav:"id"`
	Order   int    `json:"order" dynamodbav:"order"`
	Title   string `json:"title" dynamodbav:"title"`
	Content string `json:"content" dynamodbav:"content"`
}

// TemplateRevision contiene una revisión completa e inmutable al aprobarse.
type TemplateRevision struct {
	ID          string         `json:"id" dynamodbav:"id"`
	TemplateID  string         `json:"templateId" dynamodbav:"templateId"`
	Type        TemplateType   `json:"type" dynamodbav:"type"`
	PaymentMode PaymentMode    `json:"paymentMode" dynamodbav:"paymentMode"`
	Status      TemplateStatus `json:"status" dynamodbav:"status"`
	Version     int            `json:"version" dynamodbav:"version"`
	// Preamble es la comparecencia previa a las cláusulas. Vacío conserva el texto generado por el sistema.
	Preamble   string           `json:"preamble,omitempty" dynamodbav:"preamble,omitempty"`
	Clauses    []TemplateClause `json:"clauses" dynamodbav:"clauses"`
	CreatedBy  string           `json:"createdBy" dynamodbav:"createdBy"`
	CreatedAt  string           `json:"createdAt" dynamodbav:"createdAt"`
	ApprovedBy string           `json:"approvedBy,omitempty" dynamodbav:"approvedBy,omitempty"`
	ApprovedAt string           `json:"approvedAt,omitempty" dynamodbav:"approvedAt,omitempty"`
}

// TemplateHead apunta a la revisión vigente de una modalidad.
type TemplateHead struct {
	TemplateID  string       `json:"templateId" dynamodbav:"templateId"`
	Type        TemplateType `json:"type" dynamodbav:"type"`
	PaymentMode PaymentMode  `json:"paymentMode" dynamodbav:"paymentMode"`
	RevisionID  string       `json:"revisionId" dynamodbav:"revisionId"`
	Version     int          `json:"version" dynamodbav:"version"`
	UpdatedAt   string       `json:"updatedAt" dynamodbav:"updatedAt"`
}

// TemplateAuditOperation identifica una mutación auditable de plantilla.
type TemplateAuditOperation string

const (
	TemplateAuditCreate  TemplateAuditOperation = "CREATE"
	TemplateAuditUpdate  TemplateAuditOperation = "UPDATE"
	TemplateAuditApprove TemplateAuditOperation = "APPROVE"
	TemplateAuditDelete  TemplateAuditOperation = "DELETE"
	TemplateAuditMigrate TemplateAuditOperation = "MIGRATE"
)

// TemplateAuditEvent conserva evidencia inmutable de una mutación de plantilla.
type TemplateAuditEvent struct {
	ID          string                 `json:"id" dynamodbav:"id"`
	TemplateID  string                 `json:"templateId" dynamodbav:"templateId"`
	RevisionID  string                 `json:"revisionId" dynamodbav:"revisionId"`
	PaymentMode PaymentMode            `json:"paymentMode" dynamodbav:"paymentMode"`
	Version     int                    `json:"version" dynamodbav:"version"`
	Operation   TemplateAuditOperation `json:"operation" dynamodbav:"operation"`
	Actor       string                 `json:"actor" dynamodbav:"actor"`
	OccurredAt  string                 `json:"occurredAt" dynamodbav:"occurredAt"`
}

// TemplateAuditItem adapta un evento inmutable a ProgramasTable.
type TemplateAuditItem struct {
	PK     string `dynamodbav:"pk"`
	SK     string `dynamodbav:"sk"`
	Entity string `dynamodbav:"entity"`
	TemplateAuditEvent
}

// TemplateVariable describe una variable permitida por el motor de plantillas.
type TemplateVariable struct {
	Key         string `json:"key"`
	Description string `json:"description"`
	Type        string `json:"type"`
	Group       string `json:"group"`
}

var variablePattern = regexp.MustCompile(`\{\{([a-z][a-zA-Z0-9.]*)\}\}`)

// TemplateRepresentativeSlots es la cantidad de representantes por lista accesibles por posición.
const TemplateRepresentativeSlots = 3

// TemplateVariables devuelve el catálogo versionado de variables admitidas.
func TemplateVariables() (int, []TemplateVariable) {
	const (
		operator    = "Operador"
		client      = "Cliente"
		institution = "Institución"
		trip        = "Viaje"
		payments    = "Pagos"
		conditions  = "Condiciones"
	)
	variables := []TemplateVariable{
		{Key: "operator.rut", Description: "RUT del Operador", Type: "text", Group: operator},
		{Key: "operator.representatives", Description: "Representantes del Operador (lista completa con RUT)", Type: "list", Group: operator},
	}
	variables = append(variables, representativeSlots("operator.representatives", "Representante del Operador", operator)...)
	variables = append(variables,
		TemplateVariable{Key: "client.representatives", Description: "Representantes del cliente (lista completa con RUT)", Type: "list", Group: client},
	)
	variables = append(variables, representativeSlots("client.representatives", "Representante del cliente", client)...)
	variables = append(variables,
		TemplateVariable{Key: "institution.name", Description: "Nombre de la institución", Type: "text", Group: institution},
		TemplateVariable{Key: "institution.course", Description: "Curso", Type: "text", Group: institution},
		TemplateVariable{Key: "institution.address", Description: "Domicilio de la institución", Type: "text", Group: institution},
		TemplateVariable{Key: "trip.city", Description: "Ciudad de firma", Type: "text", Group: trip},
		TemplateVariable{Key: "trip.contractDate", Description: "Fecha del contrato", Type: "date", Group: trip},
		TemplateVariable{Key: "trip.destination", Description: "Destino", Type: "text", Group: trip},
		TemplateVariable{Key: "trip.departureDate", Description: "Fecha de salida", Type: "date", Group: trip},
		TemplateVariable{Key: "trip.returnDate", Description: "Fecha de retorno", Type: "date", Group: trip},
		TemplateVariable{Key: "trip.departurePoint", Description: "Punto de partida", Type: "text", Group: trip},
		TemplateVariable{Key: "trip.days", Description: "Días del viaje", Type: "integer", Group: trip},
		TemplateVariable{Key: "trip.nights", Description: "Noches del viaje", Type: "integer", Group: trip},
		TemplateVariable{Key: "trip.travelDates", Description: "Frase de fechas de viaje (considera fechas por definir)", Type: "text", Group: trip},
		TemplateVariable{Key: "trip.validityNotice", Description: "Texto de vigencia (considera fechas por definir)", Type: "text", Group: trip},
		TemplateVariable{Key: "payments.totalPassengers", Description: "Cantidad de pasajeros pagantes", Type: "integer", Group: payments},
		TemplateVariable{Key: "payments.freePassengers", Description: "Cantidad de pasajeros liberados", Type: "integer", Group: payments},
		TemplateVariable{Key: "payments.pricePerPerson", Description: "Precio por pasajero", Type: "money", Group: payments},
		TemplateVariable{Key: "payments.totalGroup", Description: "Monto total del grupo", Type: "money", Group: payments},
		TemplateVariable{Key: "payments.downPayment", Description: "Abono inicial", Type: "money", Group: payments},
		TemplateVariable{Key: "payments.groupBalance", Description: "Saldo grupal", Type: "money", Group: payments},
		TemplateVariable{Key: "payments.daysBeforePayment", Description: "Días antes de la salida para completar el pago", Type: "integer", Group: payments},
		TemplateVariable{Key: "payments.maxExchangeRate", Description: "Valor máximo del dólar", Type: "money", Group: payments},
		TemplateVariable{Key: "payments.installments.quantity", Description: "Cantidad de cuotas", Type: "integer", Group: payments},
		TemplateVariable{Key: "payments.installments.groupValue", Description: "Valor grupal de cuota", Type: "money", Group: payments},
		TemplateVariable{Key: "payments.installments.groupSchedule", Description: "Detalle exacto de cuotas grupales", Type: "text", Group: payments},
		TemplateVariable{Key: "payments.installments.individualValue", Description: "Valor individual de cuota", Type: "money", Group: payments},
		TemplateVariable{Key: "payments.installments.startDate", Description: "Fecha inicial de cuotas", Type: "date", Group: payments},
		TemplateVariable{Key: "payments.dueDayNotice", Description: "Aviso del día de vencimiento (vacío si no aplica)", Type: "text", Group: payments},
		TemplateVariable{Key: "payments.discountNotice", Description: "Aviso de descuento por pago en efectivo (vacío si no aplica)", Type: "text", Group: payments},
		TemplateVariable{Key: "payments.portalNotice", Description: "Instrucciones del portal de pagos (vacío si aún no se emite)", Type: "text", Group: payments},
		TemplateVariable{Key: "payments.bankAccount.email", Description: "Correo para enviar comprobantes de pago", Type: "text", Group: payments},
		TemplateVariable{Key: "conditions.depositPercentageWithFlight", Description: "Porcentaje de reserva con aéreos", Type: "integer", Group: conditions},
		TemplateVariable{Key: "conditions.depositPercentageWithoutFlight", Description: "Porcentaje de reserva sin aéreos", Type: "integer", Group: conditions},
		TemplateVariable{Key: "conditions.specialProgramDeposit", Description: "Reserva por persona en programas especiales", Type: "money", Group: conditions},
		TemplateVariable{Key: "conditions.daysBeforeFlightBalance", Description: "Días antes del vuelo para pagar el saldo", Type: "integer", Group: conditions},
		TemplateVariable{Key: "conditions.daysBeforeTerrestrialBalance", Description: "Días antes de los servicios terrestres para pagar el saldo", Type: "integer", Group: conditions},
		TemplateVariable{Key: "conditions.cancellationPenaltyPercentage", Description: "Porcentaje de penalización por desistimiento", Type: "integer", Group: conditions},
		TemplateVariable{Key: "conditions.cancellationNoticeDays", Description: "Días de aviso para cambios", Type: "integer", Group: conditions},
		TemplateVariable{Key: "conditions.complaintDeadlineDays", Description: "Días para presentar reclamos", Type: "integer", Group: conditions},
	)
	return 2, variables
}

// representativeSlots lista los representantes accesibles por posición (1 a TemplateRepresentativeSlots).
func representativeSlots(prefix, label, group string) []TemplateVariable {
	slots := make([]TemplateVariable, 0, TemplateRepresentativeSlots*2)
	for position := 1; position <= TemplateRepresentativeSlots; position++ {
		slots = append(slots,
			TemplateVariable{Key: fmt.Sprintf("%s.%d.name", prefix, position), Description: fmt.Sprintf("%s %d: nombre", label, position), Type: "text", Group: group},
			TemplateVariable{Key: fmt.Sprintf("%s.%d.dni", prefix, position), Description: fmt.Sprintf("%s %d: RUT", label, position), Type: "text", Group: group},
		)
	}
	return slots
}

// validateTemplateVariables rechaza variables fuera del catálogo o expresiones mal formadas.
func validateTemplateVariables(text string, allowed map[string]struct{}) error {
	for _, match := range variablePattern.FindAllStringSubmatch(text, -1) {
		if _, ok := allowed[match[1]]; !ok {
			return fmt.Errorf("variable no permitida: %s", match[1])
		}
	}
	remaining := variablePattern.ReplaceAllString(text, "")
	if strings.Contains(remaining, "{{") || strings.Contains(remaining, "}}") {
		return errors.New("el texto contiene una variable malformada")
	}
	return nil
}

// ValidateTemplateRevision valida modalidad, orden, IDs y variables de una revisión.
func ValidateTemplateRevision(revision TemplateRevision) error {
	if revision.Type != TemplateTypeServiceContract {
		return errors.New("el tipo de plantilla debe ser SERVICE_CONTRACT")
	}
	if revision.PaymentMode != PaymentModeIndividual && revision.PaymentMode != PaymentModeGroup && revision.PaymentMode != PaymentModeManual {
		return errors.New("la modalidad debe ser INDIVIDUAL, GROUP o MANUAL")
	}
	if len(revision.Clauses) == 0 {
		return errors.New("la plantilla debe contener clausulas")
	}
	_, catalog := TemplateVariables()
	allowed := make(map[string]struct{}, len(catalog))
	for _, variable := range catalog {
		allowed[variable.Key] = struct{}{}
	}
	ids := make(map[string]struct{}, len(revision.Clauses))
	orders := make(map[int]struct{}, len(revision.Clauses))
	for _, clause := range revision.Clauses {
		if strings.TrimSpace(clause.ID) == "" || strings.TrimSpace(clause.Content) == "" || clause.Order < 1 {
			return errors.New("cada clausula requiere id, order y content")
		}
		if _, exists := ids[clause.ID]; exists {
			return fmt.Errorf("id de clausula duplicado: %s", clause.ID)
		}
		if _, exists := orders[clause.Order]; exists {
			return fmt.Errorf("orden de clausula duplicado: %d", clause.Order)
		}
		ids[clause.ID] = struct{}{}
		orders[clause.Order] = struct{}{}
		if err := validateTemplateVariables(clause.Content, allowed); err != nil {
			return fmt.Errorf("clausula %s: %w", clause.ID, err)
		}
	}
	if err := validateTemplateVariables(revision.Preamble, allowed); err != nil {
		return fmt.Errorf("comparecencia: %w", err)
	}
	return nil
}

// OrderedClauses devuelve una copia ordenada sin mutar la revisión persistida.
func (r TemplateRevision) OrderedClauses() []TemplateClause {
	clauses := append([]TemplateClause(nil), r.Clauses...)
	sort.SliceStable(clauses, func(i, j int) bool { return clauses[i].Order < clauses[j].Order })
	return clauses
}

// NewTemplateRevision construye una revisión completa en estado borrador sin comparecencia propia.
func NewTemplateRevision(templateID string, mode PaymentMode, clauses []TemplateClause, createdBy string, now time.Time) (TemplateRevision, error) {
	return NewTemplateRevisionWithPreamble(templateID, mode, "", clauses, createdBy, now)
}

// NewTemplateRevisionWithPreamble construye una revisión completa en borrador con comparecencia editable.
func NewTemplateRevisionWithPreamble(templateID string, mode PaymentMode, preamble string, clauses []TemplateClause, createdBy string, now time.Time) (TemplateRevision, error) {
	revision := TemplateRevision{ID: NewID(), TemplateID: strings.TrimSpace(templateID), Type: TemplateTypeServiceContract, PaymentMode: mode, Status: TemplateStatusDraft, Version: 1, Preamble: strings.TrimSpace(preamble), Clauses: clauses, CreatedBy: strings.TrimSpace(createdBy), CreatedAt: now.UTC().Format(time.RFC3339Nano)}
	if revision.TemplateID == "" || revision.CreatedBy == "" {
		return TemplateRevision{}, errors.New("templateId y createdBy son obligatorios")
	}
	if err := ValidateTemplateRevision(revision); err != nil {
		return TemplateRevision{}, err
	}
	return revision, nil
}

// TemplatePK devuelve la partición de una plantilla.
func TemplatePK(templateID string) string { return "CONTRACT_TEMPLATE#" + templateID }

// TemplateRevisionSK devuelve la clave de una revisión.
func TemplateRevisionSK(revisionID string) string { return "REVISION#" + revisionID }

// TemplateAuditSK devuelve una clave inmutable y cronológicamente ordenable.
func TemplateAuditSK(occurredAt, eventID string) string { return "AUDIT#" + occurredAt + "#" + eventID }

// TemplateHeadSK devuelve la cabeza por modalidad.
func TemplateHeadSK(mode PaymentMode) string { return "HEAD#" + string(mode) }

// TemplateRevisionItem adapta una revisión a ProgramasTable.
type TemplateRevisionItem struct {
	PK     string `dynamodbav:"pk"`
	SK     string `dynamodbav:"sk"`
	Entity string `dynamodbav:"entity"`
	TemplateRevision
}

// TemplateHeadItem adapta una cabeza a ProgramasTable.
type TemplateHeadItem struct {
	PK     string `dynamodbav:"pk"`
	SK     string `dynamodbav:"sk"`
	Entity string `dynamodbav:"entity"`
	TemplateHead
}
