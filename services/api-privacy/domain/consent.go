package domain

import (
	"encoding/json"
	"io"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// GrantConsentInput is the JSON body of a consent grant.
type GrantConsentInput struct {
	SubjectRef      privacy.Ref     `json:"subjectRef"`
	Purpose         privacy.Purpose `json:"purpose"`
	PolicyVersion   uint64          `json:"policyVersion"`
	ExpectedVersion uint64          `json:"expectedVersion"`
}

// Validate checks the grant independently of persistence.
func (i GrantConsentInput) Validate() error {
	if !validRef(i.SubjectRef) || !i.Purpose.Valid() || i.PolicyVersion == 0 {
		return privacy.Invalid
	}
	return nil
}

// RevokeConsentInput is the JSON body of a consent revocation.
type RevokeConsentInput struct {
	ExpectedVersion uint64 `json:"expectedVersion"`
}

// DecodeGrantConsent decodes strict JSON from a caller-bounded body.
func DecodeGrantConsent(body io.Reader) (GrantConsentInput, error) {
	var i GrantConsentInput
	if err := decodeConsent(body, map[string]any{"subjectRef": &i.SubjectRef, "purpose": &i.Purpose,
		"policyVersion": &i.PolicyVersion, "expectedVersion": &i.ExpectedVersion}); err != nil {
		return GrantConsentInput{}, err
	}
	if err := i.Validate(); err != nil {
		return GrantConsentInput{}, err
	}
	return i, nil
}

// DecodeRevokeConsent decodes strict JSON from a caller-bounded body.
func DecodeRevokeConsent(body io.Reader) (RevokeConsentInput, error) {
	var i RevokeConsentInput
	if err := decodeConsent(body, map[string]any{"expectedVersion": &i.ExpectedVersion}); err != nil {
		return RevokeConsentInput{}, err
	}
	if i.ExpectedVersion == 0 {
		return RevokeConsentInput{}, privacy.Invalid
	}
	return i, nil
}

func decodeConsent(body io.Reader, fields map[string]any) error {
	dec := json.NewDecoder(body)
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return privacy.Malformed
	}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return privacy.Malformed
		}
		name, ok := token.(string)
		if !ok || fields[name] == nil {
			return privacy.Invalid
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return privacy.Malformed
		}
		if string(raw) == "null" || json.Unmarshal(raw, fields[name]) != nil {
			return privacy.Invalid
		}
		delete(fields, name)
	}
	if _, err := dec.Token(); err != nil {
		return privacy.Malformed
	}
	if _, err := dec.Token(); err != io.EOF {
		return privacy.Malformed
	}
	if len(fields) != 0 {
		return privacy.Invalid
	}
	return nil
}

// ConsentView is the public projection of a consent version.
type ConsentView struct {
	ID            privacy.Ref     `json:"id"`
	Purpose       privacy.Purpose `json:"purpose"`
	PolicyVersion uint64          `json:"policyVersion"`
	Version       uint64          `json:"version"`
	Active        bool            `json:"active"`
	UpdatedAt     time.Time       `json:"updatedAt"`
}

// ProjectConsent validates the evidence before exposing its minimal view.
func ProjectConsent(id privacy.Ref, c privacy.Consent) (ConsentView, error) {
	if !validRef(id) || !validRef(c.Subject) || !validRef(c.Actor) || !validRef(c.Evidence) ||
		!c.Purpose.Valid() || c.Version == 0 || c.PolicyVersion == 0 || c.AuthorityVersion == 0 ||
		c.OccurredAt.IsZero() || c.OccurredAt.Location() != time.UTC {
		return ConsentView{}, privacy.Unavailable
	}
	return ConsentView{ID: id, Purpose: c.Purpose, PolicyVersion: c.PolicyVersion, Version: c.Version,
		Active: c.Granted, UpdatedAt: c.OccurredAt}, nil
}
