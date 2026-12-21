package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

type consentCommand struct {
	Grant bool
	Input domain.GrantConsentInput
	ID    privacy.Ref
}

type consentEvidence struct {
	Command     consentCommand
	ID, EventID privacy.Ref
	Record      privacy.Consent
}

func decodeConsentRecord(payload string, record *privacy.Consent) bool {
	return decodeExactObject(payload, map[string]any{
		"Subject": &record.Subject, "Purpose": &record.Purpose, "Version": &record.Version,
		"PolicyVersion": &record.PolicyVersion, "AuthorityVersion": &record.AuthorityVersion,
		"Granted": &record.Granted, "Actor": &record.Actor, "Evidence": &record.Evidence,
		"OccurredAt": &record.OccurredAt,
	})
}

func decodeConsentEvidence(payload string, evidence *consentEvidence) bool {
	var command, record, input json.RawMessage
	return decodeExactObject(payload, map[string]any{
		"Command": &command, "ID": &evidence.ID, "EventID": &evidence.EventID, "Record": &record,
	}) && decodeExactObject(string(command), map[string]any{
		"Grant": &evidence.Command.Grant, "Input": &input, "ID": &evidence.Command.ID,
	}) && decodeExactObject(string(input), map[string]any{
		"subjectRef": &evidence.Command.Input.SubjectRef, "purpose": &evidence.Command.Input.Purpose,
		"policyVersion": &evidence.Command.Input.PolicyVersion, "expectedVersion": &evidence.Command.Input.ExpectedVersion,
	}) && decodeConsentRecord(string(record), &evidence.Record)
}

func consentHeadKey(subject privacy.Ref, purpose privacy.Purpose) item {
	return key("CONSENT_SUBJECT#"+string(subject), string(purpose))
}

func consentLocatorKey(id privacy.Ref) item { return key("CONSENT#"+string(id), "LOCATOR") }

// GrantConsent records consent for the exact approved policy. The caller supplies
// a stable internal operation ID after HTTP admission. Trusted writers maintain
// READ_SESSION (actor, kind, version, expiresAt), CONSENT_SCOPE under the subject
// partition (trip), AUTHORITY (strict payload), and CONSENT_POLICY by purpose
// (approvedVersion). The scope resolves one authoritative trip per subject.
func (d *DynamoDB) GrantConsent(ctx context.Context, session domain.ReadSession, operationID privacy.Ref, input domain.GrantConsentInput, correlation privacy.Correlation) (domain.ConsentView, error) {
	return d.changeConsent(ctx, session, operationID, consentCommand{Grant: true, Input: input}, correlation)
}

// RevokeConsent uses the immutable locator and the policy of the active head.
func (d *DynamoDB) RevokeConsent(ctx context.Context, session domain.ReadSession, operationID, id privacy.Ref, input domain.RevokeConsentInput, correlation privacy.Correlation) (domain.ConsentView, error) {
	return d.changeConsent(ctx, session, operationID, consentCommand{ID: id, Input: domain.GrantConsentInput{ExpectedVersion: input.ExpectedVersion}}, correlation)
}

type consentState struct {
	id              privacy.Ref
	query           privacy.AuthorityQuery
	authority       privacy.AuthorityRecord
	sample          transitionTimeSample
	sessionExpiry   time.Time
	head, operation item
	current         privacy.Consent
	replay          domain.ConsentView
	guards          []types.TransactWriteItem
}

func (d *DynamoDB) changeConsent(ctx context.Context, session domain.ReadSession, operationID privacy.Ref, command consentCommand, correlation privacy.Correlation) (domain.ConsentView, error) {
	state, err := d.readConsent(ctx, session, operationID, command)
	if err != nil || state.replay.Version != 0 {
		return state.replay, err
	}
	policy := command.Input.PolicyVersion
	if !command.Grant {
		if !state.current.Granted {
			return domain.ConsentView{}, privacy.Conflict
		}
		policy = state.current.PolicyVersion
	}
	next, err := privacy.ChangeConsent(state.sample.earliest, state.query, state.authority, nil,
		state.current, command.Input.ExpectedVersion, policy, command.Grant, operationID)
	if err != nil {
		return domain.ConsentView{}, err
	}
	view, err := d.commitConsent(ctx, state, command, next, correlation)
	if err == nil {
		return view, nil
	}
	recovered, readErr := d.readConsent(ctx, session, operationID, command)
	if readErr != nil {
		return domain.ConsentView{}, readErr
	}
	if recovered.replay.Version != 0 {
		return recovered.replay, nil
	}
	if recovered.current.Version != command.Input.ExpectedVersion {
		return domain.ConsentView{}, privacy.Conflict
	}
	return domain.ConsentView{}, err
}

