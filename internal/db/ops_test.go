package db

import (
	"testing"
	"time"

	"github.com/aburan28/conductor/internal/domain"
)

// The scanner resolves an edge as soon as the conflict is gone from its graph, and nothing
// else ever deleted one, so conflict_edges only grew. Retention drops those once they are
// old, in bounded batches, and nothing that records a decision.
func TestPruneDropsOldMachineResolvedConflictEdgesOnly(t *testing.T) {
	f := newFixture(t)
	a, b, c, d, e := f.newTask(t, "a"), f.newTask(t, "b"), f.newTask(t, "c"), f.newTask(t, "d"), f.newTask(t, "e")
	edge := func(x, y domain.Task) domain.ConflictEdge {
		return domain.ConflictEdge{ProjectID: f.project.ID, TaskA: x.ID, TaskB: y.ID, Severity: domain.SeverityLow,
			Suggestion: domain.OutcomeSuggestSplit, Weight: 0.5,
			Detail: domain.ConflictDetail{SharedPaths: []string{"internal/x.go"}, Reason: "both changed",
				TaskARef: x.Ref, TaskBRef: y.Ref}}
	}
	replace := func(edges ...domain.ConflictEdge) {
		t.Helper()
		if err := f.store.ReplaceConflictsOfKind(f.ctx, f.project.ID, domain.ConflictMergeRisk, edges); err != nil {
			t.Fatal(err)
		}
	}
	openID := func(x, y domain.Task) domain.ID {
		t.Helper()
		var id domain.ID
		// The store orders each pair (task_a < task_b), so either direction may be stored.
		if err := f.store.pool.QueryRow(f.ctx, `SELECT id::text FROM conflict_edges
			WHERE project_id = $1::uuid AND kind = $2
			  AND ((task_a = $3::uuid AND task_b = $4::uuid) OR (task_a = $4::uuid AND task_b = $3::uuid))
			  AND state = 'open'`, f.project.ID, domain.ConflictMergeRisk, x.ID, y.ID).Scan(&id); err != nil {
			t.Fatalf("open edge %s/%s: %v", x.Ref, y.Ref, err)
		}
		return id
	}
	age := func(id domain.ID, days int) {
		t.Helper()
		if _, err := f.store.pool.Exec(f.ctx,
			`UPDATE conflict_edges SET resolved_at = now() - make_interval(days => $2) WHERE id = $1::uuid`, id, days); err != nil {
			t.Fatal(err)
		}
	}
	// left reports which of ids still exist.
	left := func(ids ...domain.ID) []domain.ID {
		t.Helper()
		wanted := make([]string, len(ids))
		for i, id := range ids {
			wanted[i] = string(id)
		}
		rows, err := f.store.pool.Query(f.ctx, `SELECT id::text FROM conflict_edges
			WHERE project_id = $2::uuid AND id = ANY($1::uuid[])`, wanted, f.project.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []domain.ID
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, domain.ID(id))
		}
		return out
	}

	replace(edge(a, b), edge(b, c), edge(a, c), edge(a, d), edge(a, e))
	stale, batched, recent, decided, dismissed := openID(a, b), openID(b, c), openID(a, c), openID(a, d), openID(a, e)
	if _, err := f.store.ResolveConflict(f.ctx, decided, "resolved", "both changes land", f.alice.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.ResolveConflict(f.ctx, dismissed, "ignored", "one file by design", f.alice.ID); err != nil {
		t.Fatal(err)
	}
	replace() // the scanner's own pass: every edge still open is resolved with nobody's name on it

	// A zero window keeps everything, as for every other kind of row.
	if report, err := f.store.Prune(f.ctx, RetentionPolicy{}); err != nil || report["conflict_edges"] != 0 {
		t.Fatalf("prune with no conflict window: report=%v err=%v", report, err)
	}
	age(stale, 40)
	age(batched, 40)
	age(recent, 5)
	age(decided, 400) // far past the window, and a person's decision: kept
	age(dismissed, 400)

	// Batches are bounded: one row per call at this size, whichever old one comes first.
	for i := 0; i < 2; i++ {
		report, err := f.store.Prune(f.ctx, RetentionPolicy{Conflicts: 30 * 24 * time.Hour, BatchSize: 1, MaxBatches: 1})
		if err != nil || report["conflict_edges"] != 1 {
			t.Fatalf("bounded pass %d: report=%v err=%v", i, report, err)
		}
	}
	if got := left(stale, batched); len(got) != 0 {
		t.Errorf("two bounded passes left an old scanner-resolved edge: %v", got)
	}
	if got := left(recent, decided, dismissed); len(got) != 3 {
		t.Errorf("retention deleted something it must keep; %d of 3 left", len(got))
	}

	// Nothing old is left, so a further pass deletes nothing.
	if report, err := f.store.Prune(f.ctx, RetentionPolicy{Conflicts: 30 * 24 * time.Hour}); err != nil || report["conflict_edges"] != 0 {
		t.Errorf("prune with nothing to delete: report=%v err=%v", report, err)
	}
}
