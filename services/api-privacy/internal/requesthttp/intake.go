package requesthttp

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

const maxIntakeBodyBytes = 4 << 10

// NewIntakeHandler adapts POST requests to intake. The caller is responsible
// for routing and ingress controls such as rate limiting.
func NewIntakeHandler(intake *domain.Intake) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		correlation := privacy.NewCorrelation()
		contentTypes := r.Header.Values("Content-Type")
		mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if len(contentTypes) != 1 || err != nil || mediaType != "application/json" ||
			(params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
			_ = privacy.WriteError(w, correlation, privacy.UnsupportedMedia, 0)
			return
		}

		if r.ContentLength > maxIntakeBodyBytes {
			_ = privacy.WriteError(w, correlation, privacy.TooLarge, 0)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxIntakeBodyBytes))
		var sizeError *http.MaxBytesError
		switch {
		case errors.As(err, &sizeError):
			_ = privacy.WriteError(w, correlation, privacy.TooLarge, 0)
			return
		case err != nil || !utf8.Valid(body):
			_ = privacy.WriteError(w, correlation, privacy.Malformed, 0)
			return
		}

		keys := r.Header.Values("Idempotency-Key")
		input, err := domain.DecodeIntake(bytes.NewReader(body), keys)
		if err == nil {
			err = intake.Submit(r.Context(), input, keys[0], correlation)
		}
		if err != nil {
			var code privacy.Code
			if !errors.As(err, &code) {
				code = privacy.Internal
			}
			_ = privacy.WriteError(w, correlation, code, 0)
			return
		}
		_ = domain.WriteIntakeReceipt(w, correlation)
	})
}
