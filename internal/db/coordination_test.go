package db

import (
	"strings"
	"testing"

	"github.com/aburan28/conductor/internal/domain"
)

func (f *fixture) openChannel(t *testing.T, key string, resources []string, members ...CoordinationMemberParams) (domain.CoordinationChannel, bool) {
	t.Helper()
	ch, created, err := f.store.OpenCoordination(f.ctx, OpenCoordinationParams{
		OrganizationID: f.org.ID,
		ProjectID:      f.project.ID,
		OverlapKey:     key,
		Topic:          strings.Join(resources, ", "),
		Reason:         domain.OutcomeCoordinate,
		Resources:      resources,
		OpenedBy:       f.alice.ID,
		Members:        members,
		OpeningNote:    "opened by the test",
	})
	if err != nil {
		t.Fatalf("OpenCoordination: %v", err)
	}
	return ch, created
}

// The property the whole feature rests on: an agent that re-runs its check in a loop must
// land on one channel, not a new one per poll.
func TestOpenCoordinationIsIdempotent(t *testing.T) {
	f := newFixture(t)
	holder := f.newTask(t, "holds the router")
	arriving := f.newTask(t, "also wants the router")
	key := OverlapKeyFor("scope",
		[]domain.ID{holder.ID, arriving.ID}, []string{"dir:internal/router"})
	members := []CoordinationMemberParams{
		{TaskID: holder.ID, PrincipalID: f.alice.ID, Role: domain.RoleHolder},
		{TaskID: arriving.ID, PrincipalID: f.bob.ID, Role: domain.RoleArriving},
	}

	first, created := f.openChannel(t, key, []string{"dir:internal/router"}, members...)
	if !created {
		t.Fatal("first open did not create the channel")
	}
	if first.Ref == "" {
		t.Error("channel has no ref")
	}

	for i := 0; i < 5; i++ {
		again, created := f.openChannel(t, key, []string{"dir:internal/router"}, members...)
		if created {
			t.Fatalf("poll %d created a second channel", i)
		}
		if again.ID != first.ID {
			t.Fatalf("poll %d landed on %s, want %s", i, again.ID, first.ID)
		}
		if len(again.Members) != 2 {
			t.Fatalf("poll %d has %d members, want 2", i, len(again.Members))
		}
	}

	// And the opening note is written once, not once per poll.
	list, err := f.store.GetCoordination(f.ctx, f.project.ID, first.Ref, f.alice.ID)
	if err != nil {
		t.Fatalf("GetCoordination: %v", err)
	}
	if n := len(list.Messages); n != 1 {
		t.Errorf("%d messages after 6 opens, want 1 (the opening note)", n)
	}
}

// Whoever checks first must not get a different room from whoever checks second.
func TestOverlapKeyIsOrderIndependent(t *testing.T) {
	a, b := domain.ID("11111111-1111-1111-1111-111111111111"), domain.ID("22222222-2222-2222-2222-222222222222")
	one := OverlapKeyFor("scope", []domain.ID{a, b}, []string{"path:x", "path:y"})
	two := OverlapKeyFor("scope", []domain.ID{b, a}, []string{"path:y", "path:x"})
	if one != two {
		t.Errorf("key depends on ordering: %s != %s", one, two)
	}
	// Different territory between the same pair is a different conversation.
	if other := OverlapKeyFor("scope", []domain.ID{a, b}, []string{"path:z"}); other == one {
		t.Error("different resources produced the same overlap key")
	}
	// So is a duplicate-intent overlap.
	if other := OverlapKeyFor("intent", []domain.ID{a, b}, nil); other == one {
		t.Error("a different overlap kind produced the same key")
	}
}

func TestPostAndReadCoordination(t *testing.T) {
	f := newFixture(t)
	holder := f.newTask(t, "holds")
	arriving := f.newTask(t, "arrives")
	ch, _ := f.openChannel(t, "k-post", []string{"path:a.go"},
		CoordinationMemberParams{TaskID: holder.ID, PrincipalID: f.alice.ID, Role: domain.RoleHolder},
		CoordinationMemberParams{TaskID: arriving.ID, PrincipalID: f.bob.ID, Role: domain.RoleArriving},
	)

	if _, err := f.store.PostCoordination(f.ctx, PostCoordinationParams{
		ChannelID: ch.ID, ProjectID: f.project.ID, PrincipalID: f.bob.ID,
		TaskID: arriving.ID, Kind: domain.KindFinding,
		Body: "the retry loop is in router.go, not dispatch.go",
	}); err != nil {
		t.Fatalf("PostCoordination: %v", err)
	}

	got, err := f.store.GetCoordination(f.ctx, f.project.ID, ch.Ref, f.alice.ID)
	if err != nil {
		t.Fatalf("GetCoordination: %v", err)
	}
	if len(got.Messages) != 2 {
		t.Fatalf("%d messages, want 2", len(got.Messages))
	}
	last := got.Messages[len(got.Messages)-1]
	if last.Kind != domain.KindFinding {
		t.Errorf("kind = %s, want finding", last.Kind)
	}
	if last.Handle != "bob" {
		t.Errorf("handle = %q, want bob", last.Handle)
	}
	if last.System {
		t.Error("a posted message is marked as written by Conductor")
	}
	if !got.Messages[0].System {
		t.Error("the opening note is not marked as written by Conductor")
	}
}

