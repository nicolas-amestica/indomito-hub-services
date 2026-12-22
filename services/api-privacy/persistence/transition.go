package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

// TransitionTimeSource supplies a fresh UTC interval enclosing an observation
// made during this call. The server must establish both bounds independently of
// its local wall clock and return an error if it cannot establish them.
type TransitionTimeSource func(context.Context) (earliest, latest time.Time, err error)

// NewDynamoDBWithTransitionTime binds a trusted server time source for transitions.
func NewDynamoDBWithTransitionTime(client DynamoClient, table string, source TransitionTimeSource) (*DynamoDB, error) {
	d, err := NewDynamoDB(client, table)
	if err != nil {
		return nil, err
	}
	if source == nil {
		return nil, privacy.Invalid
	}
	d.transitionTime = source
	return d, nil
}

// Limit total uncertainty, including time spent obtaining and using the sample.
const maxTransitionTimeUncertainty = time.Second

type transitionTimeSample struct {
	started          time.Time
	earliest, latest time.Time
}

func (d *DynamoDB) sampleTransitionTime(ctx context.Context) (transitionTimeSample, error) {
	if d.transitionTime == nil || ctx.Err() != nil {
		return transitionTimeSample{}, privacy.Unavailable
	}
	started := time.Now()
	earliest, latest, err := d.transitionTime(ctx)
	if err != nil || ctx.Err() != nil || earliest.IsZero() || latest.IsZero() ||
		earliest.Location() != time.UTC || latest.Location() != time.UTC || latest.Before(earliest) {
		return transitionTimeSample{}, privacy.Unavailable
	}
	return transitionTimeSample{started: started, earliest: earliest, latest: latest}, nil
}

func (s transitionTimeSample) validUntil(expires time.Time, expiryError privacy.Code) (time.Duration, error) {
	// The monotonic clock only measures elapsed time. The source supplies UTC.
	upper := s.latest.Add(time.Since(s.started))
	if upper.Sub(s.earliest) > maxTransitionTimeUncertainty {
		return 0, privacy.Unavailable
	}
	remaining := expires.Sub(upper)
	if remaining <= 0 {
		return 0, expiryError
	}
	return remaining, nil
}

// Private transition records use a JSON payload. The commit compares the exact
// persisted payload, including all versions, bindings, and expiration values.
type transitionEvidenceRecord struct {
	domain.TransitionEvidence
	ExpiresAt time.Time
}

type transitionResult struct {
	OperationID      privacy.Ref
	Actor            privacy.Ref
	Input            domain.TransitionInput
	View             domain.RequestView
	ManifestVersion  uint64
	AuthorityVersion uint64
}

