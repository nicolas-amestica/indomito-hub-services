package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
	"ind-hub-api-gox-sls-pri-gh/services/api-privacy/domain"
)

// Fragments are write-once. Stage each below the DynamoDB item limit, then
// publish only the reference in the case-guarded transaction. An interrupted
// writer can leave unreachable fragments for retention and retry.
const (
	coverageFragmentSize = 256 * 1024
	// A publication guards both revisions: at most 12 fragments and 3 MiB
	// of binary item data. Keys, attributes and the remaining four actions
	// fit within DynamoDB's 4 MiB and 100-action transaction limits.
	maxCoveragePayload = 6 * coverageFragmentSize
)

func coverageDigest(payload []byte) string {
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

func coverageFragmentKey(pk, digest string, index uint64) item {
	return key(pk, "COVERAGE_FRAGMENT#"+digest+"#"+strconv.FormatUint(index, 10))
}

func coverageFragment(row item) []byte {
	if value, ok := row["fragment"].(*types.AttributeValueMemberB); ok {
		return value.Value
	}
	return nil
}

func sameCoverageReference(a, b item) bool {
	return unsigned(a, "revision") != 0 && unsigned(a, "revision") == unsigned(b, "revision") &&
		unsigned(a, "size") != 0 && unsigned(a, "size") == unsigned(b, "size") &&
		text(a, "digest") != "" && text(a, "digest") == text(b, "digest")
}

func (d *DynamoDB) coverageReferenceGuard(row item) types.TransactWriteItem {
	return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
		TableName: d.table, Key: key(text(row, "PK"), text(row, "SK")),
		ConditionExpression:       aws.String("#revision = :revision AND #digest = :digest AND #size = :size"),
		ExpressionAttributeNames:  map[string]string{"#revision": "revision", "#digest": "digest", "#size": "size"},
		ExpressionAttributeValues: item{":revision": row["revision"], ":digest": row["digest"], ":size": row["size"]},
	}}
}

// Confirm the history and every expected fragment at one serialization point.
// The head may have advanced since the uncertain publication.
func (d *DynamoDB) confirmCoveragePublication(ctx context.Context, pk string, history item, payload []byte) bool {
	client, ok := d.client.(requestReadClient)
	if !ok {
		return false
	}
	gets := []types.TransactGetItem{{Get: &types.Get{
		TableName: d.table, Key: coverageRevisionKey(pk, unsigned(history, "revision")),
	}}}
	for range slices.Chunk(payload, coverageFragmentSize) {
		gets = append(gets, types.TransactGetItem{Get: &types.Get{
			TableName: d.table, Key: coverageFragmentKey(pk, text(history, "digest"), uint64(len(gets)-1)),
		}})
	}
	output, err := client.TransactGetItems(ctx, &dynamodb.TransactGetItemsInput{TransactItems: gets})
	if err != nil || ctx.Err() != nil || output == nil || len(output.Responses) != len(gets) ||
		!sameCoverageReference(history, output.Responses[0].Item) {
		return false
	}
	index := 1
	for fragment := range slices.Chunk(payload, coverageFragmentSize) {
		if !bytes.Equal(fragment, coverageFragment(output.Responses[index].Item)) {
			return false
		}
		index++
	}
	return true
}

func (d *DynamoDB) stageCoveragePayload(ctx context.Context, pk, digest string, payload []byte) error {
	index := uint64(0)
	for fragment := range slices.Chunk(payload, coverageFragmentSize) {
		primary := coverageFragmentKey(pk, digest, index)
		row := coverageFragmentKey(pk, digest, index)
		row["fragment"] = &types.AttributeValueMemberB{Value: fragment}
		if _, err := d.client.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
			TransactItems: []types.TransactWriteItem{d.put(row)},
		}); err != nil {
			stored, readErr := d.get(ctx, primary)
			if readErr != nil || !bytes.Equal(coverageFragment(stored), fragment) {
				return privacy.Unavailable
			}
		}
		index++
	}
	return nil
}

func (d *DynamoDB) coverageFragmentGuards(pk, digest string, payload []byte) []types.TransactWriteItem {
	var guards []types.TransactWriteItem
	for fragment := range slices.Chunk(payload, coverageFragmentSize) {
		primary := coverageFragmentKey(pk, digest, uint64(len(guards)))
		guards = append(guards, d.transitionGuard(primary, "fragment", &types.AttributeValueMemberB{Value: fragment}))
	}
	return guards
}

func (d *DynamoDB) readCoveragePayload(ctx context.Context, pk string, reference item) ([]byte, error) {
	digest := text(reference, "digest")
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != sha256.Size || hex.EncodeToString(decoded) != digest {
		return nil, privacy.Conflict
	}
	remaining := unsigned(reference, "size")
	if remaining == 0 || remaining > maxCoveragePayload {
		return nil, privacy.Conflict
	}
	payload := make([]byte, 0, int(remaining))
	for index := uint64(0); remaining > 0; index++ {
		row, err := d.get(ctx, coverageFragmentKey(pk, digest, index))
		if err != nil {
			return nil, err
		}
		fragment := coverageFragment(row)
		want := min(remaining, coverageFragmentSize)
		if uint64(len(fragment)) != want {
			return nil, privacy.Conflict
		}
		payload = append(payload, fragment...)
		remaining -= want
	}
	if coverageDigest(payload) != digest {
		return nil, privacy.Conflict
	}
	return payload, nil
}

// Only closed codes and opaque references may reach the immutable fragments.
// Incomplete evidence may be stored as pending but never credits reconciliation.
func validStoredCoverageResults(results []domain.CoverageResult) bool {
	catalog := domain.CoverageCatalog()
	for _, result := range results {
		evidence := result.Evidence
		if !domain.ValidCoverageJustification(evidence.Justification) ||
			!validCoverageStatus(result.Status) || !validCoverageStatus(evidence.Status) ||
			(result.EvidenceRef != "" && !validOpaqueRef(result.EvidenceRef)) ||
			(evidence.Ref != "" && !validOpaqueRef(evidence.Ref)) {
			return false
		}
		for _, binding := range []domain.CoverageBinding{result.Binding, evidence.Binding} {
			if binding != (domain.CoverageBinding{}) &&
				(!validOpaqueRef(binding.RequestID) || !binding.Right.Valid() ||
					!validOpaqueRef(binding.Copy.Key) || !slices.Contains(catalog, binding.Copy.Category)) {
				return false
			}
		}
	}
	return true
}

func validCoverageStatus(status domain.CoverageStatus) bool {
	switch status {
	case "", domain.CoverageApplied, domain.CoverageRefused, domain.CoverageNotApplicable, domain.CoveragePending, domain.CoverageFailed:
		return true
	default:
		return false
	}
}
