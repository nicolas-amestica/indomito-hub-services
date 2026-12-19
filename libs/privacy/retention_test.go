package privacy

import (
	"testing"
	"time"
)

func TestRetentionClassification(t *testing.T) {
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	copy := RetentionCopy{
		ID: ref(), Owner: ref(), Trigger: ref(), Domain: DomainPrivacy,
		Version: 1, Shape: ScalarCopy, TriggeredAt: now.Add(-time.Hour),
	}
	policy := RetentionPolicy{
		Version: 1, Domain: copy.Domain, Owner: copy.Owner, Trigger: copy.Trigger,
		Purpose: ref(), Basis: ref(), Approval: ref(), Disposition: Block,
		Copies: []Ref{copy.ID}, Duration: time.Hour,
	}
	holds := HoldSnapshot{Copy: copy.ID, CopyVersion: copy.Version, Revision: 1, Complete: true}
	check := func(t *testing.T, copy RetentionCopy, schema CopySchema, allowed bool) {
		t.Helper()
		policy.Category = copy.Category
		policy.Schemas = map[Ref]CopySchema{copy.ID: schema}
		want := ReviewRequired
		if allowed {
			want = DryRunCandidate
		}
		if got := ReviewRetention(now, copy, policy, holds, 1, nil); got != want {
			t.Errorf("%s: copy %q/%q, fields %v: got %s, want %s",
				copy.Category, copy.Kind, copy.Classification, copy.Fields, got, want)
		}
	}
	first, second := ref(), ref()

	// El orden de casos corresponde a PUBLIC, INTERNAL, PERSONAL y RESTRICTED.
	levels := []Classification{Public, InternalData, Personal, Restricted, "", "UNKNOWN"}
	kinds := []struct {
		kind         DataKind
		firstAllowed int
	}{
		{NonPersonalData, 0}, {PersonalData, 2}, {SensitiveData, 3}, {HealthData, 3},
		{MinorData, 3}, {RepresentationData, 3}, {EvidenceData, 3}, {FinancialData, 3},
		{CredentialData, 3}, {"", 4}, {"UNKNOWN", 4},
	}
	categories := []struct {
		category   Category
		restricted bool
	}{
		{"contracts", false}, {"passengers", false}, {"guardian-authority", true},
		{"payment-confirmed", true}, {"tax-documents", true}, {"payment-attempts", true},
		{"receipts", true}, {"refunds", true}, {"inbox", false}, {"ai-context", false},
		{"logs", false}, {"backups", false}, {"privacy-evidence", true},
		{"meet-calendar", false}, {"health", true}, {"identity", false},
	}
	for _, category := range categories {
		t.Run(string(category.category), func(t *testing.T) {
			for _, kind := range kinds {
				for copyIndex, classification := range levels {
					candidate := copy
					candidate.Category = category.category
					candidate.Kind = kind.kind
					candidate.Classification = classification
					copyAllowed := copyIndex < 4 && copyIndex >= kind.firstAllowed &&
						(!category.restricted || classification == Restricted)
					check(t, candidate, CopySchema{Shape: ScalarCopy, Kind: kind.kind}, copyAllowed)

					candidate.Kind = NonPersonalData
					candidate.Shape = CompositeCopy
					schema := CopySchema{Shape: CompositeCopy, Kind: NonPersonalData, Fields: map[Ref]DataKind{
						first: NonPersonalData, second: kind.kind,
					}}
					for fieldIndex, fieldClass := range levels {
						candidate.Fields = []FieldClassification{
							{ID: first, Kind: NonPersonalData, Classification: Public},
							{ID: second, Kind: kind.kind, Classification: fieldClass},
						}
						fieldAllowed := copyIndex < 4 && fieldIndex <= copyIndex &&
							fieldIndex >= kind.firstAllowed &&
							(!category.restricted || classification == Restricted)
						check(t, candidate, schema, fieldAllowed)
					}
				}
			}
		})
	}
	copy.Category, copy.Kind, copy.Classification = "unknown", CredentialData, Restricted
	check(t, copy, CopySchema{Shape: ScalarCopy, Kind: CredentialData}, false)
}

