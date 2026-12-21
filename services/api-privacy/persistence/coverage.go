package persistence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

type coverageRevision struct {
	Revision, ManifestVersion, ResponseVersion uint64
	Inventory                                  domain.ApprovedInventory
	Results                                    []domain.CoverageResult
}

type storedCoverage struct {
	head, primary item
	pk            string
	fragments     []types.TransactWriteItem
	revision      coverageRevision
	manifest      domain.RequestCoverageManifest
	summary       domain.CoverageManifest
}

func coverageHead(pk string) item { return key(pk, "COVERAGE_MANIFEST") }

func coverageRevisionKey(pk string, revision uint64) item {
	return key(pk, "COVERAGE_REVISION#"+strconv.FormatUint(revision, 10))
}

func (d *DynamoDB) loadCoverage(ctx context.Context, pk string, current domain.RequestSnapshot) (storedCoverage, error) {
	coverage := storedCoverage{pk: pk}
	head, err := d.get(ctx, coverageHead(pk))
	if err != nil {
		return storedCoverage{}, err
	}
	coverage.head = head
	_, hasRevision := head["revision"]
	_, hasDigest := head["digest"]
	_, hasSize := head["size"]
	legacy := !hasRevision && !hasDigest && !hasSize
	if legacy {
		// Revision one is written atomically with the first versioned head and
		// retained. Its presence rules out a missing or downgraded legacy head.
		first, err := d.get(ctx, coverageRevisionKey(pk, 1))
		if err != nil {
			return storedCoverage{}, err
		}
		if len(first) != 0 {
			return storedCoverage{}, privacy.Conflict
		}
		if len(head) == 0 {
			return coverage, nil
		}
	}
	if !decodeExactObject(text(head, "payload"), map[string]any{
		"RequestID": &coverage.summary.RequestID, "Right": &coverage.summary.Right,
		"Version": &coverage.summary.Version, "Complete": &coverage.summary.Complete,
	}) || coverage.summary.RequestID != current.ID || coverage.summary.Right != current.Right ||
		!coverage.summary.Right.Valid() || coverage.summary.Version == 0 {
		return storedCoverage{}, privacy.Conflict
	}
	if legacy {
		return coverage, nil
	}
	revision := unsigned(head, "revision")
	if !hasDigest || !hasSize || revision == 0 {
		return storedCoverage{}, privacy.Conflict
	}
	row, err := d.get(ctx, coverageRevisionKey(pk, revision))
	if err != nil {
		return storedCoverage{}, err
	}
	if !sameCoverageReference(head, row) {
		return storedCoverage{}, privacy.Conflict
	}
	payload, err := d.readCoveragePayload(ctx, pk, row)
	if err != nil {
		return storedCoverage{}, err
	}
	if json.Unmarshal(payload, &coverage.revision) != nil || !validStoredCoverageResults(coverage.revision.Results) {
		return storedCoverage{}, privacy.Conflict
	}
	canonical, err := json.Marshal(coverage.revision)
	if err != nil || !bytes.Equal(canonical, payload) || coverage.revision.Revision != revision {
		return storedCoverage{}, privacy.Conflict
	}
	coverage.manifest, err = domain.BuildCoverageManifest(current.ID, current.Right, coverage.revision.ManifestVersion, coverage.revision.Inventory)
	if err != nil {
		return storedCoverage{}, err
	}
	expected := coverage.manifest.Summary()
	summaryJSON, err := json.Marshal(expected)
	if err != nil || text(head, "payload") != string(summaryJSON) {
		return storedCoverage{}, privacy.Conflict
	}
	coverage.primary = row
	coverage.fragments = d.coverageFragmentGuards(pk, text(row, "digest"), payload)
	return coverage, nil
}

func (d *DynamoDB) coverageHeadCondition(primary item, head item) *types.ConditionCheck {
	condition := "attribute_not_exists(PK)"
	var names map[string]string
	var values item
	if len(head) != 0 {
		names = map[string]string{"#revision": "revision", "#payload": "payload", "#digest": "digest", "#size": "size"}
		values = item{":payload": head["payload"]}
		condition = "#payload = :payload AND attribute_not_exists(#revision) AND attribute_not_exists(#digest) AND attribute_not_exists(#size)"
		if revision, exists := head["revision"]; exists {
			condition = "#payload = :payload AND #revision = :revision AND #digest = :digest AND #size = :size"
			values[":revision"], values[":digest"], values[":size"] = revision, head["digest"], head["size"]
		}
	}
	return &types.ConditionCheck{TableName: d.table, Key: primary,
		ConditionExpression: aws.String(condition), ExpressionAttributeNames: names, ExpressionAttributeValues: values}
}

func (d *DynamoDB) coverageConditions(coverage storedCoverage) []types.TransactWriteItem {
	head := coverage.head
	checks := []types.TransactWriteItem{{ConditionCheck: d.coverageHeadCondition(coverageHead(coverage.pk), head)}}
	if len(coverage.primary) != 0 {
		checks = append(checks, d.coverageReferenceGuard(coverage.primary))
	} else {
		checks = append(checks, types.TransactWriteItem{ConditionCheck: d.coverageHeadCondition(coverageRevisionKey(coverage.pk, 1), nil)})
	}
	return append(checks, coverage.fragments...)
}