func unsigned(row item, field string) uint64 {
	value, ok := row[field].(*types.AttributeValueMemberN)
	if !ok {
		return 0
	}
	n, err := strconv.ParseUint(value.Value, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func readTime(row item, field string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, text(row, field))
	return t
}

func transitionPermissionKey(actor privacy.Ref, action domain.TransitionType) item {
	return key("OPERATOR#"+string(actor), "TRANSITION#"+string(action))
}

func transitionAuthorityKey(request domain.RequestSnapshot) item {
	return key("AUTHORITY#"+string(request.Scope.Subject)+"#"+string(request.Scope.Trip), string(request.Claimant))
}

func decodeCase(id privacy.Ref, row item) domain.RequestSnapshot {
	escalation, _ := row["deadlineEscalation"].(*types.AttributeValueMemberBOOL)
	return domain.RequestSnapshot{
		ID: id, AssignedTo: privacy.Ref(text(row, "assignedTo")), Claimant: privacy.Ref(text(row, "claimant")),
		Scope: privacy.Scope{Subject: privacy.Ref(text(row, "subject")), Trip: privacy.Ref(text(row, "trip"))},
		RequestVersion: privacy.RequestVersion{
			Right: privacy.Right(text(row, "right")), State: privacy.RequestState(text(row, "state")),
			Version: unsigned(row, "version"), ReceivedAt: readTime(row, "receivedAt"),
		},
		UpdatedAt: readTime(row, "updatedAt"), Decision: domain.Decision(text(row, "decision")),
		Deadline: domain.Deadline{
			Escalate: escalation != nil && escalation.Value, PolicyVersion: unsigned(row, "deadlinePolicyVersion"),
			DueAt: readTime(row, "dueAt"), AlertAt: readTime(row, "alertAt"),
		},
	}
}

// ApplyTransition commits an ordinary transition for a trusted, authenticated actor.
// operationID identifies the internal attempt and must be reused on retries.
// Trusted writers own the case assignment, versioned permission, and private
// evidence, manifest and authority rows. Removing or replacing a row invalidates
// any transaction that read its previous contents.
func (d *DynamoDB) ApplyTransition(ctx context.Context, requestID, actor, operationID privacy.Ref, input domain.TransitionInput, correlation privacy.Correlation) (domain.RequestView, error) {
	if !validOpaqueRef(actor) {
		return domain.RequestView{}, privacy.Unauthorized
	}
	switch input.Type {
	case domain.BeginVerification, domain.Verify, domain.Start, domain.DenyUnverified, domain.Deny:
	case domain.Close:
		return domain.RequestView{}, d.checkClose(ctx, requestID, actor, input)
	case domain.Resolve, domain.UpdateResponse:
		return domain.RequestView{}, privacy.Conflict
	default:
		return domain.RequestView{}, privacy.Invalid
	}
	if !validOpaqueRef(requestID) {
		return domain.RequestView{}, privacy.NotFound
	}
	if !validOpaqueRef(operationID) || input.ExpectedVersion == 0 || !validOpaqueRef(input.EvidenceRef) {
		return domain.RequestView{}, privacy.Invalid
	}
	if input.ExpectedVersion == math.MaxUint64 {
		return domain.RequestView{}, privacy.Conflict
	}

	pk := "REQUEST#" + string(requestID)
	caseKey := key(pk, "CASE")
	permissionKey := transitionPermissionKey(actor, input.Type)
	caseRow, permission, err := d.transitionAccess(ctx, caseKey, permissionKey, actor)
	if err != nil {
		return domain.RequestView{}, err
	}

	resultKey := key(pk, "TRANSITION_RESULT#"+strconv.FormatUint(input.ExpectedVersion+1, 10))
	version := unsigned(caseRow, "version")
	if version < input.ExpectedVersion {
		return domain.RequestView{}, privacy.Conflict
	}
	if version > input.ExpectedVersion {
		return d.transitionReplay(ctx, resultKey, caseKey, permissionKey, actor, operationID, input, permission, privacy.Conflict)
	}

	current := decodeCase(requestID, caseRow)
	facts, evidenceExpiry, guards, err := d.transitionFacts(ctx, pk, current, input)
	if err != nil {
		return domain.RequestView{}, err
	}
	operator := domain.Operator{Actor: actor, Permissions: []domain.TransitionType{input.Type}}
	expires, expiryError := evidenceExpiry, privacy.Conflict
	if authorityExpiry := facts.Authority.ExpiresAt; !authorityExpiry.IsZero() && authorityExpiry.Before(expires) {
		expires, expiryError = authorityExpiry, privacy.NotFound
	}
	before, err := d.sampleTransitionTime(ctx)
	if err != nil {
		return domain.RequestView{}, err
	}
	if _, err := before.validUntil(expires, expiryError); err != nil {
		return domain.RequestView{}, err
	}
	next, err := domain.ApplyTransition(current, input, operator, facts, before.earliest)
	if err != nil {
		return domain.RequestView{}, err
	}
	eventID := privacy.NewCorrelation().ID()
	event, err := privacy.NewEvent(eventID, requestID, actor, correlation, next.Version,
		privacy.RequestTransitioned, privacy.DomainPrivacy, privacy.Success, next.UpdatedAt)
	if err != nil {
		return domain.RequestView{}, err
	}
	eventJSON, err := json.Marshal(event)
	if err != nil {
		return domain.RequestView{}, privacy.Internal
	}
	view := next.View()
	resultJSON, err := json.Marshal(transitionResult{
		OperationID: operationID, Actor: actor, Input: input, View: view,
		ManifestVersion: facts.Manifest.Version, AuthorityVersion: facts.Authority.Version,
	})
	if err != nil {
		return domain.RequestView{}, privacy.Internal
	}
	resultRow := key(pk, text(resultKey, "SK"))
	resultRow["payload"] = stringValue(string(resultJSON))
	outbox := key(privacyOutboxPK, string(eventID))
	outbox["event"] = stringValue(string(eventJSON))

	caseGuard := d.transitionCaseGuard(caseKey, caseRow)
	permissionGuard := d.transitionGuard(permissionKey, "version", permission["version"])
	// Keep one private slot per case. Each invocation must prove its own token
	// and projection checks that token again along with the original guards.
	decision := key(pk, "TRANSITION_DECISION")
	decision["token"] = stringValue(string(eventID))
	decisionWrites := []types.TransactWriteItem{permissionGuard, {ConditionCheck: caseGuard},
		{Put: &types.Put{TableName: d.table, Item: decision}}}
	decisionWrites = append(decisionWrites, guards...)
	remaining, err := before.validUntil(expires, expiryError)
	if err != nil {
		return domain.RequestView{}, err
	}
	decisionCtx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	_, err = d.client.TransactWriteItems(decisionCtx, &dynamodb.TransactWriteItemsInput{
		ClientRequestToken: aws.String(string(eventID)), TransactItems: decisionWrites,
	})
	confirmed := err == nil
	if !confirmed && decisionCtx.Err() == nil {
		row, readErr := d.get(decisionCtx, key(pk, text(decision, "SK")))
		confirmed = readErr == nil && text(row, "token") == string(eventID)
	}
	after, timeErr := d.sampleTransitionTime(ctx)
	if timeErr != nil {
		return domain.RequestView{}, timeErr
	}
	if after.latest.Before(before.earliest) {
		return domain.RequestView{}, privacy.Unavailable
	}
	if _, timeErr := after.validUntil(expires, expiryError); timeErr != nil {
		return domain.RequestView{}, timeErr
	}
	if !facts.Authority.ValidFrom.IsZero() && after.earliest.Before(facts.Authority.ValidFrom) {
		return domain.RequestView{}, privacy.NotFound
	}
	if confirmed && decisionCtx.Err() == nil {
		// Recheck the same snapshots atomically. Expiration bounds the decision,
		// while this transaction projects its effects and arbitrates case CAS.
		writes := []types.TransactWriteItem{
			permissionGuard,
			d.updateCase(caseGuard, next),
			d.put(resultRow),
			d.put(outbox),
			d.transitionGuard(key(pk, text(decision, "SK")), "token", decision["token"]),
		}
		writes = append(writes, guards...)
		writes = append(writes, d.put(requestAuditRow(requestID, next.Version, eventID)))
		_, err = d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: writes})
		if err == nil {
			return view, nil
		}
	}

	// An ambiguous write can only replay the exact result sealed in the transaction.
	latest, permission, accessErr := d.transitionAccess(ctx, caseKey, permissionKey, actor)
	if accessErr != nil {
		return domain.RequestView{}, accessErr
	}
	fallback := privacy.Unavailable
	if unsigned(latest, "version") != input.ExpectedVersion {
		fallback = privacy.Conflict
	}
	var canceled *types.TransactionCanceledException
	if errors.As(err, &canceled) {
		for _, reason := range canceled.CancellationReasons {
			if aws.ToString(reason.Code) == "ConditionalCheckFailed" {
				fallback = privacy.Conflict
				break
			}
		}
	}
	return d.transitionReplay(ctx, resultKey, caseKey, permissionKey, actor, operationID, input, permission, fallback)
}

