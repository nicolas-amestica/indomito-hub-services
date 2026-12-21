package domain

import (
	"slices"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

// CoverageCategory identifies an owner and a class of copies in the catalog.
type CoverageCategory struct {
	Owner, Class string
}

var coverageOwners = [...]string{
	"privacy", "identity", "contract", "program", "payment", "payment-receipts", "inbox", "meet", "infrastructure",
}

var coverageClasses = [...]string{
	"primary", "index-projection", "object-version", "archive", "log", "backup-restore", "provider-replica",
}

// CoverageCatalog returns the mandatory owner and copy-class pairs in catalog order.
func CoverageCatalog() []CoverageCategory {
	catalog := make([]CoverageCategory, 0, len(coverageOwners)*len(coverageClasses))
	for _, owner := range coverageOwners {
		for _, class := range coverageClasses {
			catalog = append(catalog, CoverageCategory{owner, class})
		}
	}
	return catalog
}

// InventoryCopy is an expected copy from the approved inventory. A class with
// no applicable copies needs its own opaque entry and a NOT_APPLICABLE result.
// Version identifies the individual copy and must be positive for every entry.
type InventoryCopy struct {
	Key                privacy.Ref
	Category           CoverageCategory
	Version            uint64
	NoApplicableCopies bool
}

// ApprovedInventory is a server-verified inventory snapshot for one request and
// right. An omitted category is unknown. Adapter responses cannot supply it.
type ApprovedInventory struct {
	RequestID privacy.Ref
	Right     privacy.Right
	Version   uint64
	Copies    []InventoryCopy
}

// RequestCoverageManifest freezes the expected copies at one manifest version.
type RequestCoverageManifest struct {
	inventory ApprovedInventory
	version   uint64
	unknown   []CoverageCategory
}

// BuildCoverageManifest freezes approved inventory independently of adapter
// results. Callers provide a new manifest version for inventory changes and
// retain the prior version. Missing categories remain pending.
func BuildCoverageManifest(requestID privacy.Ref, right privacy.Right, version uint64, inventory ApprovedInventory) (RequestCoverageManifest, error) {
	if !validRef(requestID) || !right.Valid() || version == 0 || inventory.Version == 0 ||
		inventory.RequestID != requestID || inventory.Right != right {
		return RequestCoverageManifest{}, privacy.Conflict
	}

	catalog := CoverageCatalog()
	keys := make(map[privacy.Ref]bool, len(inventory.Copies))
	classes := make(map[CoverageCategory]InventoryCopy, len(catalog))
	for _, copy := range inventory.Copies {
		prior, exists := classes[copy.Category]
		if !validRef(copy.Key) || copy.Version == 0 || keys[copy.Key] ||
			!slices.Contains(catalog, copy.Category) ||
			(exists && (prior.NoApplicableCopies || copy.NoApplicableCopies)) {
			return RequestCoverageManifest{}, privacy.Conflict
		}
		keys[copy.Key] = true
		classes[copy.Category] = copy
	}

	inventory.Copies = slices.Clone(inventory.Copies)
	manifest := RequestCoverageManifest{inventory: inventory, version: version}
	for _, category := range catalog {
		if _, exists := classes[category]; !exists {
			manifest.unknown = append(manifest.unknown, category)
		}
	}
	return manifest, nil
}

// Summary provides the inventory guard used by ordinary transitions.
func (manifest RequestCoverageManifest) Summary() CoverageManifest {
	return CoverageManifest{
		RequestID: manifest.inventory.RequestID, Right: manifest.inventory.Right,
		Version: manifest.version, Complete: manifest.version != 0 && len(manifest.unknown) == 0,
	}
}

// CoverageBinding identifies the exact expected copy and its version context.
type CoverageBinding struct {
	RequestID                                          privacy.Ref
	Right                                              privacy.Right
	InventoryVersion, ManifestVersion, ResponseVersion uint64
	Copy                                               InventoryCopy
}

// ExpectedCopies returns independent bindings for the current response version.
func (manifest RequestCoverageManifest) ExpectedCopies(responseVersion uint64) []CoverageBinding {
	bindings := make([]CoverageBinding, 0, len(manifest.inventory.Copies))
	for _, copy := range manifest.inventory.Copies {
		bindings = append(bindings, CoverageBinding{
			RequestID: manifest.inventory.RequestID, Right: manifest.inventory.Right,
			InventoryVersion: manifest.inventory.Version, ManifestVersion: manifest.version,
			ResponseVersion: responseVersion, Copy: copy,
		})
	}
	return bindings
}

// CoverageStatus is the adapter outcome for one expected copy.
type CoverageStatus string

const (
	CoverageApplied       CoverageStatus = "APPLIED"
	CoverageRefused       CoverageStatus = "REFUSED"
	CoverageNotApplicable CoverageStatus = "NOT_APPLICABLE"
	CoveragePending       CoverageStatus = "PENDING"
	CoverageFailed        CoverageStatus = "FAILED"
)

const (
	CoverageNoRelevantCopy = "NO_RELEVANT_COPY"
	CoverageOutsideScope   = "OUTSIDE_AUTHORIZED_SCOPE"
)

// ValidCoverageJustification accepts only the closed set of stored reason codes
// and the empty value used when no justification is supplied.
func ValidCoverageJustification(value string) bool {
	return value == "" || value == CoverageNoRelevantCopy || value == CoverageOutsideScope
}

// CoverageEvidence is private evidence resolved and authenticated by the caller
// from the copy owner. Justification is required for refusals and exclusions.
type CoverageEvidence struct {
	Ref           privacy.Ref
	Binding       CoverageBinding
	Status        CoverageStatus
	Justification string
}

// CoverageResult is an adapter outcome and its independently resolved evidence.
type CoverageResult struct {
	Binding     CoverageBinding
	Status      CoverageStatus
	EvidenceRef privacy.Ref
	Evidence    CoverageEvidence
}

// CoverageReconciliation reports accredited terminal outcomes and outstanding
// coverage. A caller may use Reconciled as one of the future CLOSE guards.
type CoverageReconciliation struct {
	Terminal          map[privacy.Ref]CoverageStatus
	Pending           []privacy.Ref
	PendingCategories []CoverageCategory
	Reconciled        bool
}

// ReconcileCoverage checks results against the frozen inventory and the current
// response version. Missing, unaccredited and ambiguous outcomes stay pending.
// Unexpected copies also prevent full reconciliation.
func ReconcileCoverage(manifest RequestCoverageManifest, responseVersion uint64, results []CoverageResult) CoverageReconciliation {
	report := CoverageReconciliation{Terminal: make(map[privacy.Ref]CoverageStatus)}
	pendingCategories := make(map[CoverageCategory]bool)
	for _, category := range manifest.unknown {
		pendingCategories[category] = true
	}
	bindings := manifest.ExpectedCopies(responseVersion)
	expected := make(map[privacy.Ref]CoverageBinding, len(bindings))
	for _, binding := range bindings {
		expected[binding.Copy.Key] = binding
	}

	byKey := make(map[privacy.Ref]CoverageResult, len(expected))
	resultCount := make(map[privacy.Ref]int, len(expected))
	evidenceCount := make(map[privacy.Ref]int, len(expected))
	unexpected := false
	for _, result := range results {
		key := result.Binding.Copy.Key
		if _, exists := expected[key]; !exists {
			unexpected = true
			continue
		}
		byKey[key] = result
		resultCount[key]++
		evidenceCount[result.EvidenceRef]++
	}

	for _, binding := range bindings {
		copy := binding.Copy
		result := byKey[copy.Key]
		if responseVersion == 0 || resultCount[copy.Key] != 1 ||
			evidenceCount[result.EvidenceRef] != 1 || !accreditedCoverage(binding, result) {
			report.Pending = append(report.Pending, copy.Key)
			pendingCategories[copy.Category] = true
			continue
		}
		report.Terminal[copy.Key] = result.Status
	}
	for _, category := range CoverageCatalog() {
		if pendingCategories[category] {
			report.PendingCategories = append(report.PendingCategories, category)
		}
	}
	report.Reconciled = manifest.version != 0 && responseVersion != 0 && !unexpected &&
		len(report.Pending) == 0 && len(report.PendingCategories) == 0
	return report
}

func accreditedCoverage(expected CoverageBinding, result CoverageResult) bool {
	evidence := result.Evidence
	if result.Binding != expected || evidence.Binding != expected ||
		!validRef(result.EvidenceRef) || evidence.Ref != result.EvidenceRef || evidence.Status != result.Status ||
		(expected.Copy.NoApplicableCopies && result.Status != CoverageNotApplicable) {
		return false
	}
	switch result.Status {
	case CoverageApplied:
		return true
	case CoverageRefused, CoverageNotApplicable:
		return evidence.Justification != "" && ValidCoverageJustification(evidence.Justification)
	default:
		return false
	}
}
