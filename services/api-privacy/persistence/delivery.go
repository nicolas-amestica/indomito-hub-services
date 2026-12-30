package persistence

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
)

// Delivery records are private canonical JSON payloads written by trusted
// service functions. The active link owns retirement and quarantine. The
// acknowledgement writer must be isolated from clients and operators by IAM,
// and the service writer must record confirmation only after the delivery CAS.
// These tags identify the protocol; they do not authenticate a DynamoDB writer.
const (
	deliveryAckIssuer    = "PRIVACY_DELIVERY_ACK"
	confirmedService     = "CONFIRMED"
	maxDeliveryParts     = 64
	maxDeliveryPayload   = 12 * 1024
	maxExportListPayload = 96 * 1024
	maxObjectVersionSize = 1024
	maxDeliveryPartBytes = 4 * 1024 * 1024
)

type deliveryResponse struct {
	RequestID, Recipient, Channel, Subject, Trip, Plan privacy.Ref
	Right                                              privacy.Right
	Decision                                           domain.Decision
	ResponseVersion, DecisionVersion, AuthorityVersion uint64
	Mode                                               string
}

type deliveryIdentity struct {
	RequestID, DeliveryID, Recipient privacy.Ref
	Generation, ResponseVersion      uint64
}

type privateDelivery struct {
	deliveryResponse
	DeliveryID, ExportID        privacy.Ref
	Generation, ManifestVersion uint64
	Ordinals                    []uint64
}

type activeDelivery struct {
	deliveryIdentity
	Status string
}

type deliveryAcknowledgementLink struct {
	deliveryIdentity
	EvidenceID privacy.Ref
}

type deliveryAcknowledgement struct {
	privateDelivery
	EvidenceID, AuthenticatedActor, AuthenticatedInvocation privacy.Ref
	Issuer, Status                                          string
	AcknowledgedAt                                          time.Time
	ServiceReceipts                                         []privacy.Ref
}

type deliveryAckAuthorization struct {
	deliveryIdentity
	InvocationID, EvidenceID, AuthenticatedActor, Channel privacy.Ref
	AuthorityVersion                                      uint64
	Issuer, Permission                                    string
	AuthenticatedAt                                       time.Time
}

type deliveryServiceReceipt struct {
	deliveryIdentity
	Channel, ExportID, ReceiptID privacy.Ref
	ObjectID                     privacy.Ref `json:",omitempty"`
	ObjectReceiptID              privacy.Ref `json:",omitempty"`
	deliveryObjectIntegrity
	AuthorityVersion, ManifestVersion, Ordinal uint64
	Status                                     string
	ConfirmedAt                                time.Time
}

type deliveryCertification struct {
	privateDelivery
	CoverageManifestVersion, CoverageRevision uint64
	Objects                                   []deliveryManifestObject
	Status                                    string
}

type deliveryManifestObject struct {
	Ordinal             uint64
	ObjectID, ReceiptID privacy.Ref
	deliveryObjectIntegrity
}

// The version is an opaque, immutable storage version identifier. Writers
// supply the exact byte length and lowercase hex digest of the verified object.
// Version identifiers must use printable ASCII without JSON or HTML escapes.
// This keeps 64 full-length versions within the 96 KiB record budget.
// Ordinal-zero service receipts omit these fields.
type deliveryObjectIntegrity struct {
	ObjectVersion string `json:",omitempty"`
	SizeBytes     uint64 `json:",omitempty"`
	SHA256        string `json:",omitempty"`
}

func (o deliveryObjectIntegrity) valid() bool {
	if o.ObjectVersion == "" || o.ObjectVersion == "null" || len(o.ObjectVersion) > maxObjectVersionSize ||
		o.SizeBytes == 0 || o.SizeBytes > maxDeliveryPartBytes || len(o.SHA256) != sha256.Size*2 {
		return false
	}
	for _, b := range []byte(o.ObjectVersion) {
		switch b {
		case '"', '\\', '<', '>', '&':
			return false
		}
		if b < 0x21 || b > 0x7e {
			return false
		}
	}
	for _, b := range []byte(o.SHA256) {
		if (b < '0' || b > '9') && (b < 'a' || b > 'f') {
			return false
		}
	}
	return true
}

