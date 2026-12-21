package domain

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"ind-hub-api-gox-sls-pri-gh/libs/privacy"
)

func coverageRef(n int) privacy.Ref {
	return privacy.Ref(fmt.Sprintf("01ARZ3NDEKTSV4RRFFQ6%06d", n))
}

func coverageFixture(t *testing.T) (ApprovedInventory, RequestCoverageManifest, []CoverageResult) {
	t.Helper()
	inventory := ApprovedInventory{RequestID: coverageRef(1), Right: privacy.Access, Version: 2}
	for i, category := range CoverageCatalog() {
		inventory.Copies = append(inventory.Copies, InventoryCopy{Key: coverageRef(i + 2), Category: category, Version: 2})
	}
	// A second instance of a primary copy cannot be hidden by an aggregate result.
	inventory.Copies = append(inventory.Copies, InventoryCopy{Key: coverageRef(100), Category: inventory.Copies[0].Category, Version: 1})
	inventory.Copies[1].NoApplicableCopies = true
	manifest, err := BuildCoverageManifest(inventory.RequestID, inventory.Right, 3, inventory)
	if err != nil {
		t.Fatal(err)
	}
	var results []CoverageResult
	for i, binding := range manifest.ExpectedCopies(4) {
		if binding.Copy != inventory.Copies[i] {
			t.Fatalf("binding lost inventory copy at index %d", i)
		}
		status, justification := CoverageApplied, ""
		switch i {
		case 0:
			status, justification = CoverageRefused, "synthetic documented refusal"
		case 1:
			status, justification = CoverageNotApplicable, "synthetic documented exclusion"
		}
		ref := coverageRef(i + 200)
		results = append(results, CoverageResult{binding, status, ref, CoverageEvidence{ref, binding, status, justification}})
	}
	return inventory, manifest, results
}

func TestCoverageCatalogAndCompleteReconciliation(t *testing.T) {
	owners := []string{"privacy", "identity", "contract", "program", "payment", "payment-receipts", "inbox", "meet", "infrastructure"}
	classes := []string{"primary", "index-projection", "object-version", "archive", "log", "backup-restore", "provider-replica"}
	catalog := CoverageCatalog()
	if len(catalog) != len(owners)*len(classes) {
		t.Fatal("unexpected catalog cardinality")
	}
	for _, owner := range owners {
		for _, class := range classes {
			if !slices.Contains(catalog, CoverageCategory{owner, class}) {
				t.Fatalf("missing %s/%s", owner, class)
			}
		}
	}

	inventory, manifest, results := coverageFixture(t)
	inventory.Copies[0] = InventoryCopy{}
	manifest.ExpectedCopies(4)[1] = CoverageBinding{}
	catalog[0] = CoverageCategory{}
	slices.Reverse(results)
	report := ReconcileCoverage(manifest, 4, results)
	if !report.Reconciled || len(report.Terminal) != len(results) || len(report.Pending) != 0 ||
		len(report.PendingCategories) != 0 || report.Terminal[coverageRef(2)] != CoverageRefused ||
		report.Terminal[coverageRef(3)] != CoverageNotApplicable {
		t.Fatal("valid inventory and evidence failed to reconcile")
	}
}

func TestCoverageOmissionsAndVersions(t *testing.T) {
	inventory, manifest, results := coverageFixture(t)
	last := results[len(results)-1].Binding.Copy
	report := ReconcileCoverage(manifest, 4, results[:len(results)-1])
	if report.Reconciled || !slices.Equal(report.Pending, []privacy.Ref{last.Key}) ||
		!slices.Equal(report.PendingCategories, []CoverageCategory{last.Category}) ||
		len(report.Terminal) != len(results)-1 {
		t.Fatal("partial result hid an expected copy")
	}

	inventory.Copies = slices.DeleteFunc(inventory.Copies, func(copy InventoryCopy) bool {
		return copy.Category.Owner == "payment-receipts" || copy.Category == (CoverageCategory{"identity", "log"})
	})
	partial, err := BuildCoverageManifest(inventory.RequestID, inventory.Right, 3, inventory)
	if err != nil {
		t.Fatal(err)
	}
	partialResults := slices.DeleteFunc(slices.Clone(results), func(result CoverageResult) bool {
		category := result.Binding.Copy.Category
		return category.Owner == "payment-receipts" || category == (CoverageCategory{"identity", "log"})
	})
	for _, candidates := range [][]CoverageResult{partialResults, results} {
		report = ReconcileCoverage(partial, 4, candidates)
		if report.Reconciled || len(report.PendingCategories) != 8 || len(report.Terminal) != len(partialResults) {
			t.Fatal("adapter results supplied coverage for an unknown owner or class")
		}
	}
	for _, responseVersion := range []uint64{0, 5} {
		report = ReconcileCoverage(manifest, responseVersion, results)
		if report.Reconciled || len(report.Terminal) != 0 || len(report.Pending) != len(results) {
			t.Fatal("stale response accredited")
		}
	}
	expanded, err := BuildCoverageManifest(inventory.RequestID, inventory.Right, 4, inventory)
	if err != nil || len(ReconcileCoverage(expanded, 4, results).Terminal) != 0 {
		t.Fatal("old manifest results carried forward")
	}
	if !ReconcileCoverage(manifest, 4, results).Reconciled {
		t.Fatal("new manifest changed the historical snapshot")
	}
}

