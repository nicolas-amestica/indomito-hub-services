package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/ackruntime"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/internal/requesthttp"
)

// ErrAckPostOccupied signals that an uncertain output must remain fenced.
var ErrAckPostOccupied = errors.New("acknowledgement output requires reconciliation")

// AckPostCapability represents an invocation's proven reservation.
type AckPostCapability struct{ state *ackSend }

type ackSend struct {
	store                           *DynamoDB
	invocation                      ackruntime.Invocation
	posting                         ackPosting
	raw                             string
	envelope                        []byte
	correlation                     privacy.Correlation
	control, reservation, authority item
	guards                          []types.TransactWriteItem
	resultGuard                     types.TransactWriteItem
	grantGuard                      *types.ConditionCheck
	grantUntil                      time.Time
	delivery                        privateDelivery
	budget                          time.Duration
	authorityFrom, authorityUntil   time.Time
	sessionFrom, sessionUntil       time.Time
	lastSample                      transitionTimeSample
	sendDeadline                    time.Time
	preparedDenial                  bool
	used                            atomic.Bool
}

var errAckWriteConflict = errors.New("acknowledgement transaction cancelled by contention")

const ackSendWriteAttempts = 3

type ackSendDecision struct {
	Posting             ackPosting
	Class, ResponseHash string
	Cause               privacy.Code
	Permit              bool
}

type ackReleasedControl struct {
	ackInitialControl
	Invocation privacy.Ref
}

type ackAccepted struct {
	Decision      ackSendDecision
	Release       ackReleasedControl
	TechnicalOnly bool
}

func ackAuthorityKey(pk string, id deliveryIdentity, delivery privateDelivery) item {
	if delivery.Decision == domain.Unverified {
		return key(pk, "NEUTRAL_AUTHORITY#"+string(id.DeliveryID))
	}
	return transitionAuthorityKey(domain.RequestSnapshot{Claimant: id.Recipient, Scope: privacy.Scope{Subject: delivery.Subject, Trip: delivery.Trip}})
}

func (r *deliveryGuardReader) nextAckControl(ctx context.Context, primary, row item, id deliveryIdentity) (uint64, error) {
	if initialAckControl(row, id) {
		return 1, nil
	}
	var released ackReleasedControl
	if !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &released) ||
		released.deliveryIdentity != id || released.State != "AVAILABLE" ||
		released.ControlNumber == 0 || released.ControlNumber == ^uint64(0) ||
		!ackruntime.ValidInvocationID(string(released.Invocation)) {
		return 0, privacy.Conflict
	}
	var receipt ackAccepted
	if err := r.read(ctx, key(text(primary, "PK"), "DELIVERY_ACK_ACCEPT#"+string(released.Invocation)), &receipt); err != nil {
		return 0, err
	}
	if receipt.Release != released ||
		receipt.Decision.Posting.deliveryIdentity != id || receipt.Decision.Posting.RuntimeInvocation != released.Invocation ||
		receipt.Decision.Posting.ControlNumber != released.ControlNumber {
		return 0, privacy.Conflict
	}
	return released.ControlNumber + 1, nil
}

// Envelope returns a copy of the prepared bytes.
func (c *AckPostCapability) Envelope() []byte {
	if c == nil || c.state == nil {
		return nil
	}
	return bytes.Clone(c.state.envelope)
}

// AckAuthorizedOutput contains the exact envelope and its private completion callbacks.
type AckAuthorizedOutput struct {
	Envelope   []byte
	Output     ackruntime.Output
	Finalize   func(context.Context, ackruntime.Acceptance) error
	Substitute func(context.Context, error) (AckAuthorizedOutput, error)
}