type activeExportManifest struct {
	deliveryResponse
	DeliveryID, ExportID        privacy.Ref
	Generation, ManifestVersion uint64
	PartCount                   uint64
	Objects                     []deliveryManifestObject
	ValidFrom, ExpiresAt        time.Time
	Status                      string
}

func (m activeExportManifest) matches(delivery privateDelivery) bool {
	if m.deliveryResponse != delivery.deliveryResponse ||
		m.DeliveryID != delivery.DeliveryID || m.ExportID != delivery.ExportID ||
		m.Generation != delivery.Generation || m.ManifestVersion != delivery.ManifestVersion ||
		m.Status != "READY" || m.ValidFrom.IsZero() || !m.ValidFrom.Before(m.ExpiresAt) ||
		m.PartCount != uint64(len(m.Objects)) || len(m.Objects) != len(delivery.Ordinals) {
		return false
	}
	objects := make(map[privacy.Ref]bool, len(m.Objects))
	receipts := make(map[privacy.Ref]bool, len(m.Objects))
	for i, object := range m.Objects {
		if object.Ordinal != delivery.Ordinals[i] ||
			!validOpaqueRef(object.ObjectID) || !validOpaqueRef(object.ReceiptID) ||
			!object.valid() ||
			objects[object.ObjectID] || receipts[object.ReceiptID] {
			return false
		}
		objects[object.ObjectID], receipts[object.ReceiptID] = true, true
	}
	return true
}

type neutralDeliveryAuthority struct {
	deliveryIdentity
	Channel              privacy.Ref
	Version              uint64
	ValidFrom, ExpiresAt time.Time
	Revoked              bool
}

func (r deliveryResponse) matches(current domain.RequestSnapshot, decision privateDeliveryDecision) bool {
	if r.RequestID != decision.RequestID || r.Decision != decision.Decision || r.ResponseVersion != decision.ResponseVersion ||
		r.DecisionVersion != decision.Version || r.Mode != decision.Mode || r.Plan != decision.Plan ||
		r.Recipient != decision.Recipient || r.Channel != decision.Channel || r.Right != current.Right || r.AuthorityVersion == 0 {
		return false
	}
	if r.Decision == domain.Unverified {
		return r.Subject == "" && r.Trip == ""
	}
	return r.Subject == current.Scope.Subject && r.Trip == current.Scope.Trip &&
		validOpaqueRef(r.Subject) && validOpaqueRef(r.Trip)
}

func (r privateDelivery) matches(response deliveryResponse, identity deliveryIdentity) bool {
	if r.deliveryResponse != response || r.DeliveryID != identity.DeliveryID || r.Generation != identity.Generation ||
		r.Ordinals == nil || len(r.Ordinals) > maxDeliveryParts {
		return false
	}
	if r.Mode == "NONE" {
		return r.ExportID == "" && r.ManifestVersion == 0 && len(r.Ordinals) == 0
	}
	if !validOpaqueRef(r.ExportID) || r.ManifestVersion == 0 || len(r.Ordinals) == 0 ||
		(r.Mode == "SINGLE" && len(r.Ordinals) != 1) {
		return false
	}
	for i, ordinal := range r.Ordinals {
		if ordinal != uint64(i)+1 {
			return false
		}
	}
	return true
}

func (r privateDelivery) same(other privateDelivery) bool {
	return r.deliveryResponse == other.deliveryResponse && r.DeliveryID == other.DeliveryID &&
		r.Generation == other.Generation && r.ExportID == other.ExportID &&
		r.ManifestVersion == other.ManifestVersion && other.Ordinals != nil && slices.Equal(r.Ordinals, other.Ordinals)
}

