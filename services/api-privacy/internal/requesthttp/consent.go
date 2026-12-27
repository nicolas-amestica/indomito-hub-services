package requesthttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

type consentAttemptKey struct{}

type consentAttempt struct {
	session     domain.ReadSession
	operationID privacy.Ref
}

// WithConsentAttempt attaches the attested session and operation ID from
// trusted ingress. Ingress must reuse the same operation ID on retries.
func WithConsentAttempt(ctx context.Context, session domain.ReadSession, operationID privacy.Ref) context.Context {
	return context.WithValue(ctx, consentAttemptKey{}, consentAttempt{session: session, operationID: operationID})
}

// NewGrantConsentHandler serves internal POST grants. The caller supplies
// GrantConsent and is responsible for routing and attestation.
func NewGrantConsentHandler(grant func(context.Context, domain.ReadSession, privacy.Ref, domain.GrantConsentInput, privacy.Correlation) (domain.ConsentView, error)) http.Handler {
	return consentHandler(domain.DecodeGrantConsent, func(r *http.Request, attempt consentAttempt, input domain.GrantConsentInput, correlation privacy.Correlation) (domain.ConsentView, error) {
		return grant(r.Context(), attempt.session, attempt.operationID, input, correlation)
	})
}

// NewRevokeConsentHandler serves internal POST revocations using PathValue("id").
// The caller supplies RevokeConsent and is responsible for routing and attestation.
func NewRevokeConsentHandler(revoke func(context.Context, domain.ReadSession, privacy.Ref, privacy.Ref, domain.RevokeConsentInput, privacy.Correlation) (domain.ConsentView, error)) http.Handler {
	return consentHandler(domain.DecodeRevokeConsent, func(r *http.Request, attempt consentAttempt, input domain.RevokeConsentInput, correlation privacy.Correlation) (domain.ConsentView, error) {
		return revoke(r.Context(), attempt.session, attempt.operationID, privacy.Ref(r.PathValue("id")), input, correlation)
	})
}

func consentHandler[T any](decode func(io.Reader) (T, error), apply func(*http.Request, consentAttempt, T, privacy.Correlation) (domain.ConsentView, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		correlation := privacy.NewCorrelation()
		attempt, ok := r.Context().Value(consentAttemptKey{}).(consentAttempt)
		if !ok || attempt.operationID == "" || attempt.session.CheckIdentity() != nil {
			_ = privacy.WriteError(w, correlation, privacy.Unauthorized, 0)
			return
		}
		body, code := readJSONBody(w, r)
		if code != "" {
			_ = privacy.WriteError(w, correlation, code, 0)
			return
		}
		input, err := decode(bytes.NewReader(body))
		var view domain.ConsentView
		if err == nil {
			view, err = apply(r, attempt, input, correlation)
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
