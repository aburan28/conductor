package db

import (
	"errors"
	"strings"
	"testing"

	"github.com/aburan28/conductor/internal/domain"
)

// Clients name a project by its slug and a task by its ref, so the id lookups are tried
// first and miss on nearly every request. A value that cannot be a UUID is answered as not
// found without a query: the alternative is a failed cast in the database on each one, which
// is a wasted round trip and an ERROR line with the whole statement in the database log.
func TestIdLookupsAnswerRefsWithoutAQuery(t *testing.T) {
	f := newFixture(t)
	task := f.newTask(t, "Looked up by ref")

	acquires := f.store.pool.Stat().AcquireCount()
	if _, err := f.store.GetProject(f.ctx, f.project.Slug); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetProject(slug) = %v, want not found", err)
	}
	if _, err := f.store.GetTask(f.ctx, task.Ref); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetTask(ref) = %v, want not found", err)
	}
	if _, err := f.store.GetTask(f.ctx, ""); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("GetTask(\"\") = %v, want not found", err)
	}
	if got := f.store.pool.Stat().AcquireCount(); got != acquires {
		t.Errorf("the lookups reached the database: pool acquisitions went from %d to %d", acquires, got)
	}

	// Real ids still resolve, in either case.
	if p, err := f.store.GetProject(f.ctx, f.project.ID); err != nil || p.ID != f.project.ID {
		t.Errorf("GetProject(id) = %v %s, want the project", err, p.ID)
	}
	if got, err := f.store.GetTask(f.ctx, task.ID); err != nil || got.ID != task.ID {
		t.Errorf("GetTask(id) = %v %s, want the task", err, got.ID)
	}
	upper := domain.ID(strings.ToUpper(string(task.ID)))
	if got, err := f.store.GetTask(f.ctx, upper); err != nil || got.ID != task.ID {
		t.Errorf("GetTask(upper-case id) = %v %s, want the task", err, got.ID)
	}
}