func TestRetentionFieldInventory(t *testing.T) {
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	first := FieldClassification{ID: ref(), Kind: PersonalData, Classification: Personal}
	second := FieldClassification{ID: ref(), Kind: CredentialData, Classification: Restricted}
	unknown := FieldClassification{ID: ref(), Kind: PersonalData, Classification: Personal}
	relabeled := FieldClassification{ID: second.ID, Kind: PersonalData, Classification: Personal}
	copy := RetentionCopy{
		ID: ref(), Owner: ref(), Trigger: ref(), Domain: DomainPrivacy, Category: "logs",
		Version: 1, Classification: Restricted, Kind: NonPersonalData, TriggeredAt: now.Add(-time.Hour),
	}
	policy := RetentionPolicy{
		Version: 1, Domain: copy.Domain, Category: copy.Category, Owner: copy.Owner, Trigger: copy.Trigger,
		Purpose: ref(), Basis: ref(), Approval: ref(), Disposition: Block,
		Copies: []Ref{copy.ID}, Duration: time.Hour,
	}
	holds := HoldSnapshot{Copy: copy.ID, CopyVersion: copy.Version, Revision: 1, Complete: true}
	scalar := CopySchema{Shape: ScalarCopy, Kind: NonPersonalData}
	composite := CopySchema{Shape: CompositeCopy, Kind: NonPersonalData, Fields: map[Ref]DataKind{first.ID: PersonalData, second.ID: CredentialData}}
	restrictedScalar, restrictedComposite := scalar, composite
	restrictedScalar.Kind, restrictedComposite.Kind = CredentialData, CredentialData
	for _, tc := range []struct {
		name   string
		shape  CopyShape
		fields []FieldClassification
		schema CopySchema
		want   RetentionDecision
	}{
		{"scalar", ScalarCopy, nil, scalar, DryRunCandidate},
		{"complete unordered", CompositeCopy, []FieldClassification{second, first}, composite, DryRunCandidate},
		{"relabeled scalar", ScalarCopy, nil, restrictedScalar, ReviewRequired},
		{"relabeled composite", CompositeCopy, []FieldClassification{second, first}, restrictedComposite, ReviewRequired},
		{"missing schema", ScalarCopy, nil, CopySchema{}, ReviewRequired},
		{"missing shape", "", nil, scalar, ReviewRequired},
		{"scalar with fields", ScalarCopy, []FieldClassification{first}, scalar, ReviewRequired},
		{"composite presented as scalar", ScalarCopy, nil, composite, ReviewRequired},
		{"empty composite schema", CompositeCopy, nil, CopySchema{Shape: CompositeCopy, Kind: NonPersonalData}, ReviewRequired},
		{"empty inventory", CompositeCopy, nil, composite, ReviewRequired},
		{"partial", CompositeCopy, []FieldClassification{first}, composite, ReviewRequired},
		{"duplicate", CompositeCopy, []FieldClassification{first, first}, composite, ReviewRequired},
		{"unknown", CompositeCopy, []FieldClassification{first, unknown}, composite, ReviewRequired},
		{"extra", CompositeCopy, []FieldClassification{first, second, unknown}, composite, ReviewRequired},
		{"relabeled credential", CompositeCopy, []FieldClassification{first, relabeled}, composite, ReviewRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy.Shape, copy.Fields = tc.shape, tc.fields
			policy.Schemas = map[Ref]CopySchema{copy.ID: tc.schema}
			if got := ReviewRetention(now, copy, policy, holds, 1, nil); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestRetentionCopyInventory(t *testing.T) {
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	copy := RetentionCopy{
		ID: ref(), Owner: ref(), Trigger: ref(), Domain: DomainPrivacy, Category: "logs",
		Version: 1, Classification: Personal, Kind: PersonalData, Shape: ScalarCopy,
		TriggeredAt: now.Add(-time.Hour),
	}
	other, foreign, field := ref(), ref(), ref()
	scalar := CopySchema{Shape: ScalarCopy, Kind: PersonalData}
	composite := CopySchema{Shape: CompositeCopy, Kind: EvidenceData, Fields: map[Ref]DataKind{field: EvidenceData}}
	holds := HoldSnapshot{Copy: copy.ID, CopyVersion: copy.Version, Revision: 1, Complete: true}
	for _, tc := range []struct {
		name    string
		copies  []Ref
		schemas map[Ref]CopySchema
		want    RetentionDecision
	}{
		{"complete", []Ref{other, copy.ID}, map[Ref]CopySchema{copy.ID: scalar, other: composite}, DryRunCandidate},
		{"empty", nil, nil, ReviewRequired},
		{"missing schema", []Ref{copy.ID, other}, map[Ref]CopySchema{copy.ID: scalar}, ReviewRequired},
		{"foreign schema", []Ref{copy.ID, other}, map[Ref]CopySchema{copy.ID: scalar, foreign: composite}, ReviewRequired},
		{"extra schema", []Ref{copy.ID}, map[Ref]CopySchema{copy.ID: scalar, other: composite}, ReviewRequired},
		{"duplicate copy", []Ref{copy.ID, copy.ID}, map[Ref]CopySchema{copy.ID: scalar, other: composite}, ReviewRequired},
		{"missing evaluated copy", []Ref{other}, map[Ref]CopySchema{other: composite}, ReviewRequired},
		{"invalid copy ref", []Ref{copy.ID, ""}, map[Ref]CopySchema{copy.ID: scalar, "": composite}, ReviewRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := RetentionPolicy{
				Version: 1, Domain: copy.Domain, Category: copy.Category, Owner: copy.Owner, Trigger: copy.Trigger,
				Purpose: ref(), Basis: ref(), Approval: ref(), Disposition: Block, Duration: time.Hour,
				Copies: tc.copies, Schemas: tc.schemas,
			}
			if got := ReviewRetention(now, copy, policy, holds, 1, nil); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		schema CopySchema
	}{
		{"unknown copy shape", CopySchema{Shape: "UNKNOWN", Kind: PersonalData}},
		{"missing scalar kind", CopySchema{Shape: ScalarCopy}},
		{"unknown composite kind", CopySchema{Shape: CompositeCopy, Kind: "UNKNOWN", Fields: composite.Fields}},
		{"scalar with fields", CopySchema{Shape: ScalarCopy, Kind: PersonalData, Fields: composite.Fields}},
		{"empty composite", CopySchema{Shape: CompositeCopy, Kind: EvidenceData}},
		{"invalid field ref", CopySchema{Shape: CompositeCopy, Kind: EvidenceData, Fields: map[Ref]DataKind{"": EvidenceData}}},
		{"unknown field kind", CopySchema{Shape: CompositeCopy, Kind: EvidenceData, Fields: map[Ref]DataKind{field: "UNKNOWN"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := RetentionPolicy{
				Version: 1, Domain: copy.Domain, Category: copy.Category, Owner: copy.Owner, Trigger: copy.Trigger,
				Purpose: ref(), Basis: ref(), Approval: ref(), Disposition: Block, Duration: time.Hour,
				Copies: []Ref{copy.ID, other}, Schemas: map[Ref]CopySchema{copy.ID: scalar, other: tc.schema},
			}
			if got := ReviewRetention(now, copy, policy, holds, 1, nil); got != ReviewRequired {
				t.Fatalf("invalid schema for another copy: got %s", got)
			}
		})
	}
}
