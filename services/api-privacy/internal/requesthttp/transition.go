package requesthttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

type transitionAttemptKey struct{}

type transitionAttempt struct {
	operator    privacy.Ref
	operationID privacy.Ref
}

// WithTransitionAttempt attaches an attested operator and an operation ID
// issued by trusted ingress. The caller must reuse the ID on retries and
// must derive neither value from untrusted request data.
func WithTransitionAttempt(ctx context.Context, operator, operationID privacy.Ref) context.Context {
	return context.WithValue(ctx, transitionAttemptKey{}, transitionAttempt{operator: operator, operationID: operationID})
}

// NewTransitionHandler serves internal POST commands using PathValue("id").
// The caller supplies ApplyTransition and is responsible for routing and attestation.
func NewTransitionHandler(apply func(context.Context, privacy.Ref, privacy.Ref, privacy.Ref, domain.TransitionInput, privacy.Correlation) (domain.RequestView, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		correlation := privacy.NewCorrelation()
		ctx := r.Context()
		attempt, ok := ctx.Value(transitionAttemptKey{}).(transitionAttempt)
		if !ok || attempt.operator == "" || attempt.operationID == "" {
			_ = privacy.WriteError(w, correlation, privacy.Unauthorized, 0)
			return
		}

		body, code := readJSONBody(w, r)
		if code != "" {
			_ = privacy.WriteError(w, correlation, code, 0)
			return
		}
		input, err := domain.DecodeTransition(bytes.NewReader(body))
		var view domain.RequestView
		if err == nil {
			view, err = apply(ctx, privacy.Ref(r.PathValue("id")), attempt.operator, attempt.operationID, input, correlation)
		}
		if err != nil {
			if !errors.As(err, &code) {
				code = privacy.Internal
			}
			_ = privacy.WriteError(w, correlation, code, 0)
			return
		}

		response, err := json.Marshal(view)
		if err != nil {
			_ = privacy.WriteError(w, correlation, privacy.Internal, 0)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Correlation-Id", string(correlation.ID()))
		_, _ = w.Write(response)
	})
}