func TestCoverageRejectsInvalidInventory(t *testing.T) {
	for name, change := range map[string]func(*ApprovedInventory){
		"request":                func(i *ApprovedInventory) { i.RequestID = coverageRef(999) },
		"right":                  func(i *ApprovedInventory) { i.Right = "unknown" },
		"version":                func(i *ApprovedInventory) { i.Version = 0 },
		"zero copy version":      func(i *ApprovedInventory) { i.Copies[0].Version = 0 },
		"zero exclusion version": func(i *ApprovedInventory) { i.Copies[1].Version = 0 },
		"duplicate key":          func(i *ApprovedInventory) { i.Copies[1].Key = i.Copies[0].Key },
		"invalid key":            func(i *ApprovedInventory) { i.Copies[0].Key = "" },
		"unknown class":          func(i *ApprovedInventory) { i.Copies[0].Category.Class = "unknown" },
		"unknown owner":          func(i *ApprovedInventory) { i.Copies[0].Category.Owner = "unknown" },
		"mixed applicability":    func(i *ApprovedInventory) { i.Copies[0].NoApplicableCopies = true },
	} {
		t.Run(name, func(t *testing.T) {
			inventory, _, _ := coverageFixture(t)
			requestID, right := inventory.RequestID, inventory.Right
			change(&inventory)
			manifest, err := BuildCoverageManifest(requestID, right, 3, inventory)
			if !errors.Is(err, privacy.Conflict) || ReconcileCoverage(manifest, 4, nil).Reconciled {
				t.Fatal("invalid inventory accepted")
			}
		})
	}
}

func TestCoverageRejectsUnaccreditedResults(t *testing.T) {
	for name, change := range map[string]func(*CoverageResult){
		"request":                     func(r *CoverageResult) { r.Binding.RequestID = coverageRef(999) },
		"right":                       func(r *CoverageResult) { r.Binding.Right = privacy.Portability },
		"inventory":                   func(r *CoverageResult) { r.Binding.InventoryVersion-- },
		"manifest":                    func(r *CoverageResult) { r.Binding.ManifestVersion-- },
		"response":                    func(r *CoverageResult) { r.Binding.ResponseVersion-- },
		"owner":                       func(r *CoverageResult) { r.Binding.Copy.Category.Owner = "identity" },
		"copy class":                  func(r *CoverageResult) { r.Binding.Copy.Category.Class = "archive" },
		"stale copy version":          func(r *CoverageResult) { r.Binding.Copy.Version-- },
		"zero result copy version":    func(r *CoverageResult) { r.Binding.Copy.Version = 0 },
		"evidence copy":               func(r *CoverageResult) { r.Evidence.Binding.Copy.Key = coverageRef(999) },
		"stale evidence copy version": func(r *CoverageResult) { r.Evidence.Binding.Copy.Version-- },
		"zero evidence copy version":  func(r *CoverageResult) { r.Evidence.Binding.Copy.Version = 0 },
		"evidence version":            func(r *CoverageResult) { r.Evidence.Binding.ResponseVersion-- },
		"evidence reference":          func(r *CoverageResult) { r.Evidence.Ref = coverageRef(999) },
		"missing evidence":            func(r *CoverageResult) { r.Evidence = CoverageEvidence{} },
		"missing justification":       func(r *CoverageResult) { r.Evidence.Justification = " " },
		"mismatched status":           func(r *CoverageResult) { r.Evidence.Status = CoverageRefused },
		"failed":                      func(r *CoverageResult) { r.Status, r.Evidence.Status = CoverageFailed, CoverageFailed },
		"pending":                     func(r *CoverageResult) { r.Status, r.Evidence.Status = CoveragePending, CoveragePending },
		"invalid status":              func(r *CoverageResult) { r.Status, r.Evidence.Status = "UNKNOWN", "UNKNOWN" },
		"applied to exclusion":        func(r *CoverageResult) { r.Status, r.Evidence.Status = CoverageApplied, CoverageApplied },
	} {
		t.Run(name, func(t *testing.T) {
			_, manifest, results := coverageFixture(t)
			key := results[1].Binding.Copy.Key
			change(&results[1])
			report := ReconcileCoverage(manifest, 4, results)
			if report.Reconciled || !slices.Equal(report.Pending, []privacy.Ref{key}) || len(report.Terminal) != len(results)-1 {
				t.Fatal("invalid result accredited")
			}
		})
	}
}

func TestCoverageRejectsDuplicateAndUnexpectedResults(t *testing.T) {
	_, manifest, results := coverageFixture(t)
	report := ReconcileCoverage(manifest, 4, append(slices.Clone(results), results[0]))
	if report.Reconciled || !slices.Equal(report.Pending, []privacy.Ref{results[0].Binding.Copy.Key}) {
		t.Fatal("duplicate result accredited")
	}
	foreign := results[0]
	foreign.Binding.Copy.Key = coverageRef(999)
	foreign.Binding.RequestID = coverageRef(998)
	report = ReconcileCoverage(manifest, 4, append(slices.Clone(results), foreign))
	if report.Reconciled || len(report.Terminal) != len(results) {
		t.Fatal("unexpected result did not block full reconciliation")
	}
	results[1].Evidence.Ref, results[1].EvidenceRef = results[0].EvidenceRef, results[0].EvidenceRef
	report = ReconcileCoverage(manifest, 4, results)
	if report.Reconciled || len(report.Pending) != 2 {
		t.Fatal("reused evidence accredited")
	}
}
