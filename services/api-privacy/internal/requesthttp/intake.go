package requesthttp

import (
	"bytes"
	"errors"
	"net/http"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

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
		body, code := readJSONBody(w, r)
		if code != "" {
			_ = privacy.WriteError(w, correlation, code, 0)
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
