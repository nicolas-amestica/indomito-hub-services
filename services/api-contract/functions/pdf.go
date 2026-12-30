package functions

import (
	_ "embed"
	"fmt"
	"strconv"
	"strings"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/pdfbrand"
	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"

	"github.com/signintech/gopdf"
)

const pageWidth = 612.0
const pageHeight = 792.0
const margin = 50.0
const passengerTableBorderWidth = 0.35

// Tamaños de fuente — replican la jerarquía visual del legacy (pdf-lib).
const (
	fontSizeTitle           = 14
	fontSizeBody            = 10
	fontSizeClauseTitle     = 11 // Solo para el número de cláusula, ej. "PRIMERO:"
	fontSizeServiceTitle    = 11
	fontSizeService         = 9
	fontSizeSignature       = 10
	fontSizeSignatureDetail = 9
)

// Interlineado y espaciado — tomados del legacy.
const (
	lineHeightBody    = 15.0
	lineHeightService = 12.0
	clauseSpacing     = 15.0
	generalPostGap    = 20.0
)

//go:embed assets/CourierNew.ttf
var courierTTF []byte

//go:embed assets/CourierNew-Bold.ttf
var courierBoldTTF []byte

type layoutEvent struct {
	Page int
	Kind string
	Text string
	X    float64
	Y    float64
}

type contractPDF struct {
	pdf     *gopdf.GoPdf
	y       float64
	preview bool
	page    int
	events  []layoutEvent
}

// contentWidth devuelve el ancho disponible para contenido.
func contentWidth() float64 {
	return pageWidth - 2*margin
}

// ComposePDF genera los bytes de un contrato PDF a partir del contenido.
func ComposePDF(c domain.Content, preview bool) ([]byte, error) {
	return composePDF(c, preview, buildClauses(c))
}

// ComposePDFRevision genera un PDF usando exclusivamente las cláusulas de una revisión fijada.
func ComposePDFRevision(c domain.Content, revision domain.TemplateRevision, preview bool) ([]byte, error) {
	pdf, _, err := composePDFRevisionWithLayout(c, revision, preview)
	return pdf, err
}

func composePDFRevisionWithLayout(c domain.Content, revision domain.TemplateRevision, preview bool) ([]byte, []layoutEvent, error) {
	if err := domain.ValidateTemplateRevision(revision); err != nil {
		return nil, nil, fmt.Errorf("revision de plantilla invalida: %w", err)
	}
	if revision.PaymentMode != c.EffectivePaymentMode() {
		return nil, nil, fmt.Errorf("la modalidad de la revision no coincide con el contrato")
	}
	clauses := make([]clause, 0, len(revision.Clauses))
	for _, stored := range revision.OrderedClauses() {
		text, err := renderTemplateClause(stored.Content, c)
		if err != nil {
			return nil, nil, fmt.Errorf("renderizar clausula %s: %w", stored.ID, err)
		}
		clauses = append(clauses, clause{number: stored.Order, title: stored.Title, text: text})
	}
	general := ""
	if strings.TrimSpace(revision.Preamble) != "" {
		var err error
		if general, err = renderTemplateClause(revision.Preamble, c); err != nil {
			return nil, nil, fmt.Errorf("renderizar comparecencia: %w", err)
		}
	}
	return composePDFWithLayout(c, preview, clauses, general)
}

func composePDF(c domain.Content, preview bool, clauses []clause) ([]byte, error) {
	pdf, _, err := composePDFWithLayout(c, preview, clauses, "")
	return pdf, err
}

func composePDFWithLayout(c domain.Content, preview bool, clauses []clause, general string) ([]byte, []layoutEvent, error) {
	p := &gopdf.GoPdf{}
	p.Start(gopdf.Config{PageSize: *gopdf.PageSizeLetter})

	if err := p.AddTTFFontData("courier", courierTTF); err != nil {
		return nil, nil, fmt.Errorf("no se pudo cargar la fuente regular: %w", err)
	}
	if err := p.AddTTFFontData("courier-bold", courierBoldTTF); err != nil {
		return nil, nil, fmt.Errorf("no se pudo cargar la fuente bold: %w", err)
	}

	d := &contractPDF{pdf: p, preview: preview}
	d.addPage()

	// Título centrado en negrita (tamaño 14 como el legacy).
	d.center("CONTRATO DE PRESTACIÓN DE SERVICIOS TURÍSTICOS", fontSizeTitle, true)
	d.y += 10
	schoolName := fmt.Sprintf("\"%s\"", strings.ToUpper(fallback(c.Institution.Name)))
	d.center(schoolName, fontSizeTitle, true)
	d.y += 10

	// Datos generales — justificados.
	if general == "" {
		general = buildGeneral(c)
	}
	d.justifiedParagraph(general, fontSizeBody)
	d.y += generalPostGap

	// Cláusulas.
	for _, clause := range clauses {
		if clause.number == 23 && c.Payments.Conditions.RefundPolicyVersion >= 2 {
			continue // La ratificación se mantiene junto a las firmas, no en una página huérfana.
		}
		// Estimar la altura total de la cláusula para no cortarla entre páginas.
		clauseH := d.estimateClauseHeight(clause, c)
		d.ensure(clauseH)

		// Título de la cláusula en negrita (tamaño 11).
		d.events = append(d.events, layoutEvent{Page: d.page, Kind: "clause", Text: clause.title})
		d.heading(clause.title, fontSizeClauseTitle)
		// Cuerpo justificado (tamaño 10).
		d.justifiedParagraph(clause.text, fontSizeBody)

		// Detalle del plan (cláusula 16).
		if clause.number == 16 {
			d.plan(c.Plan, c.Trip)
		}
		// Tabla de pasajeros (cláusula 22).
		if clause.number == 22 {
			d.passengerTable(c.Passengers)
		}

		d.y += clauseSpacing
	}

	// Página de firmas.
	d.addPage()
	if c.Payments.Conditions.RefundPolicyVersion >= 2 {
		d.justifiedParagraph("En comprobante, previa lectura, firman y ratifican como representantes.", fontSizeBody)
	}
	d.signatures(c)

	bytes, err := p.GetBytesPdfReturnErr()
	if err != nil {
		return nil, nil, err
	}
	return bytes, append([]layoutEvent(nil), d.events...), nil
}

