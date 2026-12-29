package requesthttp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

func TestAckPostHTTP(t *testing.T) {
	request, delivery := privacy.NewCorrelation().ID(), privacy.NewCorrelation().ID()
	attempt := AckAttempt{Actor: privacy.NewCorrelation().ID()}
	valid := `{"deliveryId":"` + string(delivery) + `","responseVersion":7,"ordinals":[]}`
	const key = "opaque-ack-key-001"
	for _, tc := range []struct {
		name, method, body, contentType string
		keys                            []string
		attested                        bool
		code                            privacy.Code
	}{
		{"valid", "POST", valid, "application/json", []string{key}, true, ""},
		{"method", "GET", valid, "application/json", []string{key}, true, ""},
		{"no attestation", "POST", valid, "application/json", []string{key}, false, privacy.Unauthorized},
		{"no key", "POST", valid, "application/json", nil, true, privacy.Malformed},
		{"duplicated key", "POST", valid, "application/json", []string{key, key}, true, privacy.Malformed},
		{"invalid key", "POST", valid, "application/json", []string{key + "="}, true, privacy.Malformed},
		{"media type", "POST", valid, "text/plain", []string{key}, true, privacy.UnsupportedMedia},
		{"large", "POST", strings.Repeat(" ", maxJSONBodyBytes+1), "application/json", []string{key}, true, privacy.TooLarge},
		{"missing array", "POST", strings.Replace(valid, `,"ordinals":[]`, "", 1), "application/json", []string{key}, true, privacy.Malformed},
		{"null array", "POST", strings.Replace(valid, "[]", "null", 1), "application/json", []string{key}, true, privacy.Malformed},
		{"null ordinal", "POST", strings.Replace(valid, "[]", "[null]", 1), "application/json", []string{key}, true, privacy.Malformed},
		{"duplicates", "POST", strings.Replace(valid, "[]", `[],"ordinals":[]`, 1), "application/json", []string{key}, true, privacy.Malformed},
		{"case insensitive field", "POST", strings.Replace(valid, "ordinals", "Ordinals", 1), "application/json", []string{key}, true, privacy.Malformed},
		{"claims", "POST", strings.Replace(valid, "[]", `[],"actor":"external"`, 1), "application/json", []string{key}, true, privacy.Malformed},
		{"trailing JSON", "POST", valid + "{}", "application/json", []string{key}, true, privacy.Malformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			post := NewAckPost(func(_ context.Context, id privacy.Ref, a AckAttempt, k string, c AckCommand, correlation privacy.Correlation) error {
				calls++
				if id != request || a != attempt || k != key || c.DeliveryID != delivery || c.ResponseVersion != 7 ||
					c.Ordinals == nil || len(c.Ordinals) != 0 || !ValidAckRef(correlation.ID()) {
					t.Fatal("comando interno inesperado")
				}
				return nil
			})
			r := httptest.NewRequest(tc.method, "/", strings.NewReader(tc.body))
			r.SetPathValue("id", string(request))
			r.Header.Set("Content-Type", tc.contentType)
			r.Header["Idempotency-Key"] = tc.keys
			if tc.attested {
				r = r.WithContext(WithAckAttempt(r.Context(), attempt))
			}
			w := httptest.NewRecorder()
			w.Code = 0
			err := post(w, r)
			switch {
			case tc.method != http.MethodPost:
				if err != nil || calls != 0 || w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
					t.Fatal("denegación de método incorrecta")
				}
			case tc.code != "":
				if !errors.Is(err, tc.code) || calls != 0 || w.Code != 0 {
					t.Fatalf("denegación incorrecta: %v", err)
				}
			default:
				if err != nil || calls != 1 || w.Code != 0 || w.Body.Len() != 0 {
					t.Fatal("la reserva interna escribió una respuesta")
				}
			}
		})
	}
}