func (d *DynamoDB) readConsent(ctx context.Context, session domain.ReadSession, operationID privacy.Ref, command consentCommand) (consentState, error) {
	var state consentState
	if err := session.CheckIdentity(); err != nil {
		return state, err
	}
	sessionKey := key("READ_SESSION#"+string(session.ID), "CURRENT")
	rows, sample, err := d.consentSnapshot(ctx, sessionKey)
	if err != nil {
		return state, err
	}
	if err := checkConsentSession(rows[0], session, sample); err != nil {
		return state, err
	}
	if !validOpaqueRef(operationID) {
		return state, privacy.Invalid
	}
	subject, purpose := command.Input.SubjectRef, command.Input.Purpose
	targetKey := key("CONSENT_POLICY", string(purpose))
	if command.Grant {
		if err := command.Input.Validate(); err != nil {
			return state, err
		}
	} else {
		if !validOpaqueRef(command.ID) {
			return state, privacy.NotFound
		}
		if command.Input.ExpectedVersion == 0 {
			return state, privacy.Invalid
		}
		targetKey = consentLocatorKey(command.ID)
		locator, err := d.get(ctx, targetKey)
		if err != nil {
			return state, err
		}
		subject, purpose = privacy.Ref(text(locator, "subject")), privacy.Purpose(text(locator, "purpose"))
		if !validOpaqueRef(subject) || !purpose.Valid() {
			return state, privacy.NotFound
		}
	}
	headKey := consentHeadKey(subject, purpose)
	scopeKey := key(text(headKey, "PK"), "CONSENT_SCOPE")
	scope, err := d.get(ctx, scopeKey)
	if err != nil {
		return state, err
	}
	trip := privacy.Ref(text(scope, "trip"))
	if !validOpaqueRef(trip) {
		return state, privacy.NotFound
	}
	state.query = privacy.AuthorityQuery{Actor: session.Actor, Scope: privacy.Scope{Subject: subject, Trip: trip}, Purpose: purpose}
	authorityKey := transitionAuthorityKey(domain.RequestSnapshot{Claimant: session.Actor, Scope: state.query.Scope})
	state.operation = key("CONSENT_OPERATION#"+string(operationID), "EVIDENCE")
	rows, state.sample, err = d.consentSnapshot(ctx, sessionKey, scopeKey, authorityKey, headKey, targetKey, state.operation)
	if err != nil {
		return state, err
	}
	if err := checkConsentSession(rows[0], session, state.sample); err != nil {
		return state, err
	}
	state.sessionExpiry = readTime(rows[0], "expiresAt")
	authority, ok := decodeAuthority(text(rows[2], "payload"))
	if !ok || text(rows[1], "trip") != string(trip) {
		return state, privacy.NotFound
	}
	state.authority = authority
	if _, err := state.sample.validUntil(state.authority.ExpiresAt, privacy.NotFound); err != nil {
		return state, err
	}
	if err := privacy.Authorize(state.sample.earliest, state.query, state.authority, nil); err != nil {
		return state, err
	}
	if !command.Grant && (text(rows[4], "subject") != string(subject) || text(rows[4], "purpose") != string(purpose)) {
		return state, privacy.NotFound
	}
	state.head = rows[3]
	if len(state.head) != 0 {
		state.id = privacy.Ref(text(state.head, "id"))
		if !decodeConsentRecord(text(state.head, "payload"), &state.current) ||
			state.current.Subject != subject || state.current.Purpose != purpose {
			return state, privacy.Unavailable
		}
		if _, err := domain.ProjectConsent(state.id, state.current); err != nil {
			return state, err
		}
	}
	if !command.Grant && state.id != command.ID {
		return state, privacy.NotFound
	}
	if len(rows[5]) != 0 {
		var evidence consentEvidence
		if !decodeConsentEvidence(text(rows[5], "payload"), &evidence) {
			return state, privacy.Unavailable
		}
		if evidence.Command != command || evidence.ID != state.id || !validOpaqueRef(evidence.EventID) ||
			evidence.Record.Actor != session.Actor || evidence.Record.Subject != subject ||
			evidence.Record.Purpose != purpose || evidence.Record.Evidence != operationID ||
			evidence.Record.Version != command.Input.ExpectedVersion+1 ||
			evidence.Record.Version > state.current.Version || evidence.Record.Granted != command.Grant ||
			(command.Grant && evidence.Record.PolicyVersion != command.Input.PolicyVersion) {
			return state, privacy.Conflict
		}
		if evidence.Record.Version == state.current.Version && evidence.Record != state.current {
			return state, privacy.Unavailable
		}
		// ChangeConsent preserves chronological and policy order across versions.
		if evidence.Record.OccurredAt.After(state.current.OccurredAt) ||
			evidence.Record.PolicyVersion > state.current.PolicyVersion ||
			state.current.OccurredAt.After(state.sample.latest) {
			return state, privacy.Unavailable
		}
		state.replay, err = domain.ProjectConsent(evidence.ID, evidence.Record)
		return state, err
	}
	if command.Grant && unsigned(rows[4], "approvedVersion") != command.Input.PolicyVersion {
		return state, privacy.Conflict
	}
	state.guards = []types.TransactWriteItem{
		{ConditionCheck: d.consentGuard(sessionKey, rows[0], "actor", "kind", "version", "expiresAt")},
		d.transitionGuard(scopeKey, "trip", rows[1]["trip"]),
		d.transitionGuard(authorityKey, "payload", rows[2]["payload"]),
	}
	if command.Grant {
		state.guards = append(state.guards, d.transitionGuard(targetKey, "approvedVersion", rows[4]["approvedVersion"]))
	} else {
		state.guards = append(state.guards, types.TransactWriteItem{ConditionCheck: d.consentGuard(targetKey, rows[4], "subject", "purpose")})
	}
	return state, nil
}