type clause struct {
	number      int
	title, text string
}

// travelDatesText devuelve la frase de fechas del viaje, considerando fechas por definir.
func travelDatesText(c domain.Content) string {
	t := c.Trip
	if t.DepartureDate == "" && t.ReturnDate == "" {
		return "con fecha por definir, que será acordada posteriormente por las partes mediante un anexo"
	}
	return fmt.Sprintf("con fecha de salida el %s y retorno el %s", displayDateFull(t.DepartureDate), displayDateFull(t.ReturnDate))
}

// validityNotice devuelve la cláusula de vigencia, considerando fechas por definir.
func validityNotice(c domain.Content) string {
	days := c.Payments.Conditions.CancellationNoticeDays
	if c.Trip.DepartureDate == "" && c.Trip.ReturnDate == "" {
		return fmt.Sprintf("Las fechas de ejecución del viaje se encuentran por definir y se formalizarán mediante un anexo acordado por las partes. Una vez definidas, cualquier cambio deberá avisarse por escrito con %d días de anticipación a la salida, sin perjuicio de los acuerdos que las partes formalicen y de los derechos legales aplicables.", days)
	}
	return fmt.Sprintf("El presente contrato tendrá vigencia únicamente en las fechas estipuladas. Cualquier cambio deberá avisarse por escrito con %d días de anticipación a la salida.", days)
}

// dueDayNotice devuelve el aviso del día de vencimiento, o vacío si no se pactó.
func dueDayNotice(c domain.Content) string {
	i := c.Payments.Installments
	if f := i.FinalInstallment; f != nil {
		return fmt.Sprintf("Las cuotas regulares vencen el día %d de cada mes. La cuota final adicional de %s vence el %s.", i.StartDay, money(f.Amount), displayDate(f.DueDate+"T00:00:00Z"))
	}
	if i.StartDay > 0 && i.StartYear > 0 {
		return fmt.Sprintf("El vencimiento será el día %d de cada mes; si un mes no contempla dicho día, vencerá el último día de ese mes, manteniéndose el día originalmente pactado para los meses siguientes.", i.StartDay)
	}
	return ""
}

// discountNotice devuelve el aviso de descuento por pago en efectivo, o vacío si no aplica.
func discountNotice(c domain.Content) string {
	if c.Payments.DiscountPercentage > 0 {
		return fmt.Sprintf("Se aplicará un descuento de %s%% sobre el valor de la cuota única y exclusivamente cuando esta sea pagada en efectivo.", percentage(c.Payments.DiscountPercentage))
	}
	return ""
}

// portalNotice devuelve las instrucciones del portal de pagos, o vacío mientras no se emita.
func portalNotice(c domain.Content) string {
	if c.PaymentPortal == nil || c.EffectivePaymentMode() == domain.PaymentModeManual {
		return ""
	}
	if c.EffectivePaymentMode() == domain.PaymentModeGroup {
		return fmt.Sprintf("Para consultar y pagar la cuenta grupal, ingrese a %s e identifique el contrato mediante su código de contrato %s y el código de acceso de gira %s. Antes de pagar deberá indicar un correo electrónico válido para recibir el comprobante de pago y la boleta de venta del SII.", c.PaymentPortal.URL, c.PaymentPortal.ContractID, c.PaymentPortal.TripCode)
	}
	return fmt.Sprintf("Para consultar y pagar las cuotas individuales, ingrese a %s e identifique al pasajero mediante su RUT y el código del viaje %s. La consulta estará disponible una vez que el Operador complete la puesta en marcha de la cobranza. Antes de pagar deberá indicar un correo electrónico válido para recibir el comprobante de pago y la boleta de venta del SII. El código es de uso del grupo; su eventual reemplazo por seguridad será comunicado por el Operador y no modificará los importes ni vencimientos pactados.", c.PaymentPortal.URL, c.PaymentPortal.TripCode)
}

// personAt devuelve el representante en la posición indicada (base 1) o marcadores sin información.
func personAt(rows []domain.Person, position int) domain.Person {
	if position >= 1 && position <= len(rows) {
		return rows[position-1]
	}
	return domain.Person{}
}

