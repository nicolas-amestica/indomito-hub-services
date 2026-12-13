package functions

import (
	"strings"
	"testing"

	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"
)

func realisticContent(mode domain.PaymentMode) domain.Content {
	return domain.Content{
		PaymentMode:           mode,
		Representatives:       []domain.Person{{Name: "María Soto", DNI: "12345678-5"}, {Name: "Pedro Rojas", DNI: "9876543-3"}},
		ClientRepresentatives: []domain.Person{{Name: "Ana Pérez", DNI: "11222333-4"}},
		Institution:           domain.Institution{Name: "Colegio San Agustín", Address: "Av. Siempre Viva 742, Santiago", Course: "4° Medio B"},
		Trip: domain.Trip{
			City: "Santiago", ContractDate: "2027-03-15T00:00:00Z", Destination: "Bariloche, Argentina",
			DepartureDate: "2027-09-10T00:00:00Z", ReturnDate: "2027-09-19T00:00:00Z", Days: 10, Nights: 9, DeparturePoint: "Terminal Los Héroes",
		},
		Payments: domain.Payments{
			TotalPassengers: 42, FreePassengers: 3, PricePerPerson: 1250000, TotalGroup: 52500000, DownPayment: 4200000, GroupBalance: 48300000,
			DaysBeforePayment: 45, MaxExchangeRate: 980,
			Installments: domain.Installments{Quantity: 11, GroupInstallmentValue: 4390909, IndividualInstallmentValue: 104546, StartMonth: "04", StartYear: 2027, StartDay: 5},
			Conditions: domain.Conditions{
				RefundPolicyVersion: 2, DepositPercentageWithFlight: 30, DepositPercentageWithoutFlight: 20, SpecialProgramDeposit: 150000,
				DaysBeforeFlightBalance: 60, DaysBeforeTerrestrialBalance: 30, CancellationPenaltyPercentage: 25, CancellationNoticeDays: 15, ComplaintDeadlineDays: 10,
			},
			BankAccount: domain.BankAccount{HolderDNI: "76123456-7"},
		},
	}
}

// El texto sembrado debe reproducir exactamente el que generan buildGeneral y buildClauses hoy.
func TestSeededTemplateReproducesCurrentContractText(t *testing.T) {
	variants := map[string]func(domain.Content) domain.Content{
		"base": func(c domain.Content) domain.Content { return c },
		"fechas por definir": func(c domain.Content) domain.Content {
			c.Trip.DepartureDate, c.Trip.ReturnDate = "", ""
			return c
		},
		"con descuento": func(c domain.Content) domain.Content { c.Payments.DiscountPercentage = 7.5; return c },
		"sin dia de vencimiento": func(c domain.Content) domain.Content {
			c.Payments.Installments.StartDay, c.Payments.Installments.StartYear = 0, 0
			return c
		},
		"con portal": func(c domain.Content) domain.Content {
			c.PaymentPortal = &domain.PaymentPortal{URL: "https://pagos.example.cl", ContractID: "01CONTRATO", TripCode: "GIRA-123"}
			return c
		},
		"sin representantes": func(c domain.Content) domain.Content { c.Representatives, c.ClientRepresentatives = nil, nil; return c },
	}
	for _, mode := range []domain.PaymentMode{domain.PaymentModeIndividual, domain.PaymentModeGroup} {
		clauses, preamble := seedTemplate(mode)
		for name, variant := range variants {
			t.Run(string(mode)+"/"+name, func(t *testing.T) {
				content := variant(realisticContent(mode))
				gotPreamble, err := renderTemplateClause(preamble, content)
				if err != nil {
					t.Fatal(err)
				}
				if want := buildGeneral(content); gotPreamble != want {
					t.Fatalf("comparecencia distinta\n got: %s\nwant: %s", gotPreamble, want)
				}
				legacy := buildClauses(content)
				if len(clauses) != len(legacy) {
					t.Fatalf("cláusulas = %d, se esperaban %d", len(clauses), len(legacy))
				}
				for index, stored := range clauses {
					got, err := renderTemplateClause(stored.Content, content)
					if err != nil {
						t.Fatalf("cláusula %d: %v", stored.Order, err)
					}
					if got != legacy[index].text || stored.Title != legacy[index].title {
						t.Fatalf("cláusula %d distinta\n got: %s\nwant: %s", stored.Order, got, legacy[index].text)
					}
				}
			})
		}
	}
}

// La semilla no puede conservar datos centinela ni marcadores de datos faltantes.
func TestSeededTemplateHasNoFrozenData(t *testing.T) {
	forbidden := []string{"ZZ", ":::", "7771", "7772", "7773", "4741", "4742", "4743", "4744", "4343", "7654321", "6543211", "7311", "2917", "9876543", "8765432", "1234567", "2098", "2099"}
	for _, mode := range []domain.PaymentMode{domain.PaymentModeIndividual, domain.PaymentModeGroup} {
		clauses, preamble := seedTemplate(mode)
		texts := []string{preamble}
		for _, clause := range clauses {
			texts = append(texts, clause.Content)
		}
		for index, text := range texts {
			for _, marker := range forbidden {
				if strings.Contains(text, marker) {
					t.Fatalf("%s texto %d conserva %q: %s", mode, index, marker, text)
				}
			}
		}
	}
}

func TestSeededTemplateUsesRepresentativeAndInstitutionVariables(t *testing.T) {
	clauses, preamble := seedTemplate(domain.PaymentModeIndividual)
	for _, expected := range []string{"{{operator.rut}}", "{{operator.representatives}}", "{{client.representatives}}", "{{institution.name}}", "{{institution.course}}", "{{trip.city}}", "{{trip.contractDate}}"} {
		if !strings.Contains(preamble, expected) {
			t.Fatalf("la comparecencia no usa %s: %s", expected, preamble)
		}
	}
	if !strings.Contains(clauses[0].Content, "{{trip.destination}}") || !strings.Contains(clauses[0].Content, "{{institution.address}}") {
		t.Fatalf("PRIMERO no usa variables: %s", clauses[0].Content)
	}
}

func TestIndexedRepresentativeVariables(t *testing.T) {
	content := realisticContent(domain.PaymentModeIndividual)
	got, err := renderTemplateClause("{{operator.representatives.1.name}} / {{operator.representatives.2.dni}} / {{client.representatives.3.name}}", content)
	if err != nil {
		t.Fatal(err)
	}
	if want := "MARÍA SOTO / 9.876.543-3 / :::SIN INFORMACIÓN:::"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestEmptyNoticeVariableConsumesPrecedingSpace(t *testing.T) {
	content := realisticContent(domain.PaymentModeIndividual)
	got, err := renderTemplateClause("Uno. {{payments.discountNotice}} Dos.", content)
	if err != nil {
		t.Fatal(err)
	}
	if got != "Uno. Dos." {
		t.Fatalf("got %q", got)
	}
}
