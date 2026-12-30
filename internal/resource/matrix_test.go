package resource

import (
	"testing"

	"github.com/aburan28/conductor/internal/domain"
)

// TestMatrixMatchesDesign walks the full 5x5 table from DESIGN.md §11.3. Cells the design
// marks "by policy" are asserted against the default policy.
//
// Every cell that read "block" before now reads "coordinate": the overlap is detected
// identically, and the consequence is a coordination channel rather than a refusal. A
// project that needs a refusal sets the cell in .conductor/policies.yaml; see
// TestEveryContestedCellIsPolicyConfigurable.
func TestMatrixMatchesDesign(t *testing.T) {
	read := domain.ModeReadShared
	write := domain.ModeWriteExclusive
	review := domain.ModeReviewShared
	spec := domain.ModeSpeculativeWrite
	prot := domain.ModeProtectedExclusive

	allow := domain.OutcomeAllow
	warn := domain.OutcomeAllowWithWarning
	coord := domain.OutcomeCoordinate

	cases := []struct {
		existing, requested domain.ReservationMode
		want                domain.Outcome
	}{
		// Existing: read
		{read, read, allow}, {read, write, warn}, {read, review, allow},
		{read, spec, warn}, {read, prot, coord},
		// Existing: write
		{write, read, warn}, {write, write, coord}, {write, review, allow},
		{write, spec, warn}, {write, prot, coord},
		// Existing: review
		{review, read, allow}, {review, write, allow}, {review, review, allow},
		{review, spec, allow}, {review, prot, coord},
		// Existing: speculative write
		{spec, read, warn}, {spec, write, warn}, {spec, review, allow},
		{spec, prot, coord},
		// Existing: protected
		{prot, read, coord}, {prot, write, coord}, {prot, review, coord},
		{prot, spec, coord}, {prot, prot, coord},
	}

	p := DefaultPolicy()
	for _, tc := range cases {
		got := Decide(Holder{Mode: tc.existing}, Holder{Mode: tc.requested}, p)
		if got != tc.want {
			t.Errorf("Decide(existing=%s, requested=%s) = %s, want %s",
				tc.existing, tc.requested, got, tc.want)
		}
	}
}

// No default cell refuses. This is the property the change is for, and it is asserted
// directly rather than inferred from the table above, so that adding a mode cannot
// reintroduce a compiled-in block without failing here.
func TestNoDefaultCellBlocks(t *testing.T) {
	p := DefaultPolicy()
	for _, existing := range domain.AllReservationModes {
		for _, requested := range domain.AllReservationModes {
			got := Decide(Holder{Mode: existing}, Holder{Mode: requested}, p)
			if got.Blocks() {
				t.Errorf("Decide(existing=%s, requested=%s) = %s, which blocks; "+
					"no default cell may refuse", existing, requested, got)
			}
		}
	}
}

// Two speculative writes are the one legal pair of overlapping writers, and only when both
// declare an alternative group (DESIGN.md §11.2, §11.3).
func TestSpeculativeAlternatives(t *testing.T) {
	p := DefaultPolicy()

	got := Decide(
		Holder{Mode: domain.ModeSpeculativeWrite, AlternativeGroup: "alt-a"},
		Holder{Mode: domain.ModeSpeculativeWrite, AlternativeGroup: "alt-b"},
		p,
	)
	if got != domain.OutcomeAllow {
		t.Errorf("declared alternatives = %s, want allow", got)
	}

	got = Decide(
		Holder{Mode: domain.ModeSpeculativeWrite},
		Holder{Mode: domain.ModeSpeculativeWrite},
		p,
	)
	if got != domain.OutcomeAllowWithWarning {
		t.Errorf("undeclared alternatives = %s, want allow_with_warning", got)
	}
}