// templateValues resuelve todas las variables del catálogo para un contrato.
func templateValues(c domain.Content) map[string]string {
	p, co, t := c.Payments, c.Payments.Conditions, c.Trip
	start := monthName(p.Installments.StartMonth)
	if dates, err := p.Installments.DueDates(); err == nil && len(dates) > 0 {
		start = displayDate(dates[0] + "T00:00:00Z")
	}
	regularCount := p.Installments.Quantity
	amounts := exactGroupInstallmentAmounts(p.GroupBalance, p.Installments.Quantity)
	if f := p.Installments.FinalInstallment; f != nil && regularCount > 1 {
		regularCount--
		amounts = append(exactGroupInstallmentAmounts(p.GroupBalance-f.Amount, regularCount), f.Amount)
	}
	formattedSchedule := make([]string, 0, len(amounts))
	for index, amount := range amounts {
		formattedSchedule = append(formattedSchedule, fmt.Sprintf("cuota %d: %s", index+1, money(amount)))
	}
	values := map[string]string{
		"operator.rut":                              formatRUT(fallback(p.BankAccount.HolderDNI)),
		"operator.representatives":                  people(c.Representatives),
		"client.representatives":                    people(c.ClientRepresentatives),
		"institution.name":                          fallback(c.Institution.Name),
		"institution.course":                        fallback(c.Institution.Course),
		"institution.address":                       fallback(c.Institution.Address),
		"trip.city":                                 fallback(t.City),
		"trip.contractDate":                         displayDate(t.ContractDate),
		"trip.destination":                          fallback(t.Destination),
		"trip.departureDate":                        displayDateFull(t.DepartureDate),
		"trip.returnDate":                           displayDateFull(t.ReturnDate),
		"trip.departurePoint":                       fallback(t.DeparturePoint),
		"trip.days":                                 strconv.Itoa(t.Days),
		"trip.nights":                               strconv.Itoa(t.Nights),
		"trip.travelDates":                          travelDatesText(c),
		"trip.validityNotice":                       validityNotice(c),
		"payments.totalPassengers":                  strconv.Itoa(p.TotalPassengers),
		"payments.freePassengers":                   strconv.Itoa(p.FreePassengers),
		"payments.pricePerPerson":                   money(p.PricePerPerson),
		"payments.totalGroup":                       money(p.TotalGroup),
		"payments.downPayment":                      money(p.DownPayment),
		"payments.groupBalance":                     money(p.GroupBalance),
		"payments.daysBeforePayment":                strconv.Itoa(p.DaysBeforePayment),
		"payments.maxExchangeRate":                  money(p.MaxExchangeRate),
		"payments.installments.quantity":            strconv.Itoa(regularCount),
		"payments.installments.groupValue":          money(p.Installments.GroupInstallmentValue),
		"payments.installments.groupSchedule":       strings.Join(formattedSchedule, "; "),
		"payments.installments.individualValue":     money(p.Installments.IndividualInstallmentValue),
		"payments.installments.startDate":           start,
		"payments.dueDayNotice":                     dueDayNotice(c),
		"payments.discountNotice":                   discountNotice(c),
		"payments.portalNotice":                     portalNotice(c),
		"payments.bankAccount.email":                fallback(p.BankAccount.Email),
		"conditions.depositPercentageWithFlight":    strconv.Itoa(co.DepositPercentageWithFlight),
		"conditions.depositPercentageWithoutFlight": strconv.Itoa(co.DepositPercentageWithoutFlight),
		"conditions.specialProgramDeposit":          money(co.SpecialProgramDeposit),
		"conditions.daysBeforeFlightBalance":        strconv.Itoa(co.DaysBeforeFlightBalance),
		"conditions.daysBeforeTerrestrialBalance":   strconv.Itoa(co.DaysBeforeTerrestrialBalance),
		"conditions.cancellationPenaltyPercentage":  strconv.Itoa(co.CancellationPenaltyPercentage),
		"conditions.cancellationNoticeDays":         strconv.Itoa(co.CancellationNoticeDays),
		"conditions.complaintDeadlineDays":          strconv.Itoa(co.ComplaintDeadlineDays),
	}
	for position := 1; position <= domain.TemplateRepresentativeSlots; position++ {
		operator, client := personAt(c.Representatives, position), personAt(c.ClientRepresentatives, position)
		values[fmt.Sprintf("operator.representatives.%d.name", position)] = strings.ToUpper(fallback(operator.Name))
		values[fmt.Sprintf("operator.representatives.%d.dni", position)] = formatRUT(fallback(operator.DNI))
		values[fmt.Sprintf("client.representatives.%d.name", position)] = strings.ToUpper(fallback(client.Name))
		values[fmt.Sprintf("client.representatives.%d.dni", position)] = formatRUT(fallback(client.DNI))
	}
	return values
}

// renderTemplateClause sustituye las variables de una cláusula o comparecencia con los datos del contrato.
// Una variable vacía también consume el espacio que la precede para no dejar huecos.
func renderTemplateClause(template string, c domain.Content) (string, error) {
	result := template
	for key, value := range templateValues(c) {
		token := "{{" + key + "}}"
		if value == "" {
			result = strings.ReplaceAll(result, " "+token, "")
		}
		result = strings.ReplaceAll(result, token, value)
	}
	if strings.Contains(result, "{{") {
		return "", fmt.Errorf("la clausula contiene una variable sin resolver")
	}
	return result, nil
}