// ReadCoverageRevision returns the current CAS revision for trusted writers.
// Zero means there is no versioned coverage for the request yet.
func (d *DynamoDB) ReadCoverageRevision(ctx context.Context, requestID privacy.Ref) (uint64, error) {
	if !validOpaqueRef(requestID) {
		return 0, privacy.Invalid
	}
	pk := "REQUEST#" + string(requestID)
	caseRow, err := d.get(ctx, key(pk, "CASE"))
	if err != nil {
		return 0, err
	}
	if len(caseRow) == 0 {
		return 0, privacy.NotFound
	}
	coverage, err := d.loadCoverage(ctx, pk, decodeCase(requestID, caseRow))
	return coverage.revision.Revision, err
}

// PublishCoverageManifest installs a new version from independently approved
// inventory. Call only from trusted server code. Earlier revisions are retained.
// expectedRevision is zero for a missing or legacy manifest.
// A serialized revision may occupy at most six 256 KiB fragments.
func (d *DynamoDB) PublishCoverageManifest(ctx context.Context, expectedRevision, manifestVersion uint64, inventory domain.ApprovedInventory) (uint64, error) {
	manifest, err := domain.BuildCoverageManifest(inventory.RequestID, inventory.Right, manifestVersion, inventory)
	if err != nil {
		return 0, err
	}
	current, caseRow, prior, err := d.coverageForWrite(ctx, inventory.RequestID, expectedRevision)
	if err != nil {
		return 0, err
	}
	if current.Right != inventory.Right || manifestVersion <= prior.summary.Version ||
		inventory.Version < prior.revision.Inventory.Version {
		return 0, privacy.Conflict
	}
	if inventory.Version == prior.revision.Inventory.Version && !slices.Equal(inventory.Copies, prior.revision.Inventory.Copies) {
		return 0, privacy.Conflict
	}
	next := coverageRevision{Revision: expectedRevision + 1, ManifestVersion: manifestVersion, Inventory: inventory}
	return d.writeCoverage(ctx, caseRow, prior, next, manifest.Summary())
}

// RecordCoverageResults replaces one trusted owner's outcomes for the exact
// response and manifest versions. The caller authenticates the owner and
// resolves its private evidence before calling. An empty batch clears its results.
// The same serialized revision limit as PublishCoverageManifest applies.
func (d *DynamoDB) RecordCoverageResults(ctx context.Context, requestID privacy.Ref, expectedRevision, manifestVersion, responseVersion uint64, owner string, results []domain.CoverageResult) (uint64, error) {
	current, caseRow, prior, err := d.coverageForWrite(ctx, requestID, expectedRevision)
	if err != nil {
		return 0, err
	}
	activeResponse := current.Version
	if current.State == privacy.Executing && activeResponse < math.MaxUint64 {
		activeResponse++
	}
	if expectedRevision == 0 || manifestVersion != prior.revision.ManifestVersion ||
		responseVersion == 0 || responseVersion != activeResponse || responseVersion < prior.revision.ResponseVersion ||
		(current.State != privacy.Responded && current.State != privacy.Executing) {
		return 0, privacy.Conflict
	}

	expected := make(map[privacy.Ref]domain.CoverageBinding)
	for _, binding := range prior.manifest.ExpectedCopies(responseVersion) {
		if binding.Copy.Category.Owner == owner {
			expected[binding.Copy.Key] = binding
		}
	}
	if len(expected) == 0 {
		return 0, privacy.Conflict
	}
	for _, result := range results {
		binding, exists := expected[result.Binding.Copy.Key]
		if !exists || result.Binding != binding {
			return 0, privacy.Conflict
		}
		delete(expected, binding.Copy.Key)
	}

	next := prior.revision
	next.Revision++
	next.ResponseVersion = responseVersion
	next.Results = slices.Clone(results)
	if prior.revision.ResponseVersion == responseVersion {
		for _, result := range prior.revision.Results {
			if result.Binding.Copy.Category.Owner != owner {
				next.Results = append(next.Results, result)
			}
		}
	}
	return d.writeCoverage(ctx, caseRow, prior, next, prior.summary)
}

func (d *DynamoDB) coverageForWrite(ctx context.Context, id privacy.Ref, revision uint64) (domain.RequestSnapshot, item, storedCoverage, error) {
	if !validOpaqueRef(id) || revision == math.MaxUint64 {
		return domain.RequestSnapshot{}, nil, storedCoverage{}, privacy.Invalid
	}
	pk := "REQUEST#" + string(id)
	row, err := d.get(ctx, key(pk, "CASE"))
	if err != nil {
		return domain.RequestSnapshot{}, nil, storedCoverage{}, err
	}
	current := decodeCase(id, row)
	if current.CheckVersion(current.Version) != nil || current.State == privacy.Closed {
		return domain.RequestSnapshot{}, nil, storedCoverage{}, privacy.Conflict
	}
	prior, err := d.loadCoverage(ctx, pk, current)
	if err == nil && prior.revision.Revision != revision {
		err = privacy.Conflict
	}
	return current, row, prior, err
}