func TestPostCoordinationRejectsEmptyAndUnknownKind(t *testing.T) {
	f := newFixture(t)
	task := f.newTask(t, "solo")
	ch, _ := f.openChannel(t, "k-reject", []string{"path:b.go"},
		CoordinationMemberParams{TaskID: task.ID, PrincipalID: f.alice.ID, Role: domain.RoleHolder})

	if _, err := f.store.PostCoordination(f.ctx, PostCoordinationParams{
		ChannelID: ch.ID, ProjectID: f.project.ID, PrincipalID: f.alice.ID, Body: "   ",
	}); err == nil {
		t.Error("an empty message was accepted")
	}
	if _, err := f.store.PostCoordination(f.ctx, PostCoordinationParams{
		ChannelID: ch.ID, ProjectID: f.project.ID, PrincipalID: f.alice.ID,
		Kind: "transcript", Body: "…",
	}); err == nil {
		t.Error("an unknown message kind was accepted")
	}
}

// A channel's visibility is the narrowest of its members', so pairing a private task with a
// team one cannot turn the channel into a side door onto the private one.
func TestChannelTakesNarrowestMemberVisibility(t *testing.T) {
	f := newFixture(t)
	open := f.newTask(t, "open work")
	secret, err := f.store.CreateTask(f.ctx, CreateTaskParams{
		ProjectID: f.project.ID, CreatedBy: f.bob.ID, Title: "quiet work",
		Status: domain.TaskReady, Visibility: domain.VisibilityPrivate,
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	ch, _ := f.openChannel(t, "k-vis", []string{"path:c.go"},
		CoordinationMemberParams{TaskID: open.ID, PrincipalID: f.alice.ID, Role: domain.RoleHolder},
		CoordinationMemberParams{TaskID: secret.ID, PrincipalID: f.bob.ID, Role: domain.RoleArriving},
	)
	if ch.Visibility != domain.VisibilityPrivate {
		t.Errorf("channel visibility = %s, want private", ch.Visibility)
	}

	// Alice is not the private task's owner: she sees that it is there, and its ref, but
	// not its title.
	seen, err := f.store.GetCoordination(f.ctx, f.project.ID, ch.Ref, f.alice.ID)
	if err != nil {
		t.Fatalf("GetCoordination: %v", err)
	}
	for _, m := range seen.Members {
		if m.TaskID == secret.ID {
			if m.Title != "" {
				t.Errorf("private member title leaked to a non-owner: %q", m.Title)
			}
			if m.TaskRef == "" {
				t.Error("private member lost its ref; the overlap is no longer actionable")
			}
		}
	}
	// Its owner still sees it.
	owner, err := f.store.GetCoordination(f.ctx, f.project.ID, ch.Ref, f.bob.ID)
	if err != nil {
		t.Fatalf("GetCoordination: %v", err)
	}
	for _, m := range owner.Members {
		if m.TaskID == secret.ID && m.Title != "quiet work" {
			t.Errorf("owner sees title %q, want the real one", m.Title)
		}
	}
}

func TestCoordinationOnResourcesAndForTask(t *testing.T) {
	f := newFixture(t)
	holder := f.newTask(t, "holds")
	arriving := f.newTask(t, "arrives")
	ch, _ := f.openChannel(t, "k-find", []string{"dir:internal/api", "path:go.mod"},
		CoordinationMemberParams{TaskID: holder.ID, PrincipalID: f.alice.ID, Role: domain.RoleHolder},
		CoordinationMemberParams{TaskID: arriving.ID, PrincipalID: f.bob.ID, Role: domain.RoleArriving},
	)

	found, err := f.store.CoordinationOnResources(f.ctx, f.project.ID,
		[]string{"path:go.mod"}, f.alice.ID, 10)
	if err != nil {
		t.Fatalf("CoordinationOnResources: %v", err)
	}
	if len(found) != 1 || found[0].ID != ch.ID {
		t.Fatalf("lookup by resource returned %d channels, want the one we opened", len(found))
	}

	none, err := f.store.CoordinationOnResources(f.ctx, f.project.ID,
		[]string{"path:unrelated.go"}, f.alice.ID, 10)
	if err != nil {
		t.Fatalf("CoordinationOnResources: %v", err)
	}
	if len(none) != 0 {
		t.Errorf("unrelated resource matched %d channels", len(none))
	}

	mine, err := f.store.CoordinationForTask(f.ctx, arriving.ID, f.bob.ID)
	if err != nil {
		t.Fatalf("CoordinationForTask: %v", err)
	}
	if len(mine) != 1 || mine[0].ID != ch.ID {
		t.Errorf("task is party to %d channels, want 1", len(mine))
	}
}

// A channel exists because two efforts overlapped. When they no longer do, it should close
// itself rather than wait for somebody to tidy up.
func TestResolvedChannelsCloseThemselves(t *testing.T) {
	f := newFixture(t)
	holder := f.newTask(t, "holds")
	arriving := f.newTask(t, "arrives")
	ch, _ := f.openChannel(t, "k-close", []string{"path:d.go"},
		CoordinationMemberParams{TaskID: holder.ID, PrincipalID: f.alice.ID, Role: domain.RoleHolder},
		CoordinationMemberParams{TaskID: arriving.ID, PrincipalID: f.bob.ID, Role: domain.RoleArriving},
	)

	closed, err := f.store.CloseResolvedCoordination(f.ctx, f.project.ID)
	if err != nil {
		t.Fatalf("CloseResolvedCoordination: %v", err)
	}
	if len(closed) != 0 {
		t.Fatalf("closed %v while both tasks are live", closed)
	}

	// Cancelled rather than done: ready -> done is not a legal transition, and the point
	// here is only that the holder stopped being in flight.
	if _, err := f.store.UpdateTaskStatus(f.ctx, holder.ID, domain.TaskCancelled); err != nil {
		t.Fatalf("UpdateTaskStatus: %v", err)
	}

	closed, err = f.store.CloseResolvedCoordination(f.ctx, f.project.ID)
	if err != nil {
		t.Fatalf("CloseResolvedCoordination: %v", err)
	}
	if len(closed) != 1 || closed[0] != ch.Ref {
		t.Fatalf("closed %v, want [%s]", closed, ch.Ref)
	}

	after, err := f.store.GetCoordination(f.ctx, f.project.ID, ch.Ref, f.alice.ID)
	if err != nil {
		t.Fatalf("GetCoordination: %v", err)
	}
	if after.State != domain.CoordinationClosed {
		t.Errorf("state = %s, want closed", after.State)
	}
	// A closed channel takes no more messages.
	if _, err := f.store.PostCoordination(f.ctx, PostCoordinationParams{
		ChannelID: ch.ID, ProjectID: f.project.ID, PrincipalID: f.alice.ID, Body: "late",
	}); err == nil {
		t.Error("a closed channel accepted a message")
	}
}

// The same territory contested again later reopens the room rather than failing on the
// unique key or leaving a dead one in the way.
func TestClosedChannelReopensOnTheSameOverlap(t *testing.T) {
	f := newFixture(t)
	holder := f.newTask(t, "holds")
	arriving := f.newTask(t, "arrives")
	members := []CoordinationMemberParams{
		{TaskID: holder.ID, PrincipalID: f.alice.ID, Role: domain.RoleHolder},
		{TaskID: arriving.ID, PrincipalID: f.bob.ID, Role: domain.RoleArriving},
	}
	ch, _ := f.openChannel(t, "k-reopen", []string{"path:e.go"}, members...)

	if _, err := f.store.CloseCoordination(f.ctx, f.project.ID, ch.ID,
		domain.CoordinationClosed, "done"); err != nil {
		t.Fatalf("CloseCoordination: %v", err)
	}

	again, created := f.openChannel(t, "k-reopen", []string{"path:e.go"}, members...)
	if created {
		t.Error("reopening created a second channel")
	}
	if again.ID != ch.ID {
		t.Errorf("reopened %s, want %s", again.ID, ch.ID)
	}
	if again.State != domain.CoordinationOpen {
		t.Errorf("state = %s, want open", again.State)
	}
}

// A message is clamped the way every other caller-supplied summary is, so a channel cannot
// become the one field an agent pastes a transcript into.
func TestCoordinationMessageIsClamped(t *testing.T) {
	f := newFixture(t)
	task := f.newTask(t, "solo")
	ch, _ := f.openChannel(t, "k-clamp", []string{"path:f.go"},
		CoordinationMemberParams{TaskID: task.ID, PrincipalID: f.alice.ID, Role: domain.RoleHolder})

	msg, err := f.store.PostCoordination(f.ctx, PostCoordinationParams{
		ChannelID: ch.ID, ProjectID: f.project.ID, PrincipalID: f.alice.ID,
		Body: strings.Repeat("x", 10000),
	})
	if err != nil {
		t.Fatalf("PostCoordination: %v", err)
	}
	if len([]rune(msg.Body)) > 10000 {
		t.Errorf("message of %d runes was stored unclamped", len([]rune(msg.Body)))
	}
}