func buildGeneral(c domain.Content) string {
	return fmt.Sprintf("En %s, %s, entre GIRAS INDÓMITO LIMITADA, RUT %s, representada legalmente por %s, según se acredita, en adelante \"El Operador\", por una parte; y por otra, %s, en representación del %s, curso %s, en adelante \"El Pasajero\" o \"Los Representantes\".", fallback(c.Trip.City), displayDate(c.Trip.ContractDate), formatRUT(fallback(c.Payments.BankAccount.HolderDNI)), people(c.Representatives), people(c.ClientRepresentatives), fallback(c.Institution.Name), fallback(c.Institution.Course))
}
func buildClauses(c domain.Content) []clause {
	p := c.Payments
	co := p.Conditions
	t := c.Trip
	travelDates := travelDatesText(c)
	start := monthName(p.Installments.StartMonth)
	if dates, err := p.Installments.DueDates(); err == nil {
		start = displayDate(dates[0] + "T00:00:00Z")
	}
	regularCount := p.Installments.Quantity
	if p.Installments.FinalInstallment != nil {
		regularCount--
	}
	paymentClause := fmt.Sprintf("La cantidad inicial es de %d pasajeros pagantes, más %d pasajeros liberados de pago. El valor total por cada pasajero pagante asciende a %s, totalizando %s para el grupo. Al momento de la firma se efectuará un abono inicial de %s, quedando un saldo grupal de %s. Dicho saldo será pagado en %d cuotas mensuales, cada una por un valor grupal de %s, equivalentes a una cuota mensual individual de %s por cada pasajero pagante, a contar de %s.", p.TotalPassengers, p.FreePassengers, money(p.PricePerPerson), money(p.TotalGroup), money(p.DownPayment), money(p.GroupBalance), regularCount, money(p.Installments.GroupInstallmentValue), money(p.Installments.IndividualInstallmentValue), start)
	if c.EffectivePaymentMode() == domain.PaymentModeGroup {
		amounts := exactGroupInstallmentAmounts(p.GroupBalance, p.Installments.Quantity)
		formatted := make([]string, 0, len(amounts))
		for index, amount := range amounts {
			formatted = append(formatted, fmt.Sprintf("cuota %d: %s", index+1, money(amount)))
		}
		paymentClause = fmt.Sprintf("La modalidad de pago es grupal. Existe una sola cuenta para este contrato. El valor total del grupo es %s. Al momento de la firma se efectuará un abono inicial de %s, quedando un saldo grupal de %s. Dicho saldo será pagado en %d cuotas mensuales (%s), a contar de %s. Cada checkout cobra el monto completo de la primera cuota pendiente.", money(p.TotalGroup), money(p.DownPayment), money(p.GroupBalance), p.Installments.Quantity, strings.Join(formatted, "; "), start)
	}
	if notice := dueDayNotice(c); notice != "" {
		paymentClause += " " + notice
	}
	withdrawalClause := fmt.Sprintf("En caso de que el pasajero, los pasajeros o el grupo completo desista del viaje, perderá automáticamente el %d%% del valor total del viaje como compensación por reservas y gastos operacionales.", co.CancellationPenaltyPercentage)
	passengerChangeClause := "En la eventualidad de que no se cumpla con la cantidad de pasajeros acordada en el artículo DÉCIMO SÉPTIMO, se deberá cancelar la cantidad total acordada en el artículo anterior. En caso de no alcanzar el monto, se debe avisar con anterioridad al Operador para buscar una solución que implique el cambio del programa."
	if co.RefundPolicyVersion >= 2 {
		withdrawalClause = withdrawalPolicyClause
		passengerChangeClause = "La baja de uno o más pasajeros no modificará automáticamente el valor de las cuotas de los pasajeros que continúen en el viaje. Para mantener dichos valores, las partes podrán acordar la incorporación de reemplazantes o la adecuación de los servicios contratados. Toda alta, baja, sustitución o modificación de servicios deberá constar en un anexo aprobado por las partes. Los pagos del pasajero saliente no se transferirán automáticamente al reemplazante; las devoluciones se regirán por el artículo VIGÉSIMO PRIMERO."
	}
	validityClause := validityNotice(c)
	if notice := discountNotice(c); notice != "" {
		paymentClause += " " + notice
	}
	paymentClause += fmt.Sprintf(" El viaje debe estar pagado como máximo %d días antes de la salida. Si el dólar supera %s, el viaje deberá reprogramarse o pagarse la diferencia.", p.DaysBeforePayment, money(p.MaxExchangeRate))
	if c.EffectivePaymentMode() == domain.PaymentModeManual {
		paymentClause += fmt.Sprintf(" El pago se efectuará exclusivamente en efectivo; en caso de pagar con otro medio de pago, la cuota quedará sin efecto del descuento. Enviar comprobante a %s.", p.BankAccount.Email)
	}
	if notice := portalNotice(c); notice != "" {
		paymentClause += " " + notice
	}
	rosterClause := "El Operador habilitará a los Representantes o al Pasajero el acceso a un portal en línea para registrar y actualizar la lista de pasajeros del programa. Es responsabilidad exclusiva del Pasajero y de los Representantes mantener dicha lista completa, veraz y al día, con todos los datos exigidos. La lista registrada es la que se presentará en pasos fronterizos y trámites aduaneros. Cualquier omisión, dato faltante o desactualización y sus consecuencias serán de exclusiva responsabilidad del Pasajero y de los Representantes."
	if co.RefundPolicyVersion >= 2 {
		portalSentence := " El portal de pagos permite consultar y pagar cuotas; no habilita modificaciones de la nómina."
		if c.EffectivePaymentMode() == domain.PaymentModeManual {
			portalSentence = ""
		}
		rosterClause = "Los Representantes deberán entregar información completa y veraz de los pasajeros e informar oportunamente cualquier cambio. Las altas, bajas y sustituciones se formalizarán mediante anexo aprobado por las partes, sin alterar el contrato original ni transferir pagos automáticamente." + portalSentence + " Antes de la salida, las partes revisarán la nómina vigente para los trámites del viaje."
	}
	clauses := []clause{
		{1, "PRIMERO:", fmt.Sprintf("El Operador y el Pasajero han convenido la realización de un programa de viaje con destino a %s, %s, partiendo desde %s, domiciliado en %s, y retornando al mismo lugar de origen. El programa detallado ha sido firmado por los comparecientes y forma parte integrante de este contrato por acuerdo unánime de ambas partes.", fallback(t.Destination), travelDates, fallback(t.DeparturePoint), fallback(c.Institution.Address))},
		{2, "SEGUNDO:", "El transporte de los pasajeros se realizará en los medios pactados en el presente contrato, ya sean aéreos, terrestres o marítimos, cuya prestación es de exclusiva responsabilidad del Operador."},
		{3, "TERCERO:", "El alojamiento hotelero de los pasajeros se realizará en los hoteles, habitaciones y regímenes pactados. Sin perjuicio de lo anterior, estos podrán ser modificados garantizando la misma categoría y condiciones de los servicios contratados, asegurando que todos los pasajeros del grupo permanezcan en un mismo establecimiento."},
		{4, "CUARTO:", "El Operador podrá introducir cambios en las rutas y horarios previamente establecidos, siempre que sean acordados con los Representantes del viaje, por las siguientes razones: a) De fuerza mayor, cuando pudieran afectar la seguridad de los pasajeros; b) Aquellas destinadas a mejorar el cumplimiento de los objetivos previstos."},
		{5, "QUINTO:", "El programa deberá cumplirse en los términos estipulados. En todo caso, el representante del Operador (Coordinador) podrá convenir con los Representantes otras actividades que sean consideradas apropiadas por las partes. Estas ampliaciones del programa original serán de exclusivo cargo de los Representantes."},
		{6, "SEXTO:", "La seguridad de los pasajeros es responsabilidad común de ambas partes. Las responsabilidades que se originen por conducta inadecuada de los pasajeros son de carácter individual, según corresponda al o los autores directos."},
		{7, "SÉPTIMO:", "Cualquier daño, desperfecto o deterioro parcial de partes, piezas, instalaciones o accesorios de los vehículos o de los establecimientos comerciales, hoteles, moteles, restaurantes y otros que presten servicios previstos en el programa, ocasionado por hecho o culpa del pasajero o sus acompañantes, será de responsabilidad exclusiva de sus autores, si se pueden identificar, o del grupo en su totalidad si ello no fuera posible. Corresponderá al pasajero o sus acompañantes indemnizar inmediatamente a los afectados. El Operador deslinda toda responsabilidad en dichos eventos, sin perjuicio de cooperar en la búsqueda de soluciones apropiadas y justas."},
		{8, "OCTAVO:", "El Operador no se responsabilizará por daños y perjuicios que pudieran sufrir los pasajeros, sus bienes o personas, cuando la responsabilidad sea de estos mismos. Es deber del o los pasajeros mayores de edad velar por la integridad de los estudiantes, así como también controlar y regular el consumo de bebidas alcohólicas, drogas y/o medicamentos."},
		{9, "NOVENO:", "Todos los gastos que se generen como consecuencia de acciones u omisiones de los pasajeros serán de exclusivo cargo de estos. Asimismo, los gastos que se generen como consecuencia de acciones u omisiones del Operador serán de exclusivo cargo de este último."},
		{10, "DÉCIMO:", "En caso de que el viaje tuviera que acortarse o prolongarse de los términos pactados por razones fuera de control de ambas partes, tales como catástrofes naturales, accidentes, cortes de puentes, caminos obstruidos u otras no imputables al Operador ni al Pasajero, se considerará que no se pudieron cumplir por fuerza mayor. Sin perjuicio de lo anterior, el Operador prestará toda la ayuda necesaria para dar por cumplido el servicio o buscar las compensaciones que correspondan."},
		{11, "DÉCIMO PRIMERO:", "Los participantes del programa quedan cubiertos por el seguro correspondiente a los vehículos de transporte de pasajeros, según la legislación del país de destino."},
		{12, "DÉCIMO SEGUNDO:", fmt.Sprintf("Los programas incluirán exclusivamente lo señalado en el presente contrato y serán confirmados bajo previa reserva con una cuota inicial correspondiente al %d%% del valor del programa con aéreos y %d%% en aquellos que no incluyen aéreos, o la suma de %s por persona en caso de Programas Especiales. Dicho monto será abonado al valor total. El saldo faltante deberá estar cancelado en un plazo no superior a %d días antes de la salida del vuelo o %d días antes de la ocupación de los servicios terrestres.", co.DepositPercentageWithFlight, co.DepositPercentageWithoutFlight, money(co.SpecialProgramDeposit), co.DaysBeforeFlightBalance, co.DaysBeforeTerrestrialBalance)},
		{13, "DÉCIMO TERCERO:", "Todo pasajero que documente o cancele la totalidad del viaje con posterioridad al tiempo estipulado en el contrato estará sujeto a las diferencias de precio que pudieran producirse por variación del tipo de cambio y/o intereses que procedieran."},
		{14, "DÉCIMO CUARTO:", "En caso de modificaciones al programa contratado en fechas posteriores por parte del Pasajero, dichos cambios podrán hacerse efectivos siempre que existan disponibilidades por parte de los prestadores de servicios. Cualquier costo adicional será de exclusiva responsabilidad del Pasajero."},
		{15, "DÉCIMO QUINTO:", "Será de exclusiva responsabilidad del Pasajero cumplir con toda la documentación y requisitos para ingresar al país de destino, como la presentación de documentos vigentes en aeropuertos y aduanas. Los costos adicionales por incumplimiento serán de exclusiva responsabilidad del Pasajero."},
		{16, "DÉCIMO SEXTO:", "El programa contratado incluirá los siguientes servicios:"},
		{17, "DÉCIMO SÉPTIMO:", paymentClause},
		{18, "DÉCIMO OCTAVO:", passengerChangeClause},
		{19, "DÉCIMO NOVENO:", fmt.Sprintf("Ante cualquier reclamo respecto de los servicios contratados, el Pasajero deberá informar por escrito dentro de %d días. Las dificultades que no puedan solucionarse armoniosamente se someterán a un árbitro arbitrador designado de común acuerdo y, en subsidio, a la justicia ordinaria.", co.ComplaintDeadlineDays)},
		{20, "VIGÉSIMO:", validityClause},
		{21, "VIGÉSIMO PRIMERO:", withdrawalClause},
		{22, "VIGÉSIMO SEGUNDO:", rosterClause},
		{23, "", "En comprobante, previa lectura, firman y ratifican como representantes."}}
	if c.EffectivePaymentMode() == domain.PaymentModeGroup {
		for index := range clauses {
			clauses[index].text = strings.ReplaceAll(clauses[index].text, "individual", "personal")
			clauses[index].text = strings.ReplaceAll(clauses[index].text, "Individual", "Personal")
		}
	}
	return clauses
}

