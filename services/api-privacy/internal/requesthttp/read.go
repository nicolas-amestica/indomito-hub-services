package requesthttp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

type readSessionKey struct{}

// WithReadSession attaches a session already attested by the trusted authorizer.
func WithReadSession(ctx context.Context, session domain.ReadSession) context.Context {
	return context.WithValue(ctx, readSessionKey{}, session)
}

// NewReadHandler serves GET using PathValue("id") and an attested read session.
// The caller supplies the reader and is responsible for routing and attestation.
func NewReadHandler(read func(context.Context, privacy.Ref, domain.ReadSession) (domain.RequestView, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		correlation := privacy.NewCorrelation()
		ctx := r.Context()
		session, ok := ctx.Value(readSessionKey{}).(domain.ReadSession)
		if !ok {
			_ = privacy.WriteError(w, correlation, privacy.Unauthorized, 0)
			return
		}

		view, err := read(ctx, privacy.Ref(r.PathValue("id")), session)
		if err != nil {
			var code privacy.Code
			if !errors.As(err, &code) {
				code = privacy.Internal
			}
			_ = privacy.WriteError(w, correlation, code, 0)
			return
		}

		body, err := json.Marshal(view)
		if err != nil {
			_ = privacy.WriteError(w, correlation, privacy.Internal, 0)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Correlation-Id", string(correlation.ID()))
		_, _ = w.Write(body)
	})
}
