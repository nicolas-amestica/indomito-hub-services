package functions

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"ind-hub-api-gox-sls-pri-gh/services/api-contract/domain"
)

// leafPaths enumera la ruta de cada campo escalar de un valor, entrando en structs y slices.
func leafPaths(value reflect.Value, path []int, prefix string, out *[]string, paths *[][]int) {
	switch value.Kind() {
	case reflect.Struct:
		for index := 0; index < value.NumField(); index++ {
			if value.Type().Field(index).IsExported() {
				leafPaths(value.Field(index), append(append([]int{}, path...), index), prefix+"."+value.Type().Field(index).Name, out, paths)
			}
		}
	case reflect.Slice:
		for index := 0; index < value.Len(); index++ {
			leafPaths(value.Index(index), append(append([]int{}, path...), index), fmt.Sprintf("%s[%d]", prefix, index), out, paths)
		}
	case reflect.Ptr:
		if !value.IsNil() {
			leafPaths(value.Elem(), path, prefix, out, paths)
		}
	case reflect.String, reflect.Int, reflect.Int64, reflect.Float64, reflect.Bool, reflect.Map:
		*out = append(*out, prefix)
		*paths = append(*paths, path)
	}
}

func fieldAt(root reflect.Value, path []int) reflect.Value {
	current := root
	for _, step := range path {
		for current.Kind() == reflect.Ptr {
			current = current.Elem()
		}
		if current.Kind() == reflect.Slice {
			current = current.Index(step)
		} else {
			current = current.Field(step)
		}
	}
	return current
}

func cloneContent(t *testing.T, c domain.Content) domain.Content {
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var out domain.Content
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Cambia cada campo del contrato, uno por uno, y exige que la plantilla sembrada siga produciendo
// el mismo texto que el código vigente. Un campo que influya en el texto sin tener variable falla aquí.
func TestSeededTemplateFollowsEveryContractField(t *testing.T) {
	// Campos que no afectan a las cláusulas o que cambian de variante a propósito.
	skip := map[string]string{
		".PaymentMode": "la semilla se genera por modalidad",
		".Payments.Conditions.RefundPolicyVersion": "la semilla fija la política vigente (v2)",
	}
	for _, mode := range []domain.PaymentMode{domain.PaymentModeIndividual, domain.PaymentModeGroup} {
		clauses, preamble := seedTemplate(mode)
		base := realisticContent(mode)
		base.PaymentPortal = &domain.PaymentPortal{URL: "https://pagos.example.cl", ContractID: "01CONTRATO", TripCode: "GIRA-123"}
		base.Payments.DiscountPercentage = 7.5
		base.Plan = domain.Plan{Name: "Plan", ServicesIncluded: []domain.Service{{Description: "Transporte"}}}
		base.Passengers = []domain.Passenger{{Names: "Ana", LastNames: "Perez", DNI: "12345678-5", BirthDate: "2010-01-01", Nationality: "Chile", Sex: "FEMALE"}}

		var names []string
		var paths [][]int
		leafPaths(reflect.ValueOf(base), nil, "", &names, &paths)
		if len(names) < 40 {
			t.Fatalf("se esperaban más campos, hay %d", len(names))
		}
		for index, name := range names {
			if reason, ok := skip[name]; ok {
				t.Logf("omitido %s: %s", name, reason)
				continue
			}
			t.Run(string(mode)+name, func(t *testing.T) {
				mutated := cloneContent(t, base)
				field := fieldAt(reflect.ValueOf(&mutated).Elem(), paths[index])
				switch field.Kind() {
				case reflect.String:
					switch {
					case len(field.String()) >= 20 && field.String()[4] == '-' && field.String()[10] == 'T':
						field.SetString("2031-05-07T00:00:00Z")
					case field.String() == "" || name == ".Payments.Installments.StartMonth":
						if name == ".Payments.Installments.StartMonth" {
							field.SetString("09")
						} else {
							field.SetString("Valor alterado")
						}
					default:
						field.SetString(field.String() + " alterado")
					}
				case reflect.Int, reflect.Int64:
					field.SetInt(field.Int() + 3)
				case reflect.Float64:
					field.SetFloat(field.Float() + 2.5)
				case reflect.Bool:
					field.SetBool(!field.Bool())
				default:
					return
				}
				gotPreamble, err := renderTemplateClause(preamble, mutated)
				if err != nil {
					t.Fatal(err)
				}
				if want := buildGeneral(mutated); gotPreamble != want {
					t.Fatalf("la comparecencia no sigue al campo %s\n got: %s\nwant: %s", name, gotPreamble, want)
				}
				legacy := buildClauses(mutated)
				for position, stored := range clauses {
					got, err := renderTemplateClause(stored.Content, mutated)
					if err != nil {
						t.Fatalf("cláusula %d: %v", stored.Order, err)
					}
					if got != legacy[position].text {
						t.Fatalf("la cláusula %d no sigue al campo %s\n got: %s\nwant: %s", stored.Order, name, got, legacy[position].text)
					}
				}
			})
		}
	}
}