// ─── Métodos de dibujo ───────────────────────────────────────────────────────

func (d *contractPDF) addPage() {
	d.pdf.AddPage()
	d.page++
	d.y = 160
	pdfbrand.DrawHeader(d.pdf)
	d.events = append(d.events, layoutEvent{Page: d.page, Kind: "header", Text: "pdfbrand.DrawHeader", X: -8, Y: 0})
	pdfbrand.DrawFooter(d.pdf)
	d.events = append(d.events, layoutEvent{Page: d.page, Kind: "footer", Text: "pdfbrand.DrawFooter", X: -15, Y: pdfbrand.FooterTop})
	if d.preview {
		_ = d.pdf.SetFont("courier", "", 120)
		d.pdf.SetTextColor(230, 230, 230)
		w, _ := d.pdf.MeasureTextWidth("BORRADOR")
		centerX := pageWidth / 2
		centerY := pageHeight / 2
		d.pdf.SetX(centerX - w/2 + 20)
		d.pdf.SetY(centerY - 30)
		d.pdf.Rotate(55, centerX, centerY)
		_ = d.pdf.Cell(nil, "BORRADOR")
		d.pdf.RotateReset()
		d.pdf.SetTextColor(0, 0, 0)
	}
}

// ensure verifica que quede espacio suficiente antes del footer. Si no, agrega una nueva página.
func (d *contractPDF) ensure(h float64) {
	if d.y+h > 710 {
		d.addPage()
	}
}

// setFont alterna entre la fuente regular y bold.
func (d *contractPDF) setFont(bold bool, size int) {
	if bold {
		_ = d.pdf.SetFont("courier-bold", "", size)
	} else {
		_ = d.pdf.SetFont("courier", "", size)
	}
}