type deliveryGuardReader struct {
	store  *DynamoDB
	guards []types.TransactWriteItem
}

// Canonical encoding rejects missing, duplicate, null and unknown fields,
// including alternate casing. Writers use json.Marshal with these schemas.
func (r *deliveryGuardReader) read(ctx context.Context, primary item, target any) error {
	row, err := r.store.get(ctx, primary)
	if err != nil {
		return err
	}
	payload := text(row, "payload")
	limit := maxDeliveryPayload
	switch target.(type) {
	case *activeExportManifest, *deliveryCertification:
		limit = maxExportListPayload
	}
	if !decodeDeliveryPayload(payload, limit, target) {
		return privacy.Conflict
	}
	r.guards = append(r.guards, r.store.transitionGuard(primary, "payload", row["payload"]))
	return nil
}

func decodeDeliveryPayload(payload string, limit int, target any) bool {
	if payload == "" || len(payload) > limit || json.Unmarshal([]byte(payload), target) != nil {
		return false
	}
	canonical, err := json.Marshal(target)
	return err == nil && string(canonical) == payload
}

func (r *deliveryGuardReader) authority(ctx context.Context, pk string, delivery privateDelivery, identity deliveryIdentity) (time.Time, time.Time, error) {
	if delivery.Decision == domain.Unverified {
		var record neutralDeliveryAuthority
		if err := r.read(ctx, key(pk, "NEUTRAL_AUTHORITY#"+string(identity.DeliveryID)), &record); err != nil {
			return time.Time{}, time.Time{}, err
		}
		if record.deliveryIdentity != identity || record.Channel != delivery.Channel ||
			record.Version != delivery.AuthorityVersion || record.Revoked {
			return time.Time{}, time.Time{}, privacy.Conflict
		}
		return record.ValidFrom, record.ExpiresAt, nil
	}
	scope := privacy.Scope{Subject: delivery.Subject, Trip: delivery.Trip}
	primary := transitionAuthorityKey(domain.RequestSnapshot{Claimant: delivery.Recipient, Scope: scope})
	row, err := r.store.get(ctx, primary)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	payload := text(row, "payload")
	if len(payload) > maxDeliveryPayload {
		return time.Time{}, time.Time{}, privacy.Conflict
	}
	record, ok := decodeAuthority(payload)
	query := privacy.AuthorityQuery{Actor: delivery.Recipient, Scope: scope, Right: delivery.Right}
	if !ok || record.Version != delivery.AuthorityVersion ||
		!validOpaqueRef(record.Evidence) || privacy.Authorize(record.ValidFrom, query, record, nil) != nil {
		return time.Time{}, time.Time{}, privacy.Conflict
	}
	r.guards = append(r.guards, r.store.transitionGuard(primary, "payload", row["payload"]))
	return record.ValidFrom, record.ExpiresAt, nil
}