// Authorize consumes the reservation for the invocation received from /next.
func (c *AckPostCapability) Authorize(ctx context.Context, inv ackruntime.Invocation, hash [32]byte) (AckAuthorizedOutput, error) {
	if c == nil || c.state == nil {
		return AckAuthorizedOutput{}, privacy.Unavailable
	}
	s := c.state
	if inv != s.invocation || inv.ID() != string(s.posting.RuntimeInvocation) || hex.EncodeToString(hash[:]) != s.posting.ResponseHash ||
		!s.used.CompareAndSwap(false, true) {
		return AckAuthorizedOutput{}, privacy.Unavailable
	}
	output, decision, raw, err := s.authorize(ctx)
	if err != nil {
		return AckAuthorizedOutput{}, err
	}
	return s.authorizedOutput(inv, output, decision, raw), nil
}

func (s *ackSend) authorizedOutput(inv ackruntime.Invocation, output []byte, decision ackSendDecision, raw string) AckAuthorizedOutput {
	var guard func(context.Context) (time.Time, error)
	if decision.Class == "SUCCESS" {
		guard = s.transportDeadline
	}
	permit := inv.Output(sha256.Sum256(output), guard)
	var substitute func(context.Context, error) (AckAuthorizedOutput, error)
	if guard != nil {
		var substituted atomic.Bool
		substitute = func(ctx context.Context, failure error) (AckAuthorizedOutput, error) {
			var cause privacy.Code
			if !errors.As(permit.Rejection(failure), &cause) || !substituted.CompareAndSwap(false, true) {
				return AckAuthorizedOutput{}, privacy.Unavailable
			}
			body, replacement, sealed, err := s.substitute(ctx, cause, raw, true, s.slotChecks(raw))
			if err != nil {
				return AckAuthorizedOutput{}, err
			}
			return s.authorizedOutput(inv, body, replacement, sealed), nil
		}
	}
	var finalized atomic.Bool
	return AckAuthorizedOutput{Envelope: output, Output: permit, Substitute: substitute, Finalize: func(ctx context.Context, proof ackruntime.Acceptance) error {
		if !permit.Matches(proof) || ctx.Err() != nil ||
			!finalized.CompareAndSwap(false, true) {
			return privacy.Unavailable
		}
		return s.finalize(ctx, decision, raw)
	}}
}

func (s *ackSend) transportDeadline(ctx context.Context) (time.Time, error) {
	deadline, err := s.vigencyDeadline(ctx)
	if err != nil {
		return time.Time{}, err
	}
	deadline = minAckDeadline(deadline, s.sendDeadline)
	if !time.Now().Before(deadline) {
		return time.Time{}, privacy.Conflict
	}
	return deadline, nil
}