// center dibuja texto centrado horizontalmente.
func (d *contractPDF) center(text string, size int, bold bool) {
	d.setFont(bold, size)
	d.ensure(float64(size + 8))
	w, _ := d.pdf.MeasureTextWidth(text)
	x := (pageWidth - w) / 2
	d.pdf.SetX(x)
	d.pdf.SetY(d.y)
	_ = d.pdf.Cell(nil, text)
	d.y += float64(size) + 6
}

// heading dibuja un título de cláusula en negrita.
func (d *contractPDF) heading(text string, size int) {
	if text == "" {
		return
	}
	d.ensure(float64(size) + 8)
	d.setFont(true, size)
	d.pdf.SetX(margin)
	d.pdf.SetY(d.y)
	_ = d.pdf.Cell(nil, text)
	d.y += float64(size) + 5
}

// justifiedParagraph dibuja un párrafo con texto justificado, midiendo el ancho
// real de cada palabra con la fuente activa.
func (d *contractPDF) justifiedParagraph(text string, size int) {
	d.setFont(false, size)
	cw := contentWidth()
	lines := d.wrapByWidth(text, cw, false, size)

	for i, line := range lines {
		d.ensure(lineHeightBody)
		isLast := i == len(lines)-1
		d.drawJustifiedLine(line, margin, d.y, cw, isLast, false, size)
		d.y += lineHeightBody
	}
}

// drawJustifiedLine dibuja una línea de texto justificada distribuyendo el
// espacio sobrante entre las palabras. La última línea de un párrafo no se
// justifica (queda alineada a la izquierda, como el legacy).
func (d *contractPDF) drawJustifiedLine(line string, x, y, maxWidth float64, isLastLine bool, bold bool, size int) {
	d.setFont(bold, size)
	words := strings.Fields(line)

	if isLastLine || len(words) <= 1 {
		d.pdf.SetX(x)
		d.pdf.SetY(y)
		_ = d.pdf.Cell(nil, strings.Join(words, " "))
		return
	}

	// Medir el ancho natural de las palabras (sin espacios).
	var wordsWidth float64
	for _, word := range words {
		w, _ := d.pdf.MeasureTextWidth(word)
		wordsWidth += w
	}

	// Medir el ancho de un espacio normal.
	spaceW, _ := d.pdf.MeasureTextWidth(" ")
	naturalWidth := wordsWidth + float64(len(words)-1)*spaceW
	extraPerGap := 0.0
	if len(words) > 1 && maxWidth > naturalWidth {
		extraPerGap = (maxWidth - naturalWidth) / float64(len(words)-1)
	}

	currentX := x
	for i, word := range words {
		d.pdf.SetX(currentX)
		d.pdf.SetY(y)
		_ = d.pdf.Cell(nil, word)
		if i < len(words)-1 {
			w, _ := d.pdf.MeasureTextWidth(word)
			currentX += w + spaceW + extraPerGap
		}
	}
}

