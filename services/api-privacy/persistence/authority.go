package persistence

import (
	"encoding/json"
	"io"
	"slices"
	"strings"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// Authority writers must serialize Rights and Purposes as arrays, using []
// when a list is empty. Each array must contain distinct, recognized values.
func decodeAuthority(payload string) (privacy.AuthorityRecord, bool) {
	var record privacy.AuthorityRecord
	var scope json.RawMessage
	var rights []*privacy.Right
	var purposes []*privacy.Purpose
	if !decodeAuthorityObject(payload, map[string]any{
		"Actor": &record.Actor, "Scope": &scope, "Kind": &record.Kind,
		"Version": &record.Version, "Evidence": &record.Evidence,
		"ValidFrom": &record.ValidFrom, "ExpiresAt": &record.ExpiresAt,
		"Revoked": &record.Revoked, "Ambiguous": &record.Ambiguous,
		"Rights": &rights, "Purposes": &purposes,
	}) || !decodeAuthorityObject(string(scope), map[string]any{
		"Subject": &record.Scope.Subject, "Trip": &record.Scope.Trip,
	}) {
		return privacy.AuthorityRecord{}, false
	}
	for _, right := range rights {
		if right == nil || !right.Valid() || slices.Contains(record.Rights, *right) {
			return privacy.AuthorityRecord{}, false
		}
		record.Rights = append(record.Rights, *right)
	}
	for _, purpose := range purposes {
		if purpose == nil || !purpose.Valid() || slices.Contains(record.Purposes, *purpose) {
			return privacy.AuthorityRecord{}, false
		}
		record.Purposes = append(record.Purposes, *purpose)
	}
	return record, true
}

// The field map is consumed so each canonical key must occur exactly once.
func decodeAuthorityObject(payload string, fields map[string]any) bool {
	decoder := json.NewDecoder(strings.NewReader(payload))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		target, expected := fields[name]
		if err != nil || !ok || !expected {
			return false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil || string(value) == "null" {
			return false
		}
		if err := json.Unmarshal(value, target); err != nil {
			return false
		}
		delete(fields, name)
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') || len(fields) != 0 {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}
