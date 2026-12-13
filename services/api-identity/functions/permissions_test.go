package functions

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

func TestEffectivePermissionsRequiresReadableParent(t *testing.T) {
	raw := []permissionView{
		{Module: domain.Module{Code: "PRG", Level: "LV1"}, Allowances: []string{}},
		{Module: domain.Module{Code: "PROGRAMS", Level: "LV2", ParentCode: "PRG"}, Allowances: []string{"c", "r", "u", "d"}},
		{Module: domain.Module{Code: "ADM", Level: "LV1"}, Allowances: []string{"r"}},
		{Module: domain.Module{Code: "IAM", Level: "LV2", ParentCode: "ADM"}, Allowances: []string{"r"}},
	}

	effective := effectivePermissions(raw)

	if len(effective) != 3 {
		t.Fatalf("se esperaban 3 permisos efectivos y se obtuvieron %d", len(effective))
	}
	for _, permission := range effective {
		if permission.Module.Code == "PROGRAMS" {
			t.Fatal("PROGRAMS no debe ser efectivo cuando PRG no tiene lectura")
		}
	}
}

func TestEffectivePermissionsKeepsChildWhenParentIsReadable(t *testing.T) {
	raw := []permissionView{
		{Module: domain.Module{Code: "PRG", Level: "LV1"}, Allowances: []string{"r"}},
		{Module: domain.Module{Code: "PROGRAMS", Level: "LV2", ParentCode: "PRG"}, Allowances: []string{"r"}},
	}

	if effective := effectivePermissions(raw); len(effective) != 2 {
		t.Fatalf("se esperaban 2 permisos efectivos y se obtuvieron %d", len(effective))
	}
}

func TestEffectivePermissionsRestrictsCommunicationsParentToRead(t *testing.T) {
	raw := []permissionView{
		{Module: domain.Module{Code: "COM", Level: "LV1"}, Allowances: []string{"c", "r", "u", "d"}},
		{Module: domain.Module{Code: "INBOX", Level: "LV2", ParentCode: "COM"}, Allowances: []string{"c", "r", "u", "d"}},
	}

	effective := effectivePermissions(raw)
	if len(effective) != 2 {
		t.Fatalf("se esperaban 2 permisos efectivos y se obtuvieron %d", len(effective))
	}
	if got := effective[0].Allowances; len(got) != 1 || got[0] != "r" {
		t.Fatalf("COM debe ser solo lectura y obtuvo %v", got)
	}
	if got := effective[1].Allowances; len(got) != 4 {
		t.Fatalf("INBOX debe conservar su CRUD y obtuvo %v", got)
	}
}

func TestSignTokenEmitsContractManagementAccess(t *testing.T) {
	permissions := []permissionView{{
		Module: domain.Module{
			Code:       "CONTRACT_MANAGEMENT",
			Level:      "LV2",
			ParentCode: "PROGRAMS",
			Endpoints:  []string{"/plantillas-contrato"},
		},
		Allowances: []string{"c", "r", "u", "d"},
	}}

	token := signToken(domain.User{ID: "user-1", Email: "adm@example.invalid", ProfileCode: "ADM"}, permissions, "test-secret")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT inválido: se esperaban 3 segmentos y se obtuvieron %d", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("no fue posible decodificar el JWT: %v", err)
	}
	var claims struct {
		Body struct {
			ProfileCode string `json:"profileCode"`
			Access      []struct {
				Endpoint   string `json:"endpoint"`
				Allowances string `json:"allowances"`
			} `json:"access"`
		} `json:"body"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatalf("no fue posible leer los claims: %v", err)
	}
	if claims.Body.ProfileCode != "ADM" {
		t.Fatalf("profileCode = %q, se esperaba ADM", claims.Body.ProfileCode)
	}
	if len(claims.Body.Access) != 1 || claims.Body.Access[0].Endpoint != "/plantillas-contrato" || claims.Body.Access[0].Allowances != "crud" {
		t.Fatalf("acceso contractual inesperado: %#v", claims.Body.Access)
	}
}