// wrapByWidth divide el texto en líneas que caben en maxWidth, midiendo el
// ancho real con la fuente activa. Reemplaza la función wrap() que cortaba a
// 76 caracteres fijos.
func (d *contractPDF) wrapByWidth(text string, maxWidth float64, bold bool, size int) []string {
	d.setFont(bold, size)
	words := strings.Fields(text)
	var lines []string
	var line string

	for _, word := range words {
		test := line
		if test != "" {
			test += " "
		}
		test += word
		w, _ := d.pdf.MeasureTextWidth(test)
		if w > maxWidth && line != "" {
			lines = append(lines, line)
			line = word
		} else {
			line = test
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// estimateTextHeight calcula la altura que ocuparía un texto justificado sin dibujarlo.
func (d *contractPDF) estimateTextHeight(text string, size int, bold bool) float64 {
	cw := contentWidth()
	lines := d.wrapByWidth(text, cw, bold, size)
	return float64(len(lines)) * lineHeightBody
}

// estimateClauseHeight calcula la altura total de una cláusula incluyendo
// título, cuerpo, plan (cláusula 16) y tabla de pasajeros (cláusula 22).
func (d *contractPDF) estimateClauseHeight(cl clause, c domain.Content) float64 {
	var h float64

	// Altura del título.
	if cl.title != "" {
		h += float64(fontSizeClauseTitle) + 13
	}

	// Altura del cuerpo.
	h += d.estimateTextHeight(cl.text, fontSizeBody, false)

	// Extras de la cláusula 16 (plan + servicios).
	if cl.number == 16 {
		h += 10                                 // gap
		h += float64(fontSizeServiceTitle) + 13 // nombre del plan
		h += lineHeightBody                     // días/noches
		h += 20                                 // gap
		h += float64(fontSizeBody) + 13         // "Servicios incluidos:"
		for _, s := range c.Plan.ServicesIncluded {
			indent := 20.0
			availWidth := contentWidth() - indent
			lines := d.wrapByWidth("• "+s.Description, availWidth, false, fontSizeService)
			h += float64(len(lines)) * lineHeightService
		}
	}

	// La tabla de pasajeros (cláusula 22) se fuerza a página nueva en
	// passengerTable, así que no la sumamos aquí.

	h += clauseSpacing
	return h
}

// ─── Plan y servicios ────────────────────────────────────────────────────────

func (d *contractPDF) plan(p domain.Plan, t domain.Trip) {
	d.y += 10

	// Nombre del plan.
	d.heading(fallback(p.Name), fontSizeServiceTitle)
	d.setFont(false, fontSizeBody)
	d.ensure(lineHeightBody)
	d.pdf.SetX(margin)
	d.pdf.SetY(d.y)
	_ = d.pdf.Cell(nil, fmt.Sprintf("%d días / %d noches de estadía", t.Days, t.Nights))
	d.y += 20

	// Servicios incluidos.
	d.heading("Servicios incluidos:", fontSizeBody)
	for _, s := range p.ServicesIncluded {
		d.serviceItem("• " + s.Description)
	}
}

// serviceItem dibuja un servicio con indentación y justificado.
func (d *contractPDF) serviceItem(text string) {
	indent := 20.0
	d.setFont(false, fontSizeService)
	availWidth := contentWidth() - indent
	lines := d.wrapByWidth(text, availWidth, false, fontSizeService)

	for i, line := range lines {
		d.ensure(lineHeightService)
		isLast := i == len(lines)-1
		d.drawJustifiedLine(line, margin+indent, d.y, availWidth, isLast, false, fontSizeService)
		d.y += lineHeightService
	}
}

// ─── Tabla de pasajeros ──────────────────────────────────────────────────────

func (d *contractPDF) passengerTable(rows []domain.Passenger) {
	// La nómina siempre ocupa una página dedicada. La altura de sus filas se
	// adapta hasta 60 pasajeros para impedir que la tabla se divida.
	d.addPage()
	d.heading("NÓMINA DE PASAJEROS", fontSizeBody)
	d.y += 4
	rowHeight, fontSize := passengerTableLayout(len(rows), d.y)
	widths := []float64{24, 90, 90, 74, 76, 78, 80}
	headers := []string{"N°", "Nombres", "Apellidos", "RUT", "Fecha nac.", "Nacionalidad", "Sexo"}
	d.tableRow(headers, widths, true, rowHeight, fontSize)
	for index, r := range rows {
		d.tableRow([]string{strconv.Itoa(index + 1), r.Names, r.LastNames, formatRUT(r.DNI), displayDateShort(r.BirthDate), r.Nationality, sexLabel(r.Sex)}, widths, false, rowHeight, fontSize)
	}
}

// tableRow dibuja una fila de tabla sin colores de fondo — solo bordes negros.
func (d *contractPDF) tableRow(values []string, widths []float64, header bool, height float64, fontSize int) {
	d.setFont(header, fontSize)

	x := margin
	for i, v := range values {
		// Fondo blanco siempre (sin color).
		d.pdf.SetFillColor(255, 255, 255)
		d.pdf.RectFromUpperLeftWithStyle(x, d.y, widths[i], height, "F")

		// Texto negro.
		d.pdf.SetTextColor(0, 0, 0)

		lines := tableCellLines(v, widths[i], fontSize)
		if height < 18 && len(lines) > 1 {
			lines = lines[:1]
		}
		lineHeight := float64(fontSize) + 2
		for lineIndex, line := range lines {
			d.pdf.SetX(x + 4)
			d.pdf.SetY(d.y + (height-lineHeight*float64(len(lines)))/2 + float64(lineIndex)*lineHeight)
			_ = d.pdf.CellWithOption(&gopdf.Rect{W: widths[i] - 8, H: lineHeight}, line, gopdf.CellOption{Align: gopdf.Left})
		}

		// Borde negro.
		d.pdf.SetStrokeColor(0, 0, 0)
		d.pdf.SetLineWidth(passengerTableBorderWidth)
		d.pdf.RectFromUpperLeftWithStyle(x, d.y, widths[i], height, "D")
		x += widths[i]
	}
	d.pdf.SetTextColor(0, 0, 0)
	d.y += height
}

func passengerTableLayout(passengerCount int, startY float64) (float64, int) {
	const maximumRowHeight = 22.0
	available := 710.0 - startY
	rowHeight := available / float64(passengerCount+1)
	if rowHeight > maximumRowHeight {
		rowHeight = maximumRowHeight
	}
	fontSize := int(rowHeight - 3)
	if fontSize > fontSizeService {
		fontSize = fontSizeService
	}
	if fontSize < 5 {
		fontSize = 5
	}
	return rowHeight, fontSize
}

// ─── Firmas ──────────────────────────────────────────────────────────────────

func (d *contractPDF) signatures(c domain.Content) {
	// La página comienza bajo el header (y=160). Este margen mantiene el área
	// destinada a firmar completamente separada de la imagen institucional.
	d.y += 70

	col1X := margin + 40.0
	col2X := pageWidth/2 + 40.0
	signatureSpace := 112.0

	operatorY := d.y
	clientY := d.y

	// Columna operadores.
	for _, p := range c.Representatives {
		d.ensure(signatureSpace)
		d.pdf.Line(col1X, operatorY, col1X+200, operatorY)
		operatorY += 16

		d.setFont(false, fontSizeSignatureDetail)
		d.pdf.SetX(col1X)
		d.pdf.SetY(operatorY)
		_ = d.pdf.Cell(nil, "RUT "+formatRUT(fallback(p.DNI)))
		operatorY += 13

		d.pdf.SetX(col1X)
		d.pdf.SetY(operatorY)
		_ = d.pdf.Cell(nil, strings.ToUpper(fallback(p.Name)))
		operatorY += 13

		d.setFont(true, fontSizeSignatureDetail)
		d.pdf.SetX(col1X)
		d.pdf.SetY(operatorY)
		_ = d.pdf.Cell(nil, "El Operador")
		operatorY += signatureSpace - 42
	}

	// Columna clientes.
	for _, p := range c.ClientRepresentatives {
		d.ensure(signatureSpace)
		d.pdf.Line(col2X, clientY, col2X+200, clientY)
		clientY += 16

		d.setFont(false, fontSizeSignatureDetail)
		d.pdf.SetX(col2X)
		d.pdf.SetY(clientY)
		_ = d.pdf.Cell(nil, "RUT "+formatRUT(fallback(p.DNI)))
		clientY += 13

		d.pdf.SetX(col2X)
		d.pdf.SetY(clientY)
		_ = d.pdf.Cell(nil, strings.ToUpper(fallback(p.Name)))
		clientY += 13

		d.setFont(true, fontSizeSignatureDetail)
		d.pdf.SetX(col2X)
		d.pdf.SetY(clientY)
		_ = d.pdf.Cell(nil, "El Representante")
		clientY += signatureSpace - 42
	}
}

// ─── Funciones auxiliares ────────────────────────────────────────────────────

func people(rows []domain.Person) string {
	parts := make([]string, 0, len(rows))
	for _, p := range rows {
		parts = append(parts, fmt.Sprintf("%s, cédula nacional de identidad número %s", strings.ToUpper(fallback(p.Name)), formatRUT(fallback(p.DNI))))
	}
	if len(parts) == 0 {
		return ":::SIN REPRESENTANTE:::"
	}
	return strings.Join(parts, ", ")
}
func fallback(v string) string {
	if strings.TrimSpace(v) == "" {
		return ":::SIN INFORMACIÓN:::"
	}
	return strings.TrimSpace(v)
}

// money formatea un monto con separador de miles (formato chileno).
// Ejemplo: 1234567 → "$1.234.567"
func money(v int64) string {
	s := fmt.Sprintf("%d", v)
	if v < 0 {
		s = s[1:] // quitar el signo para formatear
	}
	n := len(s)
	if n <= 3 {
		if v < 0 {
			return "-$" + s
		}
		return "$" + s
	}
	var result strings.Builder
	remainder := n % 3
	if remainder > 0 {
		result.WriteString(s[:remainder])
	}
	for i := remainder; i < n; i += 3 {
		if result.Len() > 0 {
			result.WriteByte('.')
		}
		result.WriteString(s[i : i+3])
	}
	if v < 0 {
		return "-$" + result.String()
	}
	return "$" + result.String()
}

func percentage(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// Meses en español para formateo de fechas.
var spanishMonths = []string{
	"enero", "febrero", "marzo", "abril", "mayo", "junio",
	"julio", "agosto", "septiembre", "octubre", "noviembre", "diciembre",
}

// monthName convierte un número de mes ("01".."12") al nombre en español.
func monthName(v string) string {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 || n > 12 {
		return fallback(v)
	}
	return spanishMonths[n-1]
}

// displayDate devuelve la fecha en formato simple: "1 de septiembre de 2026".
func displayDate(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback(value)
	}
	if date, err := time.Parse(time.RFC3339Nano, value); err == nil {
		d := date.UTC()
		return fmt.Sprintf("%d de %s de %d", d.Day(), spanishMonths[d.Month()-1], d.Year())
	}
	if date, err := time.Parse(time.RFC3339, value); err == nil {
		d := date.UTC()
		return fmt.Sprintf("%d de %s de %d", d.Day(), spanishMonths[d.Month()-1], d.Year())
	}
	return fallback(value)
}

// Días de la semana en español.
var spanishWeekdays = []string{
	"domingo", "lunes", "martes", "miércoles", "jueves", "viernes", "sábado",
}

// displayDateFull devuelve la fecha en formato completo: "lunes 1 de septiembre de 2026".
func displayDateFull(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback(value)
	}
	if date, err := time.Parse(time.RFC3339Nano, value); err == nil {
		d := date.UTC()
		return fmt.Sprintf("%s %d de %s de %d", spanishWeekdays[d.Weekday()], d.Day(), spanishMonths[d.Month()-1], d.Year())
	}
	if date, err := time.Parse(time.RFC3339, value); err == nil {
		d := date.UTC()
		return fmt.Sprintf("%s %d de %s de %d", spanishWeekdays[d.Weekday()], d.Day(), spanishMonths[d.Month()-1], d.Year())
	}
	return fallback(value)
}

// displayDateShort devuelve la fecha en formato corto DD/MM/YYYY (para tablas).
func displayDateShort(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback(value)
	}
	if date, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return date.UTC().Format("02/01/2006")
	}
	if date, err := time.Parse(time.RFC3339, value); err == nil {
		return date.UTC().Format("02/01/2006")
	}
	return fallback(value)
}

