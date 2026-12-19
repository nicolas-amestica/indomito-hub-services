// Package privacy contiene reglas de dominio para los flujos de privacidad.
package privacy

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/oklog/ulid/v2"
)

// Ref identifica un registro opaco asignado por el servidor.
type Ref string

func (r Ref) valid() bool {
	id, err := ulid.ParseStrict(string(r))
	return err == nil && id != (ulid.ULID{}) && id.String() == string(r)
}

// Code identifica un error de privacidad sin datos de entrada ni causas externas.
type Code string

const (
	Invalid          Code = "VALIDATION_ERROR"
	Malformed        Code = "INVALID_REQUEST_FORMAT"
	Unauthorized     Code = "UNAUTHORIZED"
	TokenExpired     Code = "TOKEN_EXPIRED"
	Forbidden        Code = "FORBIDDEN"
	NotFound         Code = "RESOURCE_NOT_FOUND"
	Conflict         Code = "CONFLICT"
	Internal         Code = "INTERNAL_ERROR"
	TooLarge         Code = "PAYLOAD_TOO_LARGE"
	UnsupportedMedia Code = "UNSUPPORTED_MEDIA_TYPE"
	RateLimited      Code = "RATE_LIMITED"
	Unavailable      Code = "DEPENDENCY_UNAVAILABLE"
	UpstreamError    Code = "UPSTREAM_SERVICE_ERROR"
	UpstreamTimeout  Code = "UPSTREAM_TIMEOUT"
)

var errorCatalog = map[Code]struct {
	status  int
	message string
}{
	Invalid:          {400, "Datos inválidos"},
	Malformed:        {400, "Formato de solicitud inválido"},
	Unauthorized:     {401, "Autenticación requerida"},
	TokenExpired:     {401, "Credencial vencida"},
	Forbidden:        {403, "Acceso denegado"},
	NotFound:         {404, "Recurso no encontrado"},
	Conflict:         {409, "Conflicto con el estado actual"},
	Internal:         {500, "Error interno"},
	TooLarge:         {413, "Solicitud demasiado grande"},
	UnsupportedMedia: {415, "Tipo de contenido no admitido"},
	RateLimited:      {429, "Límite de solicitudes alcanzado"},
	Unavailable:      {503, "Dependencia no disponible"},
	UpstreamError:    {502, "Error del servicio externo"},
	UpstreamTimeout:  {502, "Tiempo de espera del servicio externo agotado"},
}

func (c Code) safe() Code {
	if _, ok := errorCatalog[c]; ok {
		return c
	}
	return Internal
}

func (c Code) Error() string   { return string(c.safe()) }
func (c Code) HTTPStatus() int { return errorCatalog[c.safe()].status }

// Correlation es un identificador generado localmente en el borde confiable.
type Correlation struct{ id Ref }

// NewCorrelation genera una correlación independiente de las cabeceras del cliente.
func NewCorrelation() Correlation { return Correlation{id: Ref(ulid.Make().String())} }
func (c Correlation) ID() Ref     { return c.id }

// WriteError escribe el sobre canónico. Para 429 usa un segundo como mínimo
// cuando el llamador carece de una estimación de reintento. Debe llamarse
// antes de enviar las cabeceras de la respuesta.
func WriteError(w http.ResponseWriter, correlation Correlation, code Code, retryAfterSeconds int) error {
	if !correlation.id.valid() {
		return Invalid
	}
	code = code.safe()
	entry := errorCatalog[code]
	headers := w.Header()
	clear(headers)
	headers.Set("Content-Type", "application/json")
	headers.Set("Cache-Control", "no-store")
	headers.Set("X-Correlation-Id", string(correlation.id))
	if code == RateLimited || (code == Unavailable && retryAfterSeconds > 0) {
		headers.Set("Retry-After", strconv.Itoa(max(1, retryAfterSeconds)))
	}
	w.WriteHeader(entry.status)
	return json.NewEncoder(w).Encode(struct {
		Code    Code     `json:"code"`
		Message string   `json:"message"`
		Details struct{} `json:"details"`
		TraceID Ref      `json:"traceId"`
	}{Code: code, Message: entry.message, TraceID: correlation.id})
}