func (s *ackSend) authorize(ctx context.Context) ([]byte, ackSendDecision, string, error) {
	sessionKey := key("DELIVERY_SESSION", string(s.posting.Session))
	var sessionGuard, authorityGuard, grantGuard *types.ConditionCheck
	for _, action := range s.guards {
		check := action.ConditionCheck
		switch {
		case sameAckKey(check.Key, sessionKey):
			sessionGuard = check
		case sameAckKey(check.Key, s.authority):
			authorityGuard = check
		case s.grantGuard != nil && sameAckKey(check.Key, s.grantGuard.Key):
			grantGuard = check
		}
	}
	if sessionGuard == nil || authorityGuard == nil || (s.grantGuard != nil &&
		(grantGuard == nil || ackGrantSnapshot(grantGuard) != ackGrantSnapshot(s.grantGuard))) {
		return nil, ackSendDecision{}, "", privacy.Unavailable
	}
	var session ackPostSession
	if !decodeDeliveryPayload(text(sessionGuard.ExpressionAttributeValues, ":read"), maxDeliveryPayload, &session) {
		return nil, ackSendDecision{}, "", privacy.Unavailable
	}
	s.sessionFrom, s.sessionUntil = session.ValidFrom, session.ExpiresAt
	cause := s.vigency(ctx)
	if cause == "" && !s.preparedDenial {
		decision := ackSendDecision{s.posting, "SUCCESS", s.posting.ResponseHash, "", true}
		raw := ackJSON(decision)
		actions := make([]types.TransactWriteItem, 0, len(s.guards)+4)
		for _, action := range s.guards {
			check := action.ConditionCheck
			if check == sessionGuard || check == authorityGuard || check == grantGuard {
				action = types.TransactWriteItem{Update: &types.Update{
					TableName: check.TableName, Key: check.Key, ExpressionAttributeNames: check.ExpressionAttributeNames,
					ConditionExpression:       aws.String("#field = :read AND attribute_not_exists(ackSendSlot) AND attribute_not_exists(ackRevocation)"),
					ExpressionAttributeValues: item{":read": check.ExpressionAttributeValues[":read"], ":slot": stringValue(raw)},
					UpdateExpression:          aws.String("SET ackSendSlot = :slot"),
				}}
			}
			actions = append(actions, action)
		}
		for range ackSendWriteAttempts {
			err := s.grant(ctx, raw, actions)
			switch {
			case err == nil:
				cause = s.vigency(ctx)
				if cause == "" {
					return bytes.Clone(s.envelope), decision, raw, nil
				}
				return s.substitute(ctx, cause, raw, true, s.slotChecks(raw))
			case errors.Is(err, errAckPostCondition):
				return s.resolveDenial(ctx, sessionKey)
			case !errors.Is(err, errAckWriteConflict):
				return nil, ackSendDecision{}, "", err
			}
			headers := []*types.ConditionCheck{sessionGuard, authorityGuard}
			if s.grantGuard != nil {
				headers = append(headers, s.grantGuard)
			}
			unchanged, err := s.permitHeadersUnchanged(ctx, headers...)
			if err != nil {
				return nil, ackSendDecision{}, "", err
			}
			if !unchanged {
				return s.resolveDenial(ctx, sessionKey)
			}
		}
	}
	return s.resolveDenial(ctx, sessionKey)
}

// A cancelled permit has no writes to prove. Read the current shared headers
// before retrying, and let the next transaction fence any subsequent changes.
func (s *ackSend) permitHeadersUnchanged(ctx context.Context, guards ...*types.ConditionCheck) (bool, error) {
	for _, guard := range guards {
		row, err := s.store.get(ctx, guard.Key)
		if err != nil {
			return false, err
		}
		if text(row, "payload") != text(guard.ExpressionAttributeValues, ":read") ||
			row["ackSendSlot"] != nil || row["ackRevocation"] != nil {
			return false, nil
		}
	}
	return true, nil
}

func sameAckKey(a, b item) bool {
	return text(a, "PK") == text(b, "PK") && text(a, "SK") == text(b, "SK")
}

func (s *ackSend) vigency(ctx context.Context) privacy.Code {
	if _, err := s.vigencyDeadline(ctx); err != nil {
		return ackCode(err)
	}
	return ""
}

func (s *ackSend) vigencyDeadline(ctx context.Context) (time.Time, error) {
	sample, err := s.store.sampleTransitionTime(ctx)
	if err != nil {
		return time.Time{}, err
	}
	switch {
	case sample.earliest.Before(s.sessionFrom):
		return time.Time{}, privacy.Unauthorized
	case sample.earliest.Before(s.authorityFrom):
		return time.Time{}, privacy.NotFound
	case s.clockRegressed(sample):
		return time.Time{}, privacy.Unavailable
	}
	s.lastSample = sample
	deadline, err := ackPostDeadline(sample, s.sessionUntil, s.authorityUntil, s.budget)
	if err != nil {
		return time.Time{}, err
	}
	if s.grantGuard != nil {
		if _, err := sample.validUntil(s.grantUntil, privacy.Unauthorized); err != nil {
			return time.Time{}, err
		}
	}
	integration, ok := ctx.Deadline()
	if !ok || !time.Now().Before(integration.Add(-s.budget)) {
		return time.Time{}, privacy.Conflict
	}
	if s.grantGuard != nil {
		deadline, err = ackGrantDeadline(sample, deadline, s.grantUntil, s.budget)
		if err != nil {
			return time.Time{}, err
		}
	}
	return minAckDeadline(deadline, integration.Add(-s.budget)), nil
}