// Every contested cell is policy-configurable, in both directions.
//
// protected-vs-write used to be unconditional: no policy could loosen it. It is a knob now,
// because the engine no longer refuses anything by default and a cell the matrix cannot
// express is a cell an operator cannot audit. The safety it used to provide is still
// available — it is opt-in rather than compiled in — and this test is what guarantees the
// opt-in actually works.
func TestEveryContestedCellIsPolicyConfigurable(t *testing.T) {
	strict := Policy{
		WriteWrite:          domain.OutcomeBlockConflict,
		ReadWrite:           domain.OutcomeBlockConflict,
		ProtectedVsNonWrite: domain.OutcomeBlockConflict,
		SpeculativeVsWrite:  domain.OutcomeBlockConflict,
		ProtectedVsWrite:    domain.OutcomeBlockConflict,
	}
	strictCases := []struct{ existing, requested domain.ReservationMode }{
		{domain.ModeProtectedExclusive, domain.ModeWriteExclusive},
		{domain.ModeProtectedExclusive, domain.ModeProtectedExclusive},
		{domain.ModeProtectedExclusive, domain.ModeReadShared},
		{domain.ModeWriteExclusive, domain.ModeWriteExclusive},
		{domain.ModeWriteExclusive, domain.ModeReadShared},
		{domain.ModeSpeculativeWrite, domain.ModeWriteExclusive},
	}
	for _, tc := range strictCases {
		got := Decide(Holder{Mode: tc.existing}, Holder{Mode: tc.requested}, strict)
		if got != domain.OutcomeBlockConflict {
			t.Errorf("strict policy Decide(existing=%s, requested=%s) = %s, want block_conflict",
				tc.existing, tc.requested, got)
		}
	}

	loose := Policy{
		WriteWrite:          domain.OutcomeAllow,
		ReadWrite:           domain.OutcomeAllow,
		ProtectedVsNonWrite: domain.OutcomeAllow,
		SpeculativeVsWrite:  domain.OutcomeAllow,
		ProtectedVsWrite:    domain.OutcomeAllow,
	}
	for _, tc := range strictCases {
		got := Decide(Holder{Mode: tc.existing}, Holder{Mode: tc.requested}, loose)
		if got != domain.OutcomeAllow {
			t.Errorf("loose policy Decide(existing=%s, requested=%s) = %s, want allow",
				tc.existing, tc.requested, got)
		}
	}
}

func TestZeroPolicyUsesDefaults(t *testing.T) {
	got := Decide(
		Holder{Mode: domain.ModeWriteExclusive},
		Holder{Mode: domain.ModeWriteExclusive},
		Policy{},
	)
	if got != domain.OutcomeCoordinate {
		t.Errorf("zero policy write/write = %s, want coordinate", got)
	}
}

// Not refusing an overlap must not make it look smaller on the conflict radar, which ranks
// by severity. A coordinate outcome carries exactly the severity block_conflict carried.
func TestCoordinateKeepsBlockSeverity(t *testing.T) {
	if got := SeverityFor(domain.OutcomeCoordinate,
		domain.ModeWriteExclusive, domain.ModeWriteExclusive); got != domain.SeverityHigh {
		t.Errorf("coordinate write/write severity = %s, want high", got)
	}
	if got := SeverityFor(domain.OutcomeCoordinate,
		domain.ModeProtectedExclusive, domain.ModeWriteExclusive); got != domain.SeverityCritical {
		t.Errorf("coordinate protected severity = %s, want critical", got)
	}
}

// Coordinate is refined into join / split / wait exactly as a block was, so the advice
// survived the change.
func TestSuggestionRefinesCoordinate(t *testing.T) {
	if got := Suggestion(domain.OutcomeCoordinate, 0.9, 0); got != domain.OutcomeSuggestJoin {
		t.Errorf("mostly shared = %s, want suggest_join", got)
	}
	if got := Suggestion(domain.OutcomeCoordinate, 0.2, 0); got != domain.OutcomeSuggestSplit {
		t.Errorf("partly shared = %s, want suggest_split", got)
	}
	if got := Suggestion(domain.OutcomeCoordinate, 0.9, 1); got != domain.OutcomeSuggestWait {
		t.Errorf("dependency ordering = %s, want suggest_wait", got)
	}
}

func TestSeverityEscalatesForProtected(t *testing.T) {
	if got := SeverityFor(domain.OutcomeBlockConflict, domain.ModeWriteExclusive, domain.ModeWriteExclusive); got != domain.SeverityHigh {
		t.Errorf("write/write severity = %s, want high", got)
	}
	if got := SeverityFor(domain.OutcomeBlockConflict, domain.ModeProtectedExclusive, domain.ModeWriteExclusive); got != domain.SeverityCritical {
		t.Errorf("protected severity = %s, want critical", got)
	}
}

func TestSuggestion(t *testing.T) {
	cases := []struct {
		outcome domain.Outcome
		ratio   float64
		depDir  int
		want    domain.Outcome
	}{
		{domain.OutcomeAllow, 0.9, 0, domain.OutcomeAllow},               // non-blocking passes through
		{domain.OutcomeBlockConflict, 0.9, 0, domain.OutcomeSuggestJoin}, // same territory: join
		{domain.OutcomeBlockConflict, 0.3, 0, domain.OutcomeSuggestSplit},
		{domain.OutcomeBlockConflict, 0.9, 1, domain.OutcomeSuggestWait}, // ordering wins over ratio
		{domain.OutcomeBlockConflict, 0, 0, domain.OutcomeBlockConflict},
	}
	for _, tc := range cases {
		if got := Suggestion(tc.outcome, tc.ratio, tc.depDir); got != tc.want {
			t.Errorf("Suggestion(%s, %.1f, %d) = %s, want %s",
				tc.outcome, tc.ratio, tc.depDir, got, tc.want)
		}
	}
}