func checkConsentSession(row item, session domain.ReadSession, sample transitionTimeSample) error {
	if unsigned(row, "version") != session.Version || text(row, "actor") != string(session.Actor) {
		return privacy.Unauthorized
	}
	if _, err := sample.validUntil(readTime(row, "expiresAt"), privacy.Unauthorized); err != nil {
		return err
	}
	if session.Kind != domain.ReadIndividual || text(row, "kind") != string(session.Kind) {
		return privacy.Forbidden
	}
	return nil
}

func (d *DynamoDB) consentSnapshot(ctx context.Context, keys ...item) ([]item, transitionTimeSample, error) {
	var sample transitionTimeSample
	client, ok := d.client.(requestReadClient)
	if !ok {
		return nil, sample, privacy.Unavailable
	}
	sample, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return nil, sample, err
	}
	gets := make([]types.TransactGetItem, len(keys))
	for i, primary := range keys {
		gets[i].Get = &types.Get{TableName: d.table, Key: primary}
	}
	output, err := client.TransactGetItems(ctx, &dynamodb.TransactGetItemsInput{TransactItems: gets})
	if err != nil || ctx.Err() != nil || output == nil || len(output.Responses) != len(keys) ||
		sample.latest.Add(time.Since(sample.started)).Sub(sample.earliest) > maxTransitionTimeUncertainty {
		return nil, sample, privacy.Unavailable
	}
	rows := make([]item, len(keys))
	for i, response := range output.Responses {
		rows[i] = response.Item
	}
	return rows, sample, nil
}

func (d *DynamoDB) consentGuard(primary, row item, fields ...string) *types.ConditionCheck {
	names, values := make(map[string]string, len(fields)), make(item, len(fields))
	clauses := make([]string, 0, len(fields))
	for _, field := range fields {
		clauses = append(clauses, "#"+field+" = :"+field)
		names["#"+field], values[":"+field] = field, row[field]
	}
	return &types.ConditionCheck{TableName: d.table, Key: primary, ConditionExpression: aws.String(strings.Join(clauses, " AND ")),
		ExpressionAttributeNames: names, ExpressionAttributeValues: values}
}

