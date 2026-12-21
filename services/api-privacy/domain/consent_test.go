package domain

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

func TestConsentJSONContract(t *testing.T) {
	subject := privacy.NewCorrelation().ID()
	grant := `{"subjectRef":"` + string(subject) + `","purpose":"OPTIONAL_PHOTO","policyVersion":2,"expectedVersion":0}`
	decoded, err := DecodeGrantConsent(strings.NewReader(grant))
	if err != nil || decoded != (GrantConsentInput{SubjectRef: subject, Purpose: privacy.OptionalPhoto, PolicyVersion: 2}) {
		t.Fatalf("valid grant: %v", err)
	}
	for name, body := range map[string]string{
		"missing version":   strings.Replace(grant, `,"expectedVersion":0`, "", 1),
		"null version":      strings.Replace(grant, `"expectedVersion":0`, `"expectedVersion":null`, 1),
		"duplicate version": strings.Replace(grant, `"expectedVersion":0`, `"expectedVersion":0,"\u0065xpectedVersion":0`, 1),
		"case alias":        strings.Replace(grant, "expectedVersion", "ExpectedVersion", 1),
		"unknown field":     strings.Replace(grant, `"expectedVersion":0`, `"expectedVersion":0,"active":true`, 1),
		"wrong enum":        strings.Replace(grant, "OPTIONAL_PHOTO", "PHOTO", 1),
		"zero policy":       strings.Replace(grant, `"policyVersion":2`, `"policyVersion":0`, 1),
		"fraction":          strings.Replace(grant, `"expectedVersion":0`, `"expectedVersion":0.0`, 1),
		"overflow":          strings.Replace(grant, `"expectedVersion":0`, `"expectedVersion":18446744073709551616`, 1),
		"negative":          strings.Replace(grant, `"expectedVersion":0`, `"expectedVersion":-1`, 1),
		"trailing value":    grant + ` {}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeGrantConsent(strings.NewReader(body))
			code, ok := err.(privacy.Code)
			if !ok {
				t.Fatalf("expected canonical error, got %v", err)
			}
			w := httptest.NewRecorder()
			if err := privacy.WriteError(w, privacy.NewCorrelation(), code, 0); err != nil {
				t.Fatal(err)
			}
			if w.Code != 400 || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), string(subject)) {
				t.Fatalf("invalid error contract: %d", w.Code)
			}
		})
	}
	if i, err := DecodeRevokeConsent(strings.NewReader(`{"expectedVersion":1}`)); err != nil || i.ExpectedVersion != 1 {
		t.Fatalf("valid revocation: %v", err)
	}
	for _, body := range []string{`{}`, `{"expectedVersion":0}`, `{"expectedVersion":null}`,
		`{"expectedVersion":1,"purpose":"OPTIONAL_PHOTO"}`, `{"expectedVersion":1,"expectedVersion":2}`} {
		if _, err := DecodeRevokeConsent(strings.NewReader(body)); err != privacy.Invalid {
			t.Fatalf("invalid revocation: %v", err)
		}
	}
	id := privacy.NewCorrelation().ID()
	view, err := ProjectConsent(id, privacy.Consent{Subject: subject, Actor: subject, Evidence: privacy.NewCorrelation().ID(),
		Purpose: privacy.OptionalPhoto, Version: 2, PolicyVersion: 1, AuthorityVersion: 1, OccurredAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(view)
	want := `{"id":"` + string(id) + `","purpose":"OPTIONAL_PHOTO","policyVersion":1,"version":2,"active":false,"updatedAt":"2026-01-02T03:04:05Z"}`
	if err != nil || string(raw) != want {
		t.Fatal("unexpected ConsentView JSON")
	}
}
