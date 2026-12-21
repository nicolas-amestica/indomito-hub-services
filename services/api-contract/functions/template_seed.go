package functions

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"
)

// seedPolicyVersion es la política de devolución vigente para contratos nuevos.
const seedPolicyVersion = 2

// migrationTemplateContent construye un contrato con valores centinela únicos. Cada valor se
// reemplaza después por su variable, de modo que la plantilla inicial conserve el texto vigente
// sin incrustar datos de un contrato concreto.
func migrationTemplateContent(mode domain.PaymentMode) domain.Content {
	return domain.Content{
		PaymentMode:           mode,
		Representatives:       []domain.Person{{Name: "ZZOPERADORZZ", DNI: "11111111-1"}},
		ClientRepresentatives: []domain.Person{{Name: "ZZCLIENTEZZ", DNI: "22222222-2"}},
		Institution:           domain.Institution{Name: "ZZINSTITUCIONZZ", Address: "ZZDIRECCIONZZ", Course: "ZZCURSOZZ"},
		Trip: domain.Trip{
			City: "ZZCIUDADZZ", ContractDate: "2098-11-27T00:00:00Z", Destination: "ZZDESTINOZZ",
			DepartureDate: "2098-12-29T00:00:00Z", ReturnDate: "2099-02-27T00:00:00Z",
			Days: 9191, Nights: 9090, DeparturePoint: "ZZPARTIDAZZ",
		},
		Payments: domain.Payments{
			TotalPassengers: 7311, FreePassengers: 2917, PricePerPerson: 1234567,
			TotalGroup: 9876543, DownPayment: 234567, GroupBalance: 8765432,
			DaysBeforePayment: 4343, MaxExchangeRate: 6543211,
			Installments: domain.Installments{Quantity: 37, GroupInstallmentValue: 345678, IndividualInstallmentValue: 45678, StartMonth: "01", StartYear: 2099, StartDay: 31},
			Conditions: domain.Conditions{
				RefundPolicyVersion:            seedPolicyVersion,
				DepositPercentageWithFlight:    7771,
				DepositPercentageWithoutFlight: 7772,
				SpecialProgramDeposit:          7654321,
				DaysBeforeFlightBalance:        4741,
				DaysBeforeTerrestrialBalance:   4742,
				CancellationPenaltyPercentage:  7773,
				CancellationNoticeDays:         4743,
				ComplaintDeadlineDays:          4744,
			},
			BankAccount: domain.BankAccount{HolderDNI: "33333333-3", Email: "zzcomprobantes@zz.test"},
		},
	}
}

// seedTemplate genera la comparecencia y las cláusulas iniciales de una modalidad a partir del texto vigente.
func seedTemplate(mode domain.PaymentMode) ([]domain.TemplateClause, string) {
	content := migrationTemplateContent(mode)
	legacy := buildClauses(content)
	clauses := make([]domain.TemplateClause, 0, len(legacy))
	for _, item := range legacy {
		text := seedTemplateText(item.text, content)
		if item.number == 17 {
			text = strings.Replace(text, " El viaje debe estar pagado", " {{payments.discountNotice}} El viaje debe estar pagado", 1)
			if mode != domain.PaymentModeManual {
				text += " {{payments.portalNotice}}"
			}
		}
		clauses = append(clauses, domain.TemplateClause{ID: fmt.Sprintf("clause-%02d", item.number), Order: item.number, Title: item.title, Content: text})
	}
	return clauses, seedTemplateText(buildGeneral(content), content)
}

var integerPattern = regexp.MustCompile(`^\d+$`)

// seedTemplateText reemplaza cada valor centinela del contrato por su variable. Los textos largos se
// sustituyen primero para que una frase completa no quede fragmentada por valores más cortos.
func seedTemplateText(text string, content domain.Content) string {
	type replacement struct{ key, value string }
	var textual, numeric []replacement
	for key, value := range templateValues(content) {
		if value == "" || isIndexedRepresentative(key) || strings.HasSuffix(key, "discountNotice") || strings.HasSuffix(key, "portalNotice") {
			continue
		}
		if integerPattern.MatchString(value) {
			numeric = append(numeric, replacement{key, value})
		} else {
			textual = append(textual, replacement{key, value})
		}
	}
	sort.Slice(textual, func(i, j int) bool {
		if len(textual[i].value) != len(textual[j].value) {
			return len(textual[i].value) > len(textual[j].value)
		}
		return textual[i].key < textual[j].key
	})
	for _, item := range textual {
		text = strings.ReplaceAll(text, item.value, "{{"+item.key+"}}")
	}
	for _, item := range numeric {
		text = replaceWholeNumber(text, item.value, "{{"+item.key+"}}")
	}
	return text
}

func isIndexedRepresentative(key string) bool {
	return (strings.HasPrefix(key, "operator.representatives.") || strings.HasPrefix(key, "client.representatives."))
}

// replaceWholeNumber sustituye un entero solo cuando no forma parte de un número más largo.
func replaceWholeNumber(text, number, token string) string {
	pattern := regexp.MustCompile(`(^|[^0-9])` + regexp.QuoteMeta(number) + `($|[^0-9])`)
	for {
		next := pattern.ReplaceAllString(text, "${1}"+token+"${2}")
		if next == text {
			return text
		}
		text = next
	}
}