func (s *ackSend) clockRegressed(sample transitionTimeSample) bool {
	return sample.earliest.Before(s.lastSample.earliest) || sample.latest.Before(s.lastSample.latest)
}

func ackCode(err error) privacy.Code {
	var code privacy.Code
	if errors.As(err, &code) {
		return code
	}
	return privacy.Unavailable
}

func (s *ackSend) resolveDenial(ctx context.Context, sessionKey item) ([]byte, ackSendDecision, string, error) {
	for range ackSendWriteAttempts {
		body, decision, raw, err := s.denied(ctx, sessionKey)
		if !errors.Is(err, errAckPostCondition) && !errors.Is(err, errAckWriteConflict) {
			return body, decision, raw, err
		}
	}
	return nil, ackSendDecision{}, "", privacy.Unavailable
}

func (s *ackSend) denied(ctx context.Context, sessionKey item) ([]byte, ackSendDecision, string, error) {
	d := s.store
	if s.grantGuard != nil {
		unchanged, err := s.permitHeadersUnchanged(ctx, s.grantGuard)
		if err != nil {
			return nil, ackSendDecision{}, "", err
		}
		if !unchanged {
			return s.substitute(ctx, privacy.Unauthorized, s.raw, false, nil)
		}
	}
	row, err := d.get(ctx, sessionKey)
	if err != nil {
		return nil, ackSendDecision{}, "", privacy.Unavailable
	}
	sessionGuard := d.ackHeaderGuard(sessionKey, row)
	session, sample, cause := s.sessionDenial(ctx, row)
	if cause != "" {
		return s.substitute(ctx, cause, s.raw, false, []types.TransactWriteItem{sessionGuard})
	}
	auth, err := d.get(ctx, s.authority)
	if err != nil {
		return nil, ackSendDecision{}, "", privacy.Unavailable
	}
	until, authErr := s.authorityWindow(text(auth, "payload"), sample.earliest)
	switch {
	case authErr != nil:
		cause = ackCode(authErr)
	default:
		if deadline, err := ackPostDeadline(sample, session.ExpiresAt, until, s.budget); err != nil {
			cause = ackCode(err)
		} else if _, err := ackGrantDeadline(sample, deadline, s.grantUntil, s.budget); err != nil {
			cause = ackCode(err)
		} else if s.clockRegressed(sample) {
			cause = privacy.Unavailable
		} else {
			cause = privacy.Conflict
		}
	}
	return s.substitute(ctx, cause, s.raw, false, []types.TransactWriteItem{
		sessionGuard, d.ackHeaderGuard(s.authority, auth),
	})
}

func (s *ackSend) sessionDenial(ctx context.Context, row item) (ackPostSession, transitionTimeSample, privacy.Code) {
	var session ackPostSession
	if !decodeDeliveryPayload(text(row, "payload"), maxDeliveryPayload, &session) ||
		session.ID != s.posting.Session || session.Actor != s.posting.Recipient ||
		session.Channel != s.posting.Channel || session.Version == 0 || session.Revoked ||
		session.ValidFrom.IsZero() || !session.ExpiresAt.After(session.ValidFrom) {
		return session, transitionTimeSample{}, privacy.Unauthorized
	}
	sample, err := s.store.sampleTransitionTime(ctx)
	if err != nil {
		return session, sample, ackCode(err)
	}
	if _, err := sample.validUntil(session.ExpiresAt, privacy.TokenExpired); err != nil {
		return session, sample, ackCode(err)
	}
	if sample.earliest.Before(session.ValidFrom) {
		return session, sample, privacy.Unauthorized
	}
	if session.Permission != "ACK_DELIVERY" {
		return session, sample, privacy.Forbidden
	}
	identity := s.posting.deliveryIdentity
	if session.Binding.RequestID == identity.RequestID && session.Binding.Generation != identity.Generation {
		return session, sample, privacy.Unauthorized
	}
	if (s.delivery.Decision == domain.Unverified && session.Binding != identity) ||
		(s.delivery.Decision != domain.Unverified && session.Binding != (deliveryIdentity{})) {
		return session, sample, privacy.NotFound
	}
	return session, sample, ""
}

