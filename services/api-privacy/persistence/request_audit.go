package persistence

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

const privacyOutboxPK = "OUTBOX#PRIVACY"

func requestAuditKey(id privacy.Ref, version uint64) item {
	return key("REQUEST#"+string(id), "AUDIT#"+strconv.FormatUint(version, 10))
}

func requestAuditRow(id privacy.Ref, version uint64, eventID privacy.Ref) item {
	row := requestAuditKey(id, version)
	row["eventRef"] = stringValue(string(eventID))
	return row
}

func validRequestAuditEvent(row item, id privacy.Ref, version uint64, eventID privacy.Ref) bool {
	var event struct {
		ID          privacy.Ref       `json:"eventId"`
		Schema      uint              `json:"schemaVersion"`
		Type        privacy.EventType `json:"type"`
		OccurredAt  time.Time         `json:"occurredAt"`
		Aggregate   privacy.Ref       `json:"aggregateRef"`
		Version     uint64            `json:"aggregateVersion"`
		Correlation privacy.Ref       `json:"correlationId"`
		Actor       privacy.Ref       `json:"actorRef,omitempty"`
		Domain      privacy.Domain    `json:"domain"`
		Outcome     privacy.Outcome   `json:"outcome"`
	}
	raw := text(row, "event")
	if !validOpaqueRef(id) || !validOpaqueRef(eventID) ||
		text(row, "PK") != privacyOutboxPK || text(row, "SK") != string(eventID) ||
		json.Unmarshal([]byte(raw), &event) != nil ||
		event.ID != eventID || event.Aggregate != id || event.Version != version ||
		event.Schema != 1 || event.Domain != privacy.DomainPrivacy || event.Outcome != privacy.Success ||
		event.OccurredAt.IsZero() || !validOpaqueRef(event.Correlation) {
		return false
	}
	// The outbox writer emits the v1 envelope in this exact form. Comparing
	// bytes rejects unknown and duplicate fields discarded by Unmarshal.
	canonical, err := json.Marshal(event)
	if err != nil || string(canonical) != raw {
		return false
	}
	if version == 1 {
		return event.Type == privacy.RequestReceived && event.Actor == ""
	}
	return event.Type == privacy.RequestTransitioned && validOpaqueRef(event.Actor)
}

// ReadRequestAuditRef resolves the audit event for one exact case version.
// Missing versions return NotFound. An invalid index or outbox row returns
// Unavailable. Callers must authorize access before invoking this internal read.
func (d *DynamoDB) ReadRequestAuditRef(ctx context.Context, id privacy.Ref, version uint64) (privacy.Ref, error) {
	if !validOpaqueRef(id) || version == 0 {
		return "", privacy.Invalid
	}
	primary := requestAuditKey(id, version)
	row, err := d.get(ctx, primary)
	if err != nil {
		return "", err
	}
	if len(row) == 0 {
		return "", privacy.NotFound
	}
	eventID := privacy.Ref(text(row, "eventRef"))
	if len(row) != 3 || text(row, "PK") != text(primary, "PK") ||
		text(row, "SK") != text(primary, "SK") || !validOpaqueRef(eventID) {
		return "", privacy.Unavailable
	}
	outbox, err := d.get(ctx, key(privacyOutboxPK, string(eventID)))
	if err != nil || !validRequestAuditEvent(outbox, id, version, eventID) {
		return "", privacy.Unavailable
	}
	return eventID, nil
}
