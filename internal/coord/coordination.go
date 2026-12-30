package coord

import (
	"context"
	"log/slog"
	"sort"
	"strings"

	"github.com/aburan28/conductor/internal/db"
	"github.com/aburan28/conductor/internal/domain"
	"github.com/aburan28/conductor/internal/privacy"
)

// Coordination channels are the half of this change that does the work. Not refusing an
// overlap is, on its own, just a weaker Conductor: two agents editing the same file with
// nobody told is the failure the product exists to prevent. What makes it an improvement is
// that the moment of collision now produces a place for the two efforts to pool what they
// know, instead of producing a refusal that the loser routes around.
//
// Everything here is best effort. A channel that fails to open must never fail the claim it
// accompanies: the work is already authorized by the time we get here, and losing the
// channel costs coordination, while failing the claim costs the work.

// maxChannelsPerDecision bounds how many channels one check or claim opens. An agent
// declaring a wide directory scope can collide with many holders at once, and opening a
// room per holder would be worse than opening none.
const maxChannelsPerDecision = 3

// ensureCoordination opens or joins the channels implied by a decision, for a caller that
// now has a task of its own. It returns the channels to report back.
func (s *Service) ensureCoordination(
	ctx context.Context,
	c Caller,
	project domain.Project,
	taskID domain.ID,
	decision IntentDecision,
) []domain.CoordinationChannel {
	return s.EnsureCoordination(ctx, c, project, taskID,
		decision.Outcome, decision.Conflicts, decision.Duplicates)
}

// EnsureCoordination opens or joins the channels implied by an overlap, for a caller that
// has a task of its own. It is exported because a claim made straight through the task API,
// which never builds an IntentDecision, must open the same channels a start-work would.
func (s *Service) EnsureCoordination(
	ctx context.Context,
	c Caller,
	project domain.Project,
	taskID domain.ID,
	outcome domain.Outcome,
	conflicts []db.ScopeConflict,
	duplicates []db.DuplicateCandidate,
) []domain.CoordinationChannel {
	if taskID == "" || c.Principal.ID == "" {
		return nil
	}
	if !autoOpens(project.Config, outcome) {
		return nil
	}

	var out []domain.CoordinationChannel
	for _, grp := range groupConflicts(conflicts, c.Principal.ID) {
		if len(out) >= maxChannelsPerDecision {
			break
		}
		ch, ok := s.openOne(ctx, c, project, db.OpenCoordinationParams{
			OrganizationID: project.OrganizationID,
			ProjectID:      project.ID,
			OverlapKey: db.OverlapKeyFor("scope",
				[]domain.ID{taskID, grp.holderTaskID}, grp.resources),
			Topic:     strings.Join(grp.resources, ", "),
			Reason:    outcome,
			Resources: grp.resources,
			OpenedBy:  c.Principal.ID,
			Members: []db.CoordinationMemberParams{
				{TaskID: grp.holderTaskID, PrincipalID: grp.holderPrincipal, Role: domain.RoleHolder},
				{TaskID: taskID, PrincipalID: c.Principal.ID, Role: domain.RoleArriving},
			},
			OpeningNote: openingNoteForScope(grp, c.Principal.Handle),
		})
		if ok {
			out = append(out, ch)
		}
	}

	// Duplicates are a different kind of overlap: not the same files, the same intent. They
	// get their own channel because the useful conversation is "are we building the same
	// thing?", not "who holds this path?".
	for _, dup := range duplicates {
		if len(out) >= maxChannelsPerDecision {
			break
		}
		if dup.TaskID == "" || dup.TaskID == taskID || dup.OwnerID == c.Principal.ID {
			continue
		}
		ch, ok := s.openOne(ctx, c, project, db.OpenCoordinationParams{
			OrganizationID: project.OrganizationID,
			ProjectID:      project.ID,
			OverlapKey:     db.OverlapKeyFor("intent", []domain.ID{taskID, dup.TaskID}, nil),
			Topic:          "similar intent",
			Reason:         outcome,
			OpenedBy:       c.Principal.ID,
			Members: []db.CoordinationMemberParams{
				{TaskID: dup.TaskID, PrincipalID: dup.OwnerID, Role: domain.RoleHolder},
				{TaskID: taskID, PrincipalID: c.Principal.ID, Role: domain.RoleArriving},
			},
			OpeningNote: openingNoteForDuplicate(dup, c.Principal.Handle),
		})
		if ok {
			out = append(out, ch)
		}
	}
	return out
}