// Interpret the exact authority payload that the substitution will fence.
func (s *ackSend) authorityWindow(raw string, earliest time.Time) (time.Time, error) {
	if s.delivery.Decision == domain.Unverified {
		var record neutralDeliveryAuthority
		if !decodeDeliveryPayload(raw, maxDeliveryPayload, &record) ||
			record.deliveryIdentity != s.posting.deliveryIdentity || record.Channel != s.posting.Channel ||
			record.Version != s.delivery.AuthorityVersion || record.Revoked ||
			record.ValidFrom.IsZero() || !record.ExpiresAt.After(record.ValidFrom) ||
			(!earliest.IsZero() && earliest.Before(record.ValidFrom)) {
			return time.Time{}, privacy.NotFound
		}
		return record.ExpiresAt, nil
	}
	record, ok := decodeAuthority(raw)
	query := privacy.AuthorityQuery{Actor: s.posting.Recipient, Scope: privacy.Scope{
		Subject: s.delivery.Subject, Trip: s.delivery.Trip,
	}, Right: s.delivery.Right}
	if len(raw) > maxDeliveryPayload || !ok || record.Version != s.delivery.AuthorityVersion ||
		(!earliest.IsZero() && earliest.Before(record.ValidFrom)) ||
		!validOpaqueRef(record.Evidence) || privacy.Authorize(record.ValidFrom, query, record, nil) != nil {
		return time.Time{}, privacy.NotFound
	}
	return record.ExpiresAt, nil
}

func (s *ackSend) grant(ctx context.Context, raw string, actions []types.TransactWriteItem) error {
	deadline, err := s.vigencyDeadline(ctx)
	if err != nil {
		return errAckPostCondition
	}
	writeCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if writeCtx.Err() != nil {
		return errAckPostCondition
	}
	if err := s.commitDecisionWithProof(writeCtx, ctx, "PERMIT", s.raw, raw, actions); err != nil {
		return err
	}
	s.sendDeadline = deadline
	return nil
}

// Fence the exact header snapshot used to classify a blocked permit.
func (d *DynamoDB) ackHeaderGuard(primary, snapshot item) types.TransactWriteItem {
	check := d.ackSnapshotGuard(primary, snapshot["payload"]).ConditionCheck
	if check.ExpressionAttributeValues == nil {
		check.ExpressionAttributeValues = item{}
	}
	expression := aws.ToString(check.ConditionExpression)
	for _, field := range []string{"ackSendSlot", "ackRevocation"} {
		value := snapshot[field]
		if value == nil {
			expression += " AND attribute_not_exists(" + field + ")"
			continue
		}
		placeholder := ":" + field
		expression += " AND " + field + " = " + placeholder
		check.ExpressionAttributeValues[placeholder] = value
	}
	if len(check.ExpressionAttributeValues) == 0 {
		check.ExpressionAttributeValues = nil
	}
	check.ConditionExpression = aws.String(expression)
	return types.TransactWriteItem{ConditionCheck: check}
}

func (d *DynamoDB) ackSnapshotGuard(primary item, value types.AttributeValue) types.TransactWriteItem {
	if value != nil {
		return d.transitionGuard(primary, "payload", value)
	}
	return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
		TableName: d.table, Key: primary, ConditionExpression: aws.String("attribute_not_exists(#payload)"),
		ExpressionAttributeNames: map[string]string{"#payload": "payload"},
	}}
}

func (s *ackSend) sendHeaders() []item {
	headers := []item{key("DELIVERY_SESSION", string(s.posting.Session)), s.authority}
	if s.grantGuard != nil {
		headers = append(headers, s.grantGuard.Key)
	}
	return headers
}