// settledAckOutput fences the currently available generation and its durable release.
func (r *deliveryGuardReader) settledAckOutput(ctx context.Context, pk string, identity deliveryIdentity, delivery privateDelivery) error {
	authorityIndex := len(r.guards) - 1
	var release ackReleasedControl
	if err := r.read(ctx, ackPostControlKey(pk, identity), &release); err != nil {
		return privacy.Conflict
	}
	if release.deliveryIdentity != identity || release.State != "AVAILABLE" || release.ControlNumber == 0 ||
		!ackruntime.ValidInvocationID(string(release.Invocation)) {
		return privacy.Conflict
	}
	var receipt ackAccepted
	if err := r.read(ctx, key(pk, "DELIVERY_ACK_ACCEPT#"+string(release.Invocation)), &receipt); err != nil {
		return privacy.Conflict
	}
	decision := receipt.Decision
	posting := decision.Posting
	if receipt.Release != release || posting.deliveryIdentity != identity ||
		posting.RuntimeInvocation != release.Invocation || posting.ControlNumber != release.ControlNumber ||
		posting.Channel != delivery.Channel || posting.Operation != "ACK_DELIVERY" || posting.State != "POSTING" ||
		!validOpaqueRef(posting.Fence) || !validOpaqueRef(posting.Reservation) ||
		!validAckOutputHash(posting.ResponseHash) || !validAckOutputHash(decision.ResponseHash) {
		return privacy.Conflict
	}
	switch decision.Class {
	case "SUCCESS":
		if !decision.Permit || receipt.TechnicalOnly || decision.Cause != "" || decision.ResponseHash != posting.ResponseHash {
			return privacy.Conflict
		}
	case "ERROR":
		if !receipt.TechnicalOnly || decision.Cause == "" || decision.ResponseHash == posting.ResponseHash {
			return privacy.Conflict
		}
	default:
		return privacy.Conflict
	}

	// Revocation can update the header without changing the authority payload.
	authority := r.guards[authorityIndex].ConditionCheck
	row, err := r.store.get(ctx, authority.Key)
	if err != nil || text(row, "payload") != text(authority.ExpressionAttributeValues, ":read") ||
		row["ackRevocation"] != nil || row["ackSendSlot"] != nil {
		return privacy.Conflict
	}
	r.guards[authorityIndex] = r.store.ackHeaderGuard(authority.Key, row)
	return nil
}

