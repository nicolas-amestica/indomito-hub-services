package domain

import (
	"encoding/json"
	"io"

	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// TransitionType identifica el comando solicitado.
type TransitionType string

const (
	BeginVerification TransitionType = "BEGIN_VERIFICATION"
	Verify            TransitionType = "VERIFY"
	Start             TransitionType = "START"
	DenyUnverified    TransitionType = "DENY_UNVERIFIED"
	Deny              TransitionType = "DENY"
	Resolve           TransitionType = "RESOLVE"
	Close             TransitionType = "CLOSE"
	UpdateResponse    TransitionType = "UPDATE_RESPONSE"
)

// TransitionInput contiene únicamente los campos del comando HTTP.
type TransitionInput struct {
	Type            TransitionType `json:"type"`
	ExpectedVersion uint64         `json:"expectedVersion"`
	EvidenceRef     privacy.Ref    `json:"evidenceRef,omitempty"`
}

// DecodeTransition lee un objeto JSON estricto desde un cuerpo acotado por el llamador.
func DecodeTransition(body io.Reader) (TransitionInput, error) {
	decoder := json.NewDecoder(body)
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return TransitionInput{}, privacy.Malformed
	}
	var input TransitionInput
	seen := make(map[string]bool, 3)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return TransitionInput{}, privacy.Malformed
		}
		name, ok := token.(string)
		if !ok || seen[name] {
			return TransitionInput{}, privacy.Invalid
		}
		seen[name] = true
		var field any
		switch name {
		case "type":
			field = &input.Type
		case "expectedVersion":
			field = &input.ExpectedVersion
		case "evidenceRef":
			field = &input.EvidenceRef
		default:
			return TransitionInput{}, privacy.Invalid
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return TransitionInput{}, privacy.Malformed
		}
		if string(raw) == "null" || json.Unmarshal(raw, field) != nil {
			return TransitionInput{}, privacy.Invalid
		}
	}
	if _, err := decoder.Token(); err != nil {
		return TransitionInput{}, privacy.Malformed
	}
	if _, err := decoder.Token(); err != io.EOF {
		return TransitionInput{}, privacy.Malformed
	}
	if (input.Type == Close && seen["evidenceRef"]) || !input.valid() {
		return TransitionInput{}, privacy.Invalid
	}
	return input, nil
}

func (input TransitionInput) valid() bool {
	if input.ExpectedVersion == 0 {
		return false
	}
	switch input.Type {
	case Close:
		return input.EvidenceRef == ""
	case BeginVerification, Verify, Start, DenyUnverified, Deny, Resolve, UpdateResponse:
		return validRef(input.EvidenceRef)
	default:
		return false
	}
}

func validRef(ref privacy.Ref) bool {
	id, err := ulid.ParseStrict(string(ref))
	return err == nil && id != (ulid.ULID{}) && id.String() == string(ref)
}