func (s *ackSend) slotChecks(raw string) []types.TransactWriteItem {
	var checks []types.TransactWriteItem
	for _, primary := range s.sendHeaders() {
		checks = append(checks, s.store.transitionGuard(primary, "ackSendSlot", stringValue(raw)))
	}
	return checks
}

func (s *ackSend) substitute(ctx context.Context, cause privacy.Code, previous string, permit bool, guards []types.TransactWriteItem) ([]byte, ackSendDecision, string, error) {
	output, err := requesthttp.EncodeAckError(s.correlation, cause)
	if err != nil {
		return nil, ackSendDecision{}, "", privacy.Unavailable
	}
	decision := ackSendDecision{s.posting, "ERROR", ackPostHash(output), cause, permit}
	raw := ackJSON(decision)
	if err := s.commitDecision(ctx, "SUBSTITUTE", previous, raw, guards); err != nil {
		return nil, ackSendDecision{}, "", err
	}
	return output, decision, raw, nil
}

// All inputs are validated records with concrete JSON field types.
func ackJSON(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic("invalid acknowledgement record")
	}
	return string(raw)
}

func (s *ackSend) commitDecision(ctx context.Context, phase, previous, raw string, guards []types.TransactWriteItem) error {
	return s.commitDecisionWithProof(ctx, ctx, phase, previous, raw, guards)
}

func (s *ackSend) commitDecisionWithProof(writeCtx, proofCtx context.Context, phase, previous, raw string, guards []types.TransactWriteItem) error {
	d := s.store
	proof := key(text(s.control, "PK"), "DELIVERY_ACK_"+phase+"#"+string(s.posting.RuntimeInvocation))
	row := key(text(proof, "PK"), text(proof, "SK"))
	row["payload"] = stringValue(raw)
	actions := append(guards, s.resultGuard, d.transitionGuard(s.reservation, "payload", stringValue(s.raw)),
		d.ackControlUpdate(s.control, previous, raw), d.put(row))
	err := d.ackWrite(writeCtx, actions)
	if err == nil || errors.Is(err, errAckPostCondition) || errors.Is(err, errAckWriteConflict) {
		return err
	}
	if phase != "PERMIT" {
		return d.confirmAckPosting(proofCtx, s.control, proof, raw)
	}
	client, ok := d.client.(requestReadClient)
	if !ok {
		return privacy.Unavailable
	}
	keys := append([]item{s.control, proof}, s.sendHeaders()...)
	reads := make([]types.TransactGetItem, 0, len(keys))
	for _, primary := range keys {
		reads = append(reads, types.TransactGetItem{Get: &types.Get{TableName: d.table, Key: primary}})
	}
	out, err := client.TransactGetItems(proofCtx, &dynamodb.TransactGetItemsInput{TransactItems: reads})
	if err != nil || out == nil || len(out.Responses) != len(keys) ||
		text(out.Responses[0].Item, "payload") != raw || text(out.Responses[1].Item, "payload") != raw {
		return privacy.Unavailable
	}
	for _, response := range out.Responses[2:] {
		if text(response.Item, "ackSendSlot") != raw {
			return privacy.Unavailable
		}
	}
	return nil
}

func (d *DynamoDB) ackControlUpdate(primary item, previous, next string) types.TransactWriteItem {
	guard := d.transitionGuard(primary, "payload", stringValue(previous)).ConditionCheck
	guard.ExpressionAttributeValues[":output"] = stringValue(next)
	return types.TransactWriteItem{Update: &types.Update{
		TableName: guard.TableName, Key: primary, ConditionExpression: guard.ConditionExpression,
		ExpressionAttributeNames: guard.ExpressionAttributeNames, ExpressionAttributeValues: guard.ExpressionAttributeValues,
		UpdateExpression: aws.String("SET #field = :output"),
	}}
}