func (s *Service) openOne(
	ctx context.Context,
	c Caller,
	project domain.Project,
	p db.OpenCoordinationParams,
) (domain.CoordinationChannel, bool) {
	ch, created, err := s.Store.OpenCoordination(ctx, p)
	if err != nil {
		slog.Warn("coordination channel not opened",
			"project", project.ID, "overlap", p.OverlapKey, "error", err)
		return domain.CoordinationChannel{}, false
	}
	if created {
		s.announceCoordination(ctx, project, ch, "coordination.opened", c.Principal)
	}
	return ch, true
}

// conflictGroup is one holder task and every resource this request contests with it. One
// channel per holder, not one per file: two tasks fighting over six files in a directory are
// having one conversation.
type conflictGroup struct {
	holderTaskID    domain.ID
	holderPrincipal domain.ID
	holderRef       string
	holderOwner     string
	holderMode      domain.ReservationMode
	pendingMerge    bool
	resources       []string
}

func groupConflicts(conflicts []db.ScopeConflict, self domain.ID) []conflictGroup {
	byTask := map[domain.ID]*conflictGroup{}
	var order []domain.ID
	for _, cf := range conflicts {
		// Advisory overlaps do not open a channel; a principal colliding with their own
		// other task does not need to be introduced to themselves.
		if cf.Outcome == domain.OutcomeAllow || cf.Outcome == domain.OutcomeAllowWithWarning {
			continue
		}
		if cf.HolderTaskID == "" || cf.HolderOwnerID == self {
			continue
		}
		g, seen := byTask[cf.HolderTaskID]
		if !seen {
			g = &conflictGroup{
				holderTaskID:    cf.HolderTaskID,
				holderPrincipal: cf.HolderOwnerID,
				holderRef:       cf.HolderTaskRef,
				holderOwner:     cf.HolderOwner,
				holderMode:      cf.HolderMode,
				pendingMerge:    cf.PendingMerge(),
			}
			byTask[cf.HolderTaskID] = g
			order = append(order, cf.HolderTaskID)
		}
		if !contains(g.resources, cf.ResourceKey) {
			g.resources = append(g.resources, cf.ResourceKey)
		}
	}
	out := make([]conflictGroup, 0, len(order))
	for _, id := range order {
		g := byTask[id]
		sort.Strings(g.resources)
		out = append(out, *g)
	}
	return out
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// openingNoteForScope is what Conductor itself says when it opens a room. It states the
// overlap and asks each side for the one thing the other cannot get anywhere else.
func openingNoteForScope(g conflictGroup, arriving string) string {
	what := strings.Join(g.resources, ", ")
	if g.pendingMerge {
		return "Opened because " + arriving + " is starting work on " + what +
			", which " + g.holderRef + " (" + g.holderOwner + ") has already changed and is " +
			"waiting to merge. " + g.holderOwner + ": say where the change landed. " +
			arriving + ": say whether you are building on it or replacing it."
	}
	return "Opened because " + arriving + " and " + g.holderRef + " (" + g.holderOwner +
		") are both working " + what + ". Neither is blocked. " +
		"Post what you have already tried and what you are about to change, " +
		"so the overlap is spent once rather than twice."
}

func openingNoteForDuplicate(d db.DuplicateCandidate, arriving string) string {
	ref := d.TaskRef
	if ref == "" {
		ref = "another task"
	}
	return "Opened because " + arriving + " started work that looks like " + ref +
		" (" + d.Owner + "). If it is the same thing, one of you should attach to the other; " +
		"if it is not, say how they differ so nobody checks again."
}

// autoOpens applies the project's coordination.autoOpenChannels policy.
func autoOpens(cfg domain.ProjectConfig, outcome domain.Outcome) bool {
	switch cfg.CoordinationAutoOpen {
	case domain.CoordinationAutoOpenOff:
		return false
	case domain.CoordinationAutoOpenAll:
		return outcome.Converges() || outcome == domain.OutcomeAllowWithWarning
	default:
		return outcome.Converges()
	}
}

// channelsOnResources finds the open channels already covering any of these resources.
//
// `conductor check` runs before a task exists, so it cannot open a channel — there is no
// arriving task to put in one. It can still say "there is already a conversation about this
// file", which is the more useful half, and costs one query.
func (s *Service) channelsOnResources(
	ctx context.Context,
	c Caller,
	projectID domain.ID,
	conflicts []db.ScopeConflict,
) []domain.CoordinationChannel {
	var keys []string
	for _, cf := range conflicts {
		if cf.Outcome == domain.OutcomeAllow {
			continue
		}
		if !contains(keys, cf.ResourceKey) {
			keys = append(keys, cf.ResourceKey)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	found, err := s.Store.CoordinationOnResources(ctx, projectID, keys, c.Principal.ID, maxChannelsPerDecision)
	if err != nil {
		slog.Warn("coordination lookup failed", "project", projectID, "error", err)
		return nil
	}
	return found
}

// PostCoordination appends a message to a channel the caller may write to.
func (s *Service) PostCoordination(
	ctx context.Context,
	c Caller,
	projectID domain.ID,
	idOrRef string,
	kind domain.CoordinationMessageKind,
	body string,
	taskID domain.ID,
) (domain.CoordinationMessage, error) {
	ch, err := s.Store.GetCoordination(ctx, projectID, idOrRef, c.Principal.ID)
	if err != nil {
		return domain.CoordinationMessage{}, err
	}
	msg, err := s.Store.PostCoordination(ctx, db.PostCoordinationParams{
		ChannelID: ch.ID, ProjectID: projectID, PrincipalID: c.Principal.ID,
		TaskID: taskID, Kind: kind, Body: body,
	})
	if err != nil {
		return msg, err
	}
	project, perr := s.Store.GetProject(ctx, projectID)
	if perr == nil {
		s.announceCoordination(ctx, project, ch, "coordination.posted", c.Principal)
	}
	return msg, nil
}

// AnnounceCoordinationClosed emits coordination.settled or coordination.closed.
func (s *Service) AnnounceCoordinationClosed(
	ctx context.Context,
	project domain.Project,
	ch domain.CoordinationChannel,
	actor domain.Principal,
) {
	event := "coordination.closed"
	if ch.State == domain.CoordinationSettled {
		event = "coordination.settled"
	}
	s.announceCoordination(ctx, project, ch, event, actor)
}

// announceCoordination emits a coordination.* domain event so the people who are not in the
// terminal where it happened hear about it. The payload names the channel, the territory and
// who acted — never a message body, which is why a channel can carry working notes without
// those notes leaving through a Slack webhook.
func (s *Service) announceCoordination(
	ctx context.Context,
	project domain.Project,
	ch domain.CoordinationChannel,
	eventType string,
	actor domain.Principal,
) {
	payload := map[string]any{
		"channel_id":  string(ch.ID),
		"channel_ref": ch.Ref,
		"topic":       privacy.ClampSummary(ch.Topic),
		"principal":   actor.Handle,
		"outcome":     string(ch.Reason),
	}
	if len(ch.Resources) > 0 {
		payload["resources"] = ch.Resources
	}
	refs := make([]string, 0, len(ch.Members))
	for _, m := range ch.Members {
		refs = append(refs, m.TaskRef)
	}
	if len(refs) > 0 {
		payload["task_refs"] = refs
	}
	if err := s.Store.AppendEvent(ctx, project.OrganizationID, project.ID, actor.ID,
		"channel", ch.ID, eventType, ch.Visibility, payload); err != nil {
		slog.Warn("coordination event not written", "type", eventType, "channel", ch.Ref, "error", err)
	}
}