func validAckOutputHash(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// closeDeliveryConditions checks private evidence and returns the exact row
// predicates for a future terminal CAS. The caller must also fence the case
// (including the decision binding), operator, coverage and output controls. The
// returned time window must be checked at the commit authorization boundary
// using a fresh trusted sample. These reads alone cannot authorize a write.
// The attachment branch guards at most 65 service rows plus twelve other rows. Only the
// manifest and certification may reach 96 KiB. The other rows are capped at
// 12 KiB, leaving room for coverage and terminal actions within DynamoDB's
// 100-action and 4 MiB limits. Object bytes never enter this transaction.
func (d *DynamoDB) closeDeliveryConditions(ctx context.Context, pk string, current domain.RequestSnapshot, caseRow item, coverage coverageRevision) (eligibleDelivery, error) {
	reader := deliveryGuardReader{store: d}
	var decision privateDeliveryDecision
	if err := reader.read(ctx, deliveryDecisionKey(pk), &decision); err != nil {
		return eligibleDelivery{}, err
	}
	if !decision.validFor(current) || !decision.matchesConfirmedBinding(caseRow) {
		return eligibleDelivery{}, privacy.Conflict
	}
	sourceStart := len(reader.guards)
	var response deliveryResponse
	if err := reader.read(ctx, key(pk, "DELIVERY_RESPONSE"), &response); err != nil {
		return eligibleDelivery{}, err
	}
	if !response.matches(current, decision) {
		return eligibleDelivery{}, privacy.Conflict
	}
	var active activeDelivery
	if err := reader.read(ctx, key(pk, "DELIVERY_ACTIVE"), &active); err != nil {
		return eligibleDelivery{}, err
	}
	sourceEnd := len(reader.guards)
	identity := active.deliveryIdentity
	if active.Status != "USABLE" || identity.RequestID != current.ID || identity.Recipient != response.Recipient ||
		identity.ResponseVersion != response.ResponseVersion || identity.Generation == 0 || !validOpaqueRef(identity.DeliveryID) {
		return eligibleDelivery{}, privacy.Conflict
	}
	suffix := string(identity.DeliveryID)
	var delivery privateDelivery
	if err := reader.read(ctx, key(pk, "DELIVERY#"+suffix), &delivery); err != nil {
		return eligibleDelivery{}, err
	}
	if !delivery.matches(response, identity) {
		return eligibleDelivery{}, privacy.Conflict
	}
	var manifest activeExportManifest
	if delivery.Mode != "NONE" {
		if err := reader.read(ctx, key(pk, "DELIVERY_EXPORT_MANIFEST#"+string(delivery.ExportID)), &manifest); err != nil {
			return eligibleDelivery{}, err
		}
		if !manifest.matches(delivery) {
			return eligibleDelivery{}, privacy.Conflict
		}
		var cert deliveryCertification
		if err := reader.read(ctx, key(pk, "DELIVERY_CERTIFICATION#"+suffix), &cert); err != nil {
			return eligibleDelivery{}, err
		}
		if cert.Status != "READY" || !delivery.same(cert.privateDelivery) ||
			cert.CoverageManifestVersion != coverage.ManifestVersion ||
			cert.CoverageRevision != coverage.Revision || !slices.Equal(cert.Objects, manifest.Objects) ||
			coverage.Revision == 0 || coverage.ManifestVersion == 0 || coverage.ResponseVersion != current.Version {
			return eligibleDelivery{}, privacy.Conflict
		}
	}
	var link deliveryAcknowledgementLink
	if err := reader.read(ctx, key(pk, "DELIVERY_ACK_LINK#"+suffix), &link); err != nil {
		return eligibleDelivery{}, err
	}
	if link.deliveryIdentity != identity || !validOpaqueRef(link.EvidenceID) {
		return eligibleDelivery{}, privacy.Conflict
	}
	var ack deliveryAcknowledgement
	if err := reader.read(ctx, key(pk, "DELIVERY_ACK#"+string(link.EvidenceID)), &ack); err != nil {
		return eligibleDelivery{}, err
	}
	if !delivery.same(ack.privateDelivery) || ack.EvidenceID != link.EvidenceID || ack.Issuer != deliveryAckIssuer ||
		ack.Status != "AUTHENTICATED" || ack.AuthenticatedActor != delivery.Recipient ||
		!validOpaqueRef(ack.AuthenticatedInvocation) || len(ack.ServiceReceipts) != len(delivery.Ordinals)+1 ||
		ack.AcknowledgedAt.IsZero() || current.UpdatedAt.IsZero() || ack.AcknowledgedAt.Before(current.UpdatedAt) {
		return eligibleDelivery{}, privacy.Conflict
	}
	var authorization deliveryAckAuthorization
	if err := reader.read(ctx, key(pk, "DELIVERY_ACK_AUTH#"+string(ack.AuthenticatedInvocation)), &authorization); err != nil {
		return eligibleDelivery{}, err
	}
	if authorization.deliveryIdentity != identity || authorization.InvocationID != ack.AuthenticatedInvocation ||
		authorization.EvidenceID != ack.EvidenceID || authorization.AuthenticatedActor != ack.AuthenticatedActor ||
		authorization.Channel != delivery.Channel || authorization.AuthorityVersion != delivery.AuthorityVersion ||
		authorization.Issuer != deliveryAckIssuer || authorization.Permission != "ACK_DELIVERY" ||
		authorization.AuthenticatedAt.Before(current.UpdatedAt) || authorization.AuthenticatedAt.After(ack.AcknowledgedAt) {
		return eligibleDelivery{}, privacy.Conflict
	}
	from, until, err := reader.authority(ctx, pk, delivery, identity)
	if err != nil {
		return eligibleDelivery{}, err
	}
	if decision.Decision != domain.Unverified {
		sourceEnd-- // Active delivery is part of the source only for neutral notices.
	}
	sources := deliveryGuardReader{guards: slices.Clone(reader.guards[sourceStart:sourceEnd])}
	sources.guards = append(sources.guards, reader.guards[len(reader.guards)-1])
	if decision.Evidence.Source != sources.decisionSource() {
		return eligibleDelivery{}, privacy.Conflict
	}
	if delivery.Mode == "NONE" {
		if err := reader.settledAckOutput(ctx, pk, identity, delivery); err != nil {
			return eligibleDelivery{}, err
		}
	}
	proof, err := reader.confirmation(ctx, pk, "DECISION", decision, current.UpdatedAt, from, until)
	if err != nil {
		return eligibleDelivery{}, err
	}
	binding, err := reader.confirmation(ctx, pk, "BINDING", decision, proof.Through, from, until)
	if err != nil {
		return eligibleDelivery{}, err
	}
	confirmedThrough := binding.Through
	if from.IsZero() || authorization.AuthenticatedAt.Before(from) || !ack.AcknowledgedAt.Before(until) {
		return eligibleDelivery{}, privacy.Conflict
	}
	if delivery.Mode != "NONE" {
		if authorization.AuthenticatedAt.Before(manifest.ValidFrom) || !ack.AcknowledgedAt.Before(manifest.ExpiresAt) {
			return eligibleDelivery{}, privacy.Conflict
		}
		if manifest.ValidFrom.After(from) {
			from = manifest.ValidFrom
		}
		if manifest.ExpiresAt.Before(until) {
			until = manifest.ExpiresAt
		}
	}
	if err := reader.serviceReceipts(ctx, pk, suffix, delivery, identity, ack, manifest.Objects, from, current.UpdatedAt); err != nil {
		return eligibleDelivery{}, err
	}
	sample, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return eligibleDelivery{}, err
	}
	if _, err := sample.validUntil(until, privacy.Conflict); err != nil {
		return eligibleDelivery{}, err
	}
	if sample.earliest.Before(ack.AcknowledgedAt) || sample.earliest.Before(confirmedThrough) {
		return eligibleDelivery{}, privacy.Conflict
	}
	return eligibleDelivery{guards: reader.guards, acknowledgedAt: ack.AcknowledgedAt, expiresAt: until}, nil
}