func (d *DynamoDB) commitConsent(ctx context.Context, state consentState, command consentCommand, next privacy.Consent, correlation privacy.Correlation) (domain.ConsentView, error) {
	id := state.id
	if id == "" {
		id = privacy.Ref(ulid.Make().String())
	}
	view, err := domain.ProjectConsent(id, next)
	if err != nil {
		return domain.ConsentView{}, err
	}
	token := privacy.Ref(ulid.Make().String())
	kind := privacy.ConsentRevoked
	if next.Granted {
		kind = privacy.ConsentGranted
	}
	event, err := privacy.NewEvent(token, id, next.Actor, correlation, next.Version, kind, privacy.DomainPrivacy, privacy.Success, next.OccurredAt)
	if err != nil {
		return domain.ConsentView{}, err
	}
	headKey := consentHeadKey(next.Subject, next.Purpose)
	head := consentHeadKey(next.Subject, next.Purpose)
	head["id"] = stringValue(string(id))
	outbox := key("OUTBOX#PRIVACY", string(token))
	for _, entry := range []struct {
		row   item
		field string
		value any
	}{
		{head, "payload", next},
		{state.operation, "payload", consentEvidence{Command: command, ID: id, EventID: token, Record: next}},
		{outbox, "event", event},
	} {
		encoded, err := json.Marshal(entry.value)
		if err != nil {
			return domain.ConsentView{}, privacy.Internal
		}
		entry.row[entry.field] = stringValue(string(encoded))
	}
	guard := &types.ConditionCheck{TableName: d.table, Key: headKey, ConditionExpression: aws.String("attribute_not_exists(PK)")}
	if state.current.Version != 0 {
		guard = d.consentGuard(headKey, state.head, "id", "payload")
	}
	decisionKey := key(text(headKey, "PK"), "DECISION#"+string(next.Purpose))
	decision := key(text(decisionKey, "PK"), text(decisionKey, "SK"))
	decision["token"] = stringValue(string(token))
	writes := append([]types.TransactWriteItem{{ConditionCheck: guard}, {Put: &types.Put{TableName: d.table, Item: decision}}}, state.guards...)
	if err := d.confirmConsentDecision(ctx, state, decisionKey, token, writes); err != nil {
		return domain.ConsentView{}, err
	}

	headPut := types.TransactWriteItem{Put: &types.Put{TableName: d.table, Item: head,
		ConditionExpression: guard.ConditionExpression, ExpressionAttributeNames: guard.ExpressionAttributeNames,
		ExpressionAttributeValues: guard.ExpressionAttributeValues}}
	writes = append([]types.TransactWriteItem{headPut, d.put(state.operation), d.put(outbox),
		d.transitionGuard(decisionKey, "token", decision["token"])}, state.guards...)
	if state.current.Version == 0 {
		locator := consentLocatorKey(id)
		locator["subject"], locator["purpose"] = stringValue(string(next.Subject)), stringValue(string(next.Purpose))
		writes = append(writes, d.put(locator))
	}
	_, err = d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: writes})
	if err != nil {
		return domain.ConsentView{}, consentWriteError(err)
	}
	return view, nil
}

func (d *DynamoDB) confirmConsentDecision(ctx context.Context, state consentState, primary item, token privacy.Ref, writes []types.TransactWriteItem) error {
	// Bracket the private decision with trusted UTC. Projection rechecks its
	// token and the same guards, and has no dependency on DynamoDB server time.
	expiry, code := state.authority.ExpiresAt, privacy.NotFound
	if !state.sessionExpiry.After(expiry) {
		expiry, code = state.sessionExpiry, privacy.Unauthorized
	}
	remaining, err := state.sample.validUntil(expiry, code)
	if err != nil {
		return err
	}
	decisionCtx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	_, err = d.client.TransactWriteItems(decisionCtx, &dynamodb.TransactWriteItemsInput{ClientRequestToken: aws.String(string(token)), TransactItems: writes})
	if err != nil {
		row, readErr := d.get(decisionCtx, primary)
		if readErr != nil || text(row, "token") != string(token) {
			return consentWriteError(err)
		}
	}
	if decisionCtx.Err() != nil {
		return privacy.Unavailable
	}
	after, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return err
	}
	if after.latest.Before(state.sample.earliest) {
		return privacy.Unavailable
	}
	if after.earliest.Before(state.authority.ValidFrom) {
		return privacy.NotFound
	}
	_, err = after.validUntil(expiry, code)
	return err
}

func consentWriteError(err error) error {
	var canceled *types.TransactionCanceledException
	if errors.As(err, &canceled) {
		for _, reason := range canceled.CancellationReasons {
			switch aws.ToString(reason.Code) {
			case "ConditionalCheckFailed", "TransactionConflict":
				return privacy.Conflict
			}
		}
	}
	return privacy.Unavailable
}
