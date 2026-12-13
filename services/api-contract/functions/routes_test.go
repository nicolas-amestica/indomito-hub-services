package functions

import (
	"net/http"
	"testing"
)

func TestContractTemplateRoutes(t *testing.T) {
	tests := []struct {
		name      string
		route     Route
		method    string
		path      string
		localPath string
	}{
		{name: "crear", route: CreateTemplateRoute, method: http.MethodPost, path: "/plantillas-contrato", localPath: "/plantillas-contrato"},
		{name: "listar", route: ListTemplatesRoute, method: http.MethodGet, path: "/plantillas-contrato", localPath: "/plantillas-contrato"},
		{name: "obtener revisión", route: GetTemplateRoute, method: http.MethodGet, path: "/plantillas-contrato/{id-plantilla}/revisiones/{id-revision}", localPath: "/plantillas-contrato/:id-plantilla/revisiones/:id-revision"},
		{name: "actualizar", route: UpdateTemplateRoute, method: http.MethodPut, path: "/plantillas-contrato/{id-plantilla}", localPath: "/plantillas-contrato/:id-plantilla"},
		{name: "eliminar revisión", route: DeleteTemplateRoute, method: http.MethodDelete, path: "/plantillas-contrato/{id-plantilla}/revisiones/{id-revision}", localPath: "/plantillas-contrato/:id-plantilla/revisiones/:id-revision"},
		{name: "preview", route: PreviewTemplateRoute, method: http.MethodPost, path: "/plantillas-contrato/{id-plantilla}/revisiones/{id-revision}/preview", localPath: "/plantillas-contrato/:id-plantilla/revisiones/:id-revision/preview"},
		{name: "aprobar", route: ApproveTemplateRoute, method: http.MethodPost, path: "/plantillas-contrato/{id-plantilla}/revisiones/{id-revision}/aprobar", localPath: "/plantillas-contrato/:id-plantilla/revisiones/:id-revision/aprobar"},
		{name: "variables", route: TemplateVariablesRoute, method: http.MethodGet, path: "/plantillas-contrato:variables", localPath: "/plantillas-contrato:variables"},
		{name: "migrar", route: MigrateTemplatesRoute, method: http.MethodPost, path: "/plantillas-contrato:migrar", localPath: "/plantillas-contrato:migrar"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.route.Method != tt.method {
				t.Fatalf("método = %q, se esperaba %q", tt.route.Method, tt.method)
			}
			if tt.route.Path != tt.path {
				t.Fatalf("ruta = %q, se esperaba %q", tt.route.Path, tt.path)
			}
			if got := tt.route.LocalPath(); got != tt.localPath {
				t.Fatalf("ruta local = %q, se esperaba %q", got, tt.localPath)
			}
		})
	}
}