type eligibleDelivery struct {
	// Apply caseCondition to the CASE Update in the same transaction as guards.
	caseCondition             *types.ConditionCheck
	guards                    []types.TransactWriteItem
	acknowledgedAt, expiresAt time.Time
}

func (r *deliveryGuardReader) serviceReceipts(ctx context.Context, pk, suffix string, delivery privateDelivery, identity deliveryIdentity, ack deliveryAcknowledgement, objects []deliveryManifestObject, validFrom, respondedAt time.Time) error {
	seen := make(map[privacy.Ref]bool, len(ack.ServiceReceipts))
	// Ordinal zero represents the response itself, even for a delivery with attachments.
	for i, receiptID := range ack.ServiceReceipts {
		if !validOpaqueRef(receiptID) || seen[receiptID] {
			return privacy.Conflict
		}
		seen[receiptID] = true
		var receipt deliveryServiceReceipt
		if err := r.read(ctx, key(pk, "DELIVERY_SERVICE#"+suffix+"#"+strconv.Itoa(i)), &receipt); err != nil {
			return err
		}
		var object deliveryManifestObject
		if i > 0 {
			object = objects[i-1]
		}
		if receipt.deliveryIdentity != identity || receipt.Channel != delivery.Channel ||
			receipt.ExportID != delivery.ExportID || receipt.AuthorityVersion != delivery.AuthorityVersion ||
			receipt.ManifestVersion != delivery.ManifestVersion || receipt.Ordinal != uint64(i) ||
			receipt.ObjectID != object.ObjectID || receipt.ObjectReceiptID != object.ReceiptID ||
			receipt.deliveryObjectIntegrity != object.deliveryObjectIntegrity ||
			receipt.Status != confirmedService || receipt.ReceiptID != receiptID ||
			receipt.ConfirmedAt.Before(validFrom) || receipt.ConfirmedAt.Before(respondedAt) || receipt.ConfirmedAt.After(ack.AcknowledgedAt) {
			return privacy.Conflict
		}
	}
	return nil
}