func (d *DynamoDB) transitionPermission(ctx context.Context, permissionKey item) (item, error) {
	permission, err := d.get(ctx, permissionKey)
	if err != nil {
		return nil, err
	}
	if unsigned(permission, "version") == 0 {
		return nil, privacy.Forbidden
	}
	return permission, nil
}

func (d *DynamoDB) transitionAccess(ctx context.Context, caseKey, permissionKey item, actor privacy.Ref) (item, item, error) {
	permission, err := d.transitionPermission(ctx, permissionKey)
	if err != nil {
		return nil, nil, err
	}
	row, err := d.get(ctx, caseKey)
	if err != nil {
		return nil, nil, err
	}
	if text(row, "assignedTo") != string(actor) {
		return nil, nil, privacy.NotFound
	}
	return row, permission, nil
}

func (d *DynamoDB) transitionReplay(ctx context.Context, primary, caseKey, permissionKey item, actor, operationID privacy.Ref, input domain.TransitionInput, permission item, fallback privacy.Code) (domain.RequestView, error) {
	row, err := d.get(ctx, primary)
	if err != nil {
		return domain.RequestView{}, err
	}
	if len(row) == 0 {
		return domain.RequestView{}, fallback
	}
	var result transitionResult
	if json.Unmarshal([]byte(text(row, "payload")), &result) != nil {
		return domain.RequestView{}, privacy.Unavailable
	}
	if result.Actor != actor || result.OperationID != operationID || result.Input != input {
		return domain.RequestView{}, privacy.Conflict
	}
	// Serialize replay authorization against assignment and permission changes.
	_, err = d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{
			d.transitionGuard(permissionKey, "version", permission["version"]),
			d.transitionGuard(caseKey, "assignedTo", stringValue(string(actor))),
			d.transitionGuard(primary, "payload", row["payload"]),
		},
	})
	if err != nil {
		if _, _, accessErr := d.transitionAccess(ctx, caseKey, permissionKey, actor); accessErr != nil {
			return domain.RequestView{}, accessErr
		}
		return domain.RequestView{}, privacy.Unavailable
	}
	return result.View, nil
}