func (d *DynamoDB) writeCoverage(ctx context.Context, caseRow item, prior storedCoverage, next coverageRevision, summary domain.CoverageManifest) (uint64, error) {
	payload, err := json.Marshal(next)
	if err != nil || len(payload) > maxCoveragePayload || !validStoredCoverageResults(next.Results) {
		return 0, privacy.Invalid
	}
	summaryJSON, err := json.Marshal(summary)
	if err != nil {
		return 0, privacy.Internal
	}
	pk := text(caseRow, "PK")
	head := coverageHead(pk)
	head["payload"] = stringValue(string(summaryJSON))
	history := coverageRevisionKey(pk, next.Revision)
	digest := coverageDigest(payload)
	for _, row := range []item{head, history} {
		row["revision"], row["size"], row["digest"] = number(next.Revision), number(uint64(len(payload))), stringValue(digest)
	}
	if err := d.stageCoveragePayload(ctx, pk, digest, payload); err != nil {
		return 0, err
	}
	condition := d.coverageHeadCondition(coverageHead(pk), prior.head)
	writes := []types.TransactWriteItem{
		{ConditionCheck: d.transitionCaseGuard(key(pk, "CASE"), caseRow)},
		{Put: &types.Put{TableName: d.table, Item: head, ConditionExpression: condition.ConditionExpression,
			ExpressionAttributeNames: condition.ExpressionAttributeNames, ExpressionAttributeValues: condition.ExpressionAttributeValues}},
		d.put(history),
	}
	if len(prior.primary) != 0 {
		writes = append(writes, d.coverageReferenceGuard(prior.primary))
	}
	writes = append(writes, prior.fragments...)
	writes = append(writes, d.coverageFragmentGuards(pk, digest, payload)...)
	_, err = d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: writes})
	if err == nil {
		return next.Revision, nil
	}
	var canceled *types.TransactionCanceledException
	if errors.As(err, &canceled) {
		for _, reason := range canceled.CancellationReasons {
			if aws.ToString(reason.Code) == "ConditionalCheckFailed" {
				return 0, privacy.Conflict
			}
		}
	}
	if d.confirmCoveragePublication(ctx, pk, history, payload) {
		return next.Revision, nil
	}
	return 0, privacy.Unavailable
}

func (d *DynamoDB) closeCoverageConditions(ctx context.Context, pk string, current domain.RequestSnapshot) ([]types.TransactWriteItem, coverageRevision, error) {
	coverage, err := d.loadCoverage(ctx, pk, current)
	if err != nil {
		return nil, coverageRevision{}, err
	}
	if coverage.revision.ResponseVersion != current.Version ||
		!domain.ReconcileCoverage(coverage.manifest, current.Version, coverage.revision.Results).Reconciled {
		return nil, coverageRevision{}, privacy.Conflict
	}
	return d.coverageConditions(coverage), coverage.revision, nil
}

func (d *DynamoDB) checkClose(ctx context.Context, requestID, actor privacy.Ref, input domain.TransitionInput) error {
	_, err := d.prepareClose(ctx, requestID, actor, input)
	if err != nil {
		return err
	}
	// Terminal writes require the output controls and commit-time authorization.
	return privacy.Conflict
}

func (d *DynamoDB) prepareClose(ctx context.Context, requestID, actor privacy.Ref, input domain.TransitionInput) (eligibleDelivery, error) {
	permissionKey := transitionPermissionKey(actor, domain.Close)
	if !validOpaqueRef(requestID) {
		if _, err := d.transitionPermission(ctx, permissionKey); err != nil {
			return eligibleDelivery{}, err
		}
		return eligibleDelivery{}, privacy.NotFound
	}
	pk := "REQUEST#" + string(requestID)
	caseKey := key(pk, "CASE")
	caseRow, permission, err := d.transitionAccess(ctx, caseKey, permissionKey, actor)
	if err != nil {
		return eligibleDelivery{}, err
	}
	if input.ExpectedVersion == 0 || input.EvidenceRef != "" {
		return eligibleDelivery{}, privacy.Invalid
	}
	current := decodeCase(requestID, caseRow)
	if current.State != privacy.Responded || current.Version != input.ExpectedVersion {
		return eligibleDelivery{}, privacy.Conflict
	}
	coverageGuards, coverage, err := d.closeCoverageConditions(ctx, pk, current)
	if err != nil {
		return eligibleDelivery{}, err
	}
	delivery, err := d.closeDeliveryConditions(ctx, pk, current, caseRow, coverage)
	if err != nil {
		return eligibleDelivery{}, err
	}
	delivery.guards = append(delivery.guards, coverageGuards...)
	delivery.caseCondition = d.transitionCaseGuard(caseKey, caseRow)
	delivery.guards = append(delivery.guards, d.transitionGuard(permissionKey, "version", permission["version"]))
	return delivery, nil
}