func (d *DynamoDB) ackWrite(ctx context.Context, actions []types.TransactWriteItem) error {
	_, err := d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: actions},
		func(options *dynamodb.Options) { options.Retryer = aws.NopRetryer{} })
	var cancelled *types.TransactionCanceledException
	if errors.As(err, &cancelled) {
		var conflict, condition bool
		for _, reason := range cancelled.CancellationReasons {
			switch aws.ToString(reason.Code) {
			case "ConditionalCheckFailed":
				condition = true
			case "TransactionConflict":
				conflict = true
			}
		}
		if condition {
			return errAckPostCondition
		}
		if conflict {
			return errAckWriteConflict
		}
	}
	return err
}

func (s *ackSend) finalize(ctx context.Context, decision ackSendDecision, raw string) error {
	d := s.store
	release := ackReleasedControl{ackInitialControl{s.posting.deliveryIdentity, "AVAILABLE", s.posting.ControlNumber}, s.posting.RuntimeInvocation}
	pk := text(s.control, "PK")
	activeKey := key(pk, "DELIVERY_ACTIVE")
	activeRow, err := d.get(ctx, activeKey)
	if err != nil {
		return privacy.Unavailable
	}
	var active activeDelivery
	if !decodeDeliveryPayload(text(activeRow, "payload"), maxDeliveryPayload, &active) ||
		active.deliveryIdentity != s.posting.deliveryIdentity || active.Status != "USABLE" {
		release.State = "RETIRED"
	}
	technicalOnly := decision.Class == "ERROR" || release.State == "RETIRED"
	actions := []types.TransactWriteItem{d.ackSnapshotGuard(activeKey, activeRow["payload"])}
	for _, primary := range s.sendHeaders() {
		header, err := d.get(ctx, primary)
		if err != nil {
			return privacy.Unavailable
		}
		if sameAckKey(primary, s.authority) {
			if _, err := s.authorityWindow(text(header, "payload"), time.Time{}); err != nil {
				technicalOnly = true
			}
		}
		if !decision.Permit {
			actions = append(actions, d.ackSnapshotGuard(primary, header["payload"]))
			continue
		}
		permit := ackJSON(ackSendDecision{s.posting, "SUCCESS", s.posting.ResponseHash, "", true})
		condition := "ackSendSlot = :slot AND #payload = :payload AND attribute_not_exists(ackRevocation)"
		update := "REMOVE ackSendSlot"
		values := item{":slot": stringValue(permit), ":payload": header["payload"]}
		if text(header, "ackRevocation") == "REVOCATION_REQUESTED" {
			condition = "ackSendSlot = :slot AND #payload = :payload AND ackRevocation = :pending"
			update = "SET ackRevocation = :revoked REMOVE ackSendSlot"
			values[":pending"], values[":revoked"] = stringValue("REVOCATION_REQUESTED"), stringValue("REVOKED")
			technicalOnly = true
		}
		if values[":payload"] == nil {
			return privacy.Unavailable
		}
		actions = append(actions, types.TransactWriteItem{Update: &types.Update{
			TableName: d.table, Key: primary, ConditionExpression: aws.String(condition),
			ExpressionAttributeNames:  map[string]string{"#payload": "payload"},
			ExpressionAttributeValues: values, UpdateExpression: aws.String(update),
		}})
	}
	proof := key(pk, "DELIVERY_ACK_ACCEPT#"+string(s.posting.RuntimeInvocation))
	row, err := d.ackPayloadAction(key(text(proof, "PK"), text(proof, "SK")), ackAccepted{decision, release, technicalOnly})
	if err != nil {
		return err
	}
	actions = append(actions, d.ackControlUpdate(s.control, raw, ackJSON(release)), row)
	if err := d.ackWrite(ctx, actions); err == nil {
		return nil
	}
	// Only the exact release transaction can insert the immutable acceptance.
	stored, err := d.get(ctx, proof)
	if err != nil || text(stored, "payload") != text(row.Put.Item, "payload") {
		return privacy.Unavailable
	}
	return nil
}