func (d *DynamoDB) transitionGuard(primary item, field string, value types.AttributeValue) types.TransactWriteItem {
	return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
		TableName: d.table, Key: primary, ConditionExpression: aws.String("#field = :read"),
		ExpressionAttributeNames:  map[string]string{"#field": field},
		ExpressionAttributeValues: item{":read": value},
	}}
}

func (d *DynamoDB) transitionFacts(ctx context.Context, pk string, current domain.RequestSnapshot, input domain.TransitionInput) (domain.TransitionFacts, time.Time, []types.TransactWriteItem, error) {
	var facts domain.TransitionFacts
	var guards []types.TransactWriteItem
	load := func(primary item, target any) error {
		row, err := d.get(ctx, primary)
		if err != nil {
			return err
		}
		if len(row) == 0 {
			return privacy.Conflict
		}
		if json.Unmarshal([]byte(text(row, "payload")), target) != nil {
			return privacy.Unavailable
		}
		guards = append(guards, d.transitionGuard(primary, "payload", row["payload"]))
		return nil
	}

	var evidence transitionEvidenceRecord
	if err := load(key(pk, "TRANSITION_EVIDENCE#"+string(input.EvidenceRef)), &evidence); err != nil {
		return facts, time.Time{}, nil, err
	}
	facts.Evidence = evidence.TransitionEvidence
	if input.Type != domain.BeginVerification {
		coverage, err := d.loadCoverage(ctx, pk, current)
		if err != nil {
			return facts, time.Time{}, nil, err
		}
		if len(coverage.head) == 0 {
			return facts, time.Time{}, nil, privacy.Conflict
		}
		facts.Manifest = coverage.summary
		guards = append(guards, d.coverageConditions(coverage)...)
	}
	if input.Type == domain.Verify || input.Type == domain.Start {
		if !validOpaqueRef(current.Claimant) || !validOpaqueRef(current.Scope.Subject) || !validOpaqueRef(current.Scope.Trip) {
			return facts, time.Time{}, nil, privacy.NotFound
		}
		primary := transitionAuthorityKey(current)
		row, err := d.get(ctx, primary)
		if err != nil {
			return facts, time.Time{}, nil, err
		}
		record, ok := decodeAuthority(text(row, "payload"))
		if !ok {
			return facts, time.Time{}, nil, privacy.NotFound
		}
		facts.Authority = record
		guards = append(guards, d.transitionGuard(primary, "payload", row["payload"]))
	}
	return facts, evidence.ExpiresAt, guards, nil
}

func (d *DynamoDB) transitionCaseGuard(primary, row item) *types.ConditionCheck {
	names := make(map[string]string)
	values := make(item)
	condition := "attribute_exists(PK)"
	for i, field := range []string{"state", "version", "assignedTo", "right", "receivedAt", "updatedAt", "decision", "decisionVersion", "decisionResponseVersion", "decisionDeliveryMode", "decisionDeliveryPlan", "decisionDeliveryRecipient", "decisionDeliveryChannel", "claimant", "subject", "trip", "decisionBindingToken"} {
		suffix := strconv.Itoa(i)
		name, value := "#read"+suffix, ":read"+suffix
		names[name] = field
		if read, ok := row[field]; ok {
			condition += " AND " + name + " = " + value
			values[value] = read
		} else {
			condition += " AND attribute_not_exists(" + name + ")"
		}
	}
	return &types.ConditionCheck{
		TableName: d.table, Key: primary, ConditionExpression: aws.String(condition),
		ExpressionAttributeNames: names, ExpressionAttributeValues: values,
	}
}

func (d *DynamoDB) updateCase(guard *types.ConditionCheck, next domain.RequestSnapshot) types.TransactWriteItem {
	names := maps.Clone(guard.ExpressionAttributeNames)
	maps.Copy(names, map[string]string{"#state": "state", "#version": "version", "#updated": "updatedAt", "#decision": "decision"})
	values := maps.Clone(guard.ExpressionAttributeValues)
	maps.Copy(values, item{
		":version": number(next.Version), ":state": stringValue(string(next.State)),
		":updated": timestamp(next.UpdatedAt), ":decision": stringValue(string(next.Decision)),
	})
	return types.TransactWriteItem{Update: &types.Update{
		TableName: guard.TableName, Key: guard.Key, ConditionExpression: guard.ConditionExpression,
		UpdateExpression:         aws.String("SET #state = :state, #version = :version, #updated = :updated, #decision = :decision"),
		ExpressionAttributeNames: names, ExpressionAttributeValues: values,
	}}
}
