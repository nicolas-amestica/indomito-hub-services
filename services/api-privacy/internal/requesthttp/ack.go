package requesthttp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// AckAttempt identifica la sesión resuelta y el control ya adquirido por el servidor.
type AckAttempt struct {
	Session, Actor, Channel, Fence, Invocation privacy.Ref
	Generation                                 uint64
}

type AckCommand struct {
	DeliveryID      privacy.Ref `json:"deliveryId"`
	ResponseVersion uint64      `json:"responseVersion"`
	Ordinals        []uint64    `json:"ordinals"`
}

// ValidAckRef comprueba el formato canónico de las referencias del protocolo.
func ValidAckRef(ref privacy.Ref) bool {
	id, err := ulid.ParseStrict(string(ref))
	return err == nil && id != (ulid.ULID{}) && id.String() == string(ref)
}

// ValidAckKey comprueba la gramática de la clave opaca.
func ValidAckKey(key string) bool {
	return len(key) >= 16 && len(key) <= 128 && strings.IndexFunc(key, func(c rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_", c)
	}) == -1
}

type ackAttemptContextKey struct{}

// WithAckAttempt adjunta datos del ingreso privado, resueltos fuera de la petición.
func WithAckAttempt(ctx context.Context, attempt AckAttempt) context.Context {
	return context.WithValue(ctx, ackAttemptContextKey{}, attempt)
}

// NewAckPost sirve como adaptador interno. Devuelve nil al reservar POSTING y
// deja intacto el writer. El bootstrap debe gestionar el resultado del adaptador.
func NewAckPost(reserve func(context.Context, privacy.Ref, AckAttempt, string, AckCommand, privacy.Correlation) error) func(http.ResponseWriter, *http.Request) error {
	return ackPostHandler(func(ctx context.Context) ackPostPreparation {
		attempt, ok := ctx.Value(ackAttemptContextKey{}).(AckAttempt)
		if !ok {
			return nil
		}
		return func(request privacy.Ref, key string, cmd AckCommand, correlation privacy.Correlation) error {
			return reserve(ctx, request, attempt, key, cmd, correlation)
		}
	})
}

type ackPostPreparation func(privacy.Ref, string, AckCommand, privacy.Correlation) error

func ackPostHandler(resolve func(context.Context) ackPostPreparation) func(http.ResponseWriter, *http.Request) error {
	return func(w http.ResponseWriter, r *http.Request) error {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return nil
		}
		prepare := resolve(r.Context())
		if prepare == nil {
			return privacy.Unauthorized
		}
		keys := r.Header.Values("Idempotency-Key")
		request := privacy.Ref(r.PathValue("id"))
		if len(keys) != 1 || !ValidAckKey(keys[0]) {
			return privacy.Malformed
		}
		if !ValidAckRef(request) {
			return privacy.NotFound
		}
		body, code := readJSONBody(w, r)
		if code != "" {
			return code
		}
		cmd, err := decodeAckCommand(strings.NewReader(string(body)))
		if err != nil {
			return err
		}
		return prepare(request, keys[0], cmd, privacy.NewCorrelation())
	}
}

func decodeAckCommand(body io.Reader) (AckCommand, error) {
	var cmd AckCommand
	var ordinals []*uint64
	decoder := json.NewDecoder(body)
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return cmd, privacy.Malformed
	}
	seen := make(map[string]bool, 3)
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok || seen[name] {
			return cmd, privacy.Malformed
		}
		seen[name] = true
		var target any
		switch name {
		case "deliveryId":
			target = &cmd.DeliveryID
		case "responseVersion":
			target = &cmd.ResponseVersion
		case "ordinals":
			target = &ordinals
		default:
			return cmd, privacy.Malformed
		}
		if decoder.Decode(target) != nil {
			return cmd, privacy.Malformed
		}
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') {
		return cmd, privacy.Malformed
	}
	if _, err := decoder.Token(); err != io.EOF || !ValidAckRef(cmd.DeliveryID) || cmd.ResponseVersion == 0 || ordinals == nil {
		return cmd, privacy.Malformed
	}
	cmd.Ordinals = make([]uint64, 0, len(ordinals))
	for _, ordinal := range ordinals {
		if ordinal == nil {
			return cmd, privacy.Malformed
		}
		cmd.Ordinals = append(cmd.Ordinals, *ordinal)
	}
	return cmd, nil
}

type ackIngressContextKey struct{}

// AckIngress identifica una petición autenticada y autorizada por el ingreso privado.
// Invocation identifica la atestación persistida.
type AckIngress struct {
	Grant, Session, Actor, Channel, Invocation privacy.Ref
	GrantSnapshot                              string
	Generation                                 uint64
}

// WithAckIngress acredita la autorización previa del flujo desde el ingreso privado.
func WithAckIngress(ctx context.Context, ingress AckIngress) context.Context {
	return context.WithValue(ctx, ackIngressContextKey{}, ingress)
}

// NewPreparedAckPost ejecuta la preparación interna sin escribir el sobre al cliente.
func NewPreparedAckPost(prepare func(context.Context, privacy.Ref, AckIngress, string, AckCommand, privacy.Correlation) error) func(http.ResponseWriter, *http.Request) error {
	return ackPostHandler(func(ctx context.Context) ackPostPreparation {
		ingress, ok := ctx.Value(ackIngressContextKey{}).(AckIngress)
		if !ok || !ValidAckRef(ingress.Session) || !ValidAckRef(ingress.Actor) || !ValidAckRef(ingress.Invocation) {
			return nil
		}
		return func(request privacy.Ref, key string, cmd AckCommand, correlation privacy.Correlation) error {
			return prepare(ctx, request, ingress, key, cmd, correlation)
		}
	})
}

// EncodeAckCreated serializa la representación exacta del 201 interno.
func EncodeAckCreated(acknowledgedAt time.Time, correlation privacy.Correlation) ([]byte, error) {
	body, err := json.Marshal(struct {
		AcknowledgedAt time.Time `json:"acknowledgedAt"`
	}{acknowledgedAt})
	if err != nil {
		return nil, err
	}
	return encodeAckEnvelope(http.StatusCreated, map[string]string{
		"Cache-Control": "no-store", "Content-Type": "application/json", "X-Correlation-Id": string(correlation.ID()),
	}, string(body))
}

func encodeAckEnvelope(status int, headers map[string]string, body string) ([]byte, error) {
	return json.Marshal(struct {
		StatusCode int               `json:"statusCode"`
		Headers    map[string]string `json:"headers"`
		Body       string            `json:"body"`
	}{status, headers, body})
}

// EncodeAckError produces the canonical HTTP API v2 error envelope.
func EncodeAckError(correlation privacy.Correlation, code privacy.Code) ([]byte, error) {
	w := httptest.NewRecorder()
	if err := privacy.WriteError(w, correlation, code, 0); err != nil {
		return nil, err
	}
	headers := make(map[string]string, len(w.Header()))
	for name := range w.Header() {
		headers[name] = w.Header().Get(name)
	}
	return encodeAckEnvelope(w.Code, headers, w.Body.String())
}