// formatRUT formatea un RUT chileno con puntos y guión.
// Ejemplo: "12345678-9" → "12.345.678-9"
func formatRUT(rut string) string {
	clean := strings.ReplaceAll(strings.ReplaceAll(rut, ".", ""), " ", "")
	if !strings.Contains(clean, "-") || len(clean) < 3 {
		return rut
	}
	parts := strings.SplitN(clean, "-", 2)
	body := parts[0]
	dv := parts[1]

	// Agregar puntos al cuerpo.
	var formatted strings.Builder
	n := len(body)
	remainder := n % 3
	if remainder > 0 {
		formatted.WriteString(body[:remainder])
	}
	for i := remainder; i < n; i += 3 {
		if formatted.Len() > 0 {
			formatted.WriteByte('.')
		}
		formatted.WriteString(body[i : i+3])
	}
	return formatted.String() + "-" + dv
}

func sexLabel(v string) string {
	switch v {
	case "FEMALE":
		return "Femenino"
	case "MALE":
		return "Masculino"
	case "OTHER":
		return "Otro"
	case "NOT_SPECIFIED":
		return "No indica"
	default:
		return fallback(v)
	}
}

// tableCellLines divide el texto de una celda en líneas que quepan en el ancho
// dado, usando un estimado de ancho por carácter para la fuente del tamaño
// indicado.
func tableCellLines(value string, width float64, fontSize int) []string {
	charWidth := float64(fontSize) * 0.5
	max := int(width / charWidth)
	if max < 5 {
		max = 5
	}
	lines := wrap(value, max)
	if len(lines) <= 2 {
		return lines
	}
	last := []rune(lines[1])
	if len(last) >= max {
		last = last[:max-1]
	}
	lines[1] = string(last) + "…"
	return lines[:2]
}

// wrap divide texto por conteo de caracteres (solo para celdas de tabla donde
// no se justifica). Para párrafos se usa wrapByWidth.
func wrap(text string, max int) []string {
	words := strings.Fields(text)
	lines := []string{}
	line := ""
	for _, word := range words {
		if len([]rune(line))+1+len([]rune(word)) > max {
			lines = append(lines, line)
			line = word
		} else if line == "" {
			line = word
		} else {
			line += " " + word
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

func exactGroupInstallmentAmounts(total int64, quantity int) []int64 {
	if total < 0 || quantity <= 0 {
		return nil
	}
	amounts := make([]int64, quantity)
	base := total / int64(quantity)
	amounts[0] = base + total%int64(quantity)
	for index := 1; index < quantity; index++ {
		amounts[index] = base
	}
	return amounts
}
