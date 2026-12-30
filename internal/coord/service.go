// Package coord is the coordination service: the logic that sits between the store and the
// two northbound interfaces (REST and MCP).
//
// Both interfaces call the same methods here. That is deliberate — DESIGN.md §7.2 requires
// the MCP gateway to be a thin translation layer with no independent state or scheduling
// logic, so anything an agent can do through MCP is exactly what a human can do through the
// CLI, with the same checks in the same order.
package coord

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aburan28/conductor/internal/config"
	"github.com/aburan28/conductor/internal/db"
	"github.com/aburan28/conductor/internal/domain"
	"github.com/aburan28/conductor/internal/privacy"
)

// Service carries no mutable state; it is safe to share across requests.
type Service struct {
	Store *db.Store
}

func New(store *db.Store) *Service { return &Service{Store: store} }

// Caller identifies who is asking, resolved from a bearer token before any project data is
// read.
type Caller struct {
	Principal domain.Principal
	Role      domain.Role
	SessionID domain.ID
	// System marks the control plane acting on its own behalf — the scheduler, or merge
	// reconciliation recording that a pull request landed. It is never derived from a
	// request; only server code constructs it, with SystemCaller.
	System bool
}

// SystemCaller is the caller for actions the control plane takes itself rather than on a
// principal's request. Authority checks that exist to stop one principal acting on another's
// work (AuthorizeTransition) do not apply to it; the state machine still does.
func SystemCaller() Caller { return Caller{System: true} }

// Viewer builds the privacy viewer for this caller.
func (c Caller) Viewer() privacy.Viewer {
	return privacy.Viewer{PrincipalID: c.Principal.ID, Role: c.Role}
}

// Authorize resolves a caller's role in a project and checks it meets a minimum.
//
// Every project-scoped entry point begins here. Membership is verified in Go rather than
// implied by the URL, because DESIGN.md §25.6 forbids any path that reaches a row by id
// alone.
func (s *Service) Authorize(ctx context.Context, principal domain.Principal, projectID domain.ID, need domain.Role) (Caller, error) {
	// A token confined to one project is a stranger to every other: the same answer as for a
	// project the principal does not belong to, so a scoped credential cannot even confirm
	// what else its owner can reach.
	if scope := TokenScope(ctx); scope != "" && scope != projectID {
		return Caller{}, domain.ErrNotFound
	}
	role, err := s.Store.RoleIn(ctx, projectID, principal.ID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			// Do not distinguish "no such project" from "not a member".
			return Caller{}, domain.ErrNotFound
		}
		return Caller{}, err
	}
	if !role.Can(need) {
		return Caller{}, fmt.Errorf("%w: role %s cannot act as %s", domain.ErrNotPermitted, role, need)
	}
	return Caller{Principal: principal, Role: role}, nil
}

// tokenScopeKey carries the project a request's credential is confined to.
type tokenScopeKey struct{}

// WithTokenScope records that the request authenticated with a token confined to projectID.
// The API layer sets it once, at authentication, so no handler can forget to apply it.
func WithTokenScope(ctx context.Context, projectID domain.ID) context.Context {
	if projectID == "" {
		return ctx
	}
	return context.WithValue(ctx, tokenScopeKey{}, projectID)
}

// TokenScope returns the project the request's credential is confined to, or "".
func TokenScope(ctx context.Context) domain.ID {
	id, _ := ctx.Value(tokenScopeKey{}).(domain.ID)
	return id
}

// CanExecute reports whether a caller may act on execution endpoints: claiming queued work,
// heartbeating and reporting on a lease it holds, and submitting results. Contributors can,
// and so can the dedicated runner role, which exists so a machine that executes work need
// not be granted a contributor's right to file, edit, and transition other people's tasks.
func (c Caller) CanExecute() bool {
	return c.Role == domain.RoleRunner || c.Role.Can(domain.RoleContributor)
}

// AuthorizeExecution is Authorize for execution endpoints (see Caller.CanExecute).
func (s *Service) AuthorizeExecution(ctx context.Context, principal domain.Principal, projectID domain.ID) (Caller, error) {
	c, err := s.Authorize(ctx, principal, projectID, domain.RoleObserver)
	if err != nil {
		return Caller{}, err
	}
	if !c.CanExecute() {
		return Caller{}, fmt.Errorf("%w: role %s cannot execute work", domain.ErrNotPermitted, c.Role)
	}
	return c, nil
}

// ---------------------------------------------------------------------------
// Lease authority
// ---------------------------------------------------------------------------

// HoldsLease reports whether the caller is the lease's holder. A lease names its holder
// principal, and the fencing epoch proves the holder is current; neither alone is enough,
// because the fence's identifiers are not secrets — they appear in claim responses, task
// cards, and logs — and the epoch check only proves the caller presented the latest numbers.
func (c Caller) HoldsLease(l domain.Lease) bool {
	return l.HolderPrincipal != "" && l.HolderPrincipal == c.Principal.ID
}

// ResolveFence turns what a caller presented into the fence of the task's live lease, and
// checks the caller may act under it: the holder may, and so may a maintainer or above, who
// can always take back a stuck task. A caller who names no lease gets the live one filled in
// only under the same rule — the server used to fill in anyone's lease for anyone, which let
// any contributor release, re-scope, or hand off a teammate's running work.
//
// The returned bool reports that the caller acted on a lease it does not hold, which the
// caller's handler records in the audit log.
func (s *Service) ResolveFence(ctx context.Context, c Caller, taskID domain.ID, presented domain.Fence) (domain.Fence, bool, error) {
	var lease domain.Lease
	var err error
	if presented.LeaseID == "" {
		lease, err = s.Store.ActiveLeaseForTask(ctx, taskID)
	} else {
		lease, err = s.Store.GetLease(ctx, presented.LeaseID)
		if err == nil && lease.TaskID != taskID {
			err = domain.ErrNotFound
		}
	}
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.Fence{}, false, fmt.Errorf("%w: no live lease on this task", domain.ErrLeaseNotHeld)
		}
		return domain.Fence{}, false, err
	}
	override := !c.HoldsLease(lease)
	if override && !c.Role.Can(domain.RoleMaintainer) {
		return domain.Fence{}, false, fmt.Errorf(
			"%w: this task's lease is held by another principal; only its holder or a maintainer may act on it",
			domain.ErrNotPermitted)
	}
	fence := presented
	fence.TaskID = taskID
	if presented.LeaseID == "" {
		fence = domain.Fence{TaskID: taskID, AttemptID: lease.AttemptID,
			LeaseID: lease.ID, FencingEpoch: lease.FencingEpoch}
	}
	if fence.AttemptID == "" {
		fence.AttemptID = lease.AttemptID
	}
	return fence, override, nil
}

// assertLeaseAuthority checks a presented fence's lease belongs to the caller (or the caller
// is a maintainer). The fence itself is still verified by the store, inside the transaction
// that acts on it; this is the "who" that the epoch check cannot answer.
func (s *Service) assertLeaseAuthority(ctx context.Context, c Caller, fence domain.Fence) error {
	if fence.LeaseID == "" {
		return fmt.Errorf("%w: no lease presented", domain.ErrLeaseNotHeld)
	}
	lease, err := s.Store.GetLease(ctx, fence.LeaseID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("%w: unknown lease", domain.ErrLeaseNotHeld)
		}
		return err
	}
	if fence.TaskID != "" && lease.TaskID != fence.TaskID {
		return fmt.Errorf("%w: the lease belongs to another task", domain.ErrLeaseNotHeld)
	}
	if !c.HoldsLease(lease) && !c.Role.Can(domain.RoleMaintainer) {
		return fmt.Errorf("%w: this lease is held by another principal", domain.ErrNotPermitted)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Transition authority
// ---------------------------------------------------------------------------

// ReviewTargets are the statuses that accept verified work. Moving a task into one of them
// is a review decision, not a step of the work itself.
var ReviewTargets = map[domain.TaskStatus]bool{
	domain.TaskDone: true, domain.TaskMerging: true, domain.TaskReviewRequired: true,
}

// AuthorizeTransition is the single rule for who may move a task to a new status by request
// (DESIGN.md §24.2). Every handler that changes a task's status on a principal's behalf calls
// it; the store's state machine separately decides whether the move is legal at all.
//
//   - The control plane itself (SystemCaller: the scheduler, merge reconciliation) may make
//     any legal move.
//   - A maintainer or above may make any legal move.
//   - Accepting verified work — into review_required, merging, or done — is a review
//     decision for a reviewer or a maintainer, never the author or executor alone.
//   - Every other move belongs to the task's creator or the holder of its live lease, and
//     needs a contributor.
//
// It reports whether the caller acted on a task that is not theirs (neither creator nor lease
// holder), which the handler records in the audit log.
func (s *Service) AuthorizeTransition(ctx context.Context, c Caller, task domain.Task, to domain.TaskStatus) (bool, error) {
	if c.System {
		return false, nil
	}
	holds := false
	if lease, err := s.Store.ActiveLeaseForTask(ctx, task.ID); err == nil {
		holds = c.HoldsLease(lease)
	} else if !errors.Is(err, domain.ErrNotFound) {
		return false, err
	}
	mine := task.CreatedBy == c.Principal.ID || holds
	switch {
	case c.Role.Can(domain.RoleMaintainer):
		return !mine, nil
	case ReviewTargets[to] && task.Status != to:
		if c.Role == domain.RoleReviewer {
			return task.CreatedBy != c.Principal.ID, nil
		}
		return false, fmt.Errorf("%w: moving a task to %s is a review decision for a reviewer or maintainer",
			domain.ErrNotPermitted, to)
	case !c.Role.Can(domain.RoleContributor):
		return false, fmt.Errorf("%w: role %s cannot move tasks", domain.ErrNotPermitted, c.Role)
	case mine:
		return false, nil
	}
	return false, fmt.Errorf("%w: only the task's creator, the holder of its lease, or a maintainer may move it",
		domain.ErrNotPermitted)
}

// AuthorizeTaskEdit is the rule for changing a task's content (title, objective, acceptance
// criteria, priority, labels, …): its creator, the holder of its live lease, or a maintainer.
// Changing its visibility is narrower — the creator or a maintainer — because a lease holder
// working someone else's private task must not be able to publish it. It reports whether the
// caller edited a task that is not theirs.
func (s *Service) AuthorizeTaskEdit(ctx context.Context, c Caller, task domain.Task, visibility bool) (bool, error) {
	creator := task.CreatedBy == c.Principal.ID
	if c.Role.Can(domain.RoleMaintainer) {
		if creator {
			return false, nil
		}
		lease, err := s.Store.ActiveLeaseForTask(ctx, task.ID)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return false, err
		}
		return err != nil || !c.HoldsLease(lease), nil
	}
	if !c.Role.Can(domain.RoleContributor) {
		return false, fmt.Errorf("%w: role %s cannot edit tasks", domain.ErrNotPermitted, c.Role)
	}
	if visibility && !creator {
		return false, fmt.Errorf("%w: only the task's creator or a maintainer may change its visibility",
			domain.ErrNotPermitted)
	}
	if creator {
		return false, nil
	}
	lease, err := s.Store.ActiveLeaseForTask(ctx, task.ID)
	if err == nil && c.HoldsLease(lease) {
		return false, nil
	}
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return false, err
	}
	return false, fmt.Errorf("%w: only the task's creator, the holder of its lease, or a maintainer may edit it",
		domain.ErrNotPermitted)
}

// ---------------------------------------------------------------------------
// Intent checking
// ---------------------------------------------------------------------------

// IntentRequest is the sanitized envelope of DESIGN.md §12.1.
//
// There is no prompt field, and there never will be. The caller decides what to publish as
// PublicSummary; a client that wants to share nothing sets Visibility to private and still
// participates in duplicate detection through the fingerprint alone.
type IntentRequest struct {
	ProjectID   domain.ID
	SessionID   domain.ID
	ExternalRef string
	Summary     string
	Visibility  domain.Visibility
	Scopes      []domain.ScopeRequest
	// Fingerprint, when supplied, is trusted as a client-computed value (§12.2 allows
	// client-side canonicalization). When empty the server derives one from Summary and
	// Scopes under the tenant key.
	Fingerprint string
	Verb        string
	Resource    string
	// ExcludeTask omits a task from duplicate and conflict checks — used when an existing
	// task is re-checking its own scope expansion.
	ExcludeTask domain.ID
}

// IntentDecision is the engine's answer: an action, never a bare score (DESIGN.md §6.6).
type IntentDecision struct {
	Outcome    domain.Outcome          `json:"outcome"`
	Duplicates []db.DuplicateCandidate `json:"duplicates,omitempty"`
	Conflicts  []db.ScopeConflict      `json:"conflicts,omitempty"`
	Reason     string                  `json:"reason,omitempty"`
	// Advice is human-readable guidance matching the outcome, so a CLI or agent can present
	// something actionable without reimplementing the policy.
	Advice string `json:"advice,omitempty"`
	// Channels are the coordination channels covering this overlap. On a check they are the
	// conversations already happening about the contested territory; on start-work they are
	// the ones this task was just enrolled in. Messages are omitted — read the channel.
	Channels []domain.CoordinationChannel `json:"channels,omitempty"`
}

// CheckIntent evaluates duplicates and scope conflicts without changing any task, lease, or
// reservation.
//
// This is the highest-value call in the system. An agent that runs it before editing cannot
// cause a collision, and it costs one round trip.
//
// The one thing a blocked check does leave behind is a short-lived note that the caller is
// waiting on that territory, so the release that frees it can say so (a `scope.released`
// event naming them). Without it "wait for it" had nothing to wait on.
func (s *Service) CheckIntent(ctx context.Context, c Caller, req IntentRequest) (IntentDecision, error) {
	decision, err := s.evaluateIntent(ctx, c, req)
	if err != nil {
		return decision, err
	}
	if project, err := s.Store.GetProject(ctx, req.ProjectID); err == nil {
		s.announceIntent(ctx, c, project, decision)
		if decision.Outcome.Converges() {
			// A check has no task of its own yet, so it cannot join a channel. It can point
			// at the conversation already happening about this territory, which is the half
			// that prevents the duplicated work. The caller joins when it starts work.
			decision.Channels = s.channelsOnResources(ctx, c, req.ProjectID, decision.Conflicts)
		}
	}
	if decision.Outcome == domain.OutcomeBlockConflict || decision.Outcome == domain.OutcomeCoordinate {
		if err := s.noteWaiter(ctx, c, req, domain.ID(req.ExcludeTask), decision.Outcome); err != nil {
			return decision, err
		}
	}
	return decision, nil
}

// noteWaiter records that the caller contested territory, for notifyWaiters. It stores the
// scopes asked for and nothing of the summary: the waiter is identified by who they are and
// what they wanted to touch, which the conflict they just received already put on record.
//
// It runs for a coordinated overlap as well as a refused one. Someone sharing a file still
// wants to hear when the other side lets go of it — arguably more, since they are mid-edit
// rather than parked.
func (s *Service) noteWaiter(ctx context.Context, c Caller, req IntentRequest, taskID domain.ID, outcome domain.Outcome) error {
	if len(req.Scopes) == 0 {
		return nil
	}
	_, err := s.Store.RecordIntent(ctx, domain.Intent{
		ProjectID:   req.ProjectID,
		SessionID:   req.SessionID,
		PrincipalID: c.Principal.ID,
		TaskID:      taskID,
		Visibility:  domain.VisibilityPrivate,
		Verb:        "wait",
		Fingerprint: "waiting",
		MinHash:     []int64{},
		Scopes:      req.Scopes,
		Outcome:     outcome,
	}, 15*time.Minute)
	return err
}

// evaluateIntent is CheckIntent without the waiter note: the pure decision.
func (s *Service) evaluateIntent(ctx context.Context, c Caller, req IntentRequest) (IntentDecision, error) {
	project, err := s.Store.GetProject(ctx, req.ProjectID)
	if err != nil {
		return IntentDecision{}, err
	}

	fingerprint, signature, err := s.fingerprint(ctx, req)
	if err != nil {
		return IntentDecision{}, err
	}

	threshold := project.Config.DuplicateThreshold
	if threshold <= 0 {
		threshold = 0.50
	}
	duplicates, err := s.Store.FindDuplicates(ctx, req.ProjectID,
		fingerprint, signature, req.ExternalRef, threshold, req.ExcludeTask)
	if err != nil {
		return IntentDecision{}, err
	}
	// A private task's title must not leak through the duplicate list.
	for i := range duplicates {
		if duplicates[i].Visibility == domain.VisibilityPrivate && duplicates[i].OwnerID != c.Principal.ID {
			duplicates[i].Title = ""
		}
	}

	conflicts, err := s.Store.CheckScopes(ctx, db.CheckScopesParams{
		ProjectID:   req.ProjectID,
		ExcludeTask: req.ExcludeTask,
		Viewer:      c.Principal.ID,
		Requests:    req.Scopes,
		Policy:      config.ScopePolicyFrom(project.Config),
	})
	if err != nil {
		return IntentDecision{}, err
	}

	return decide(duplicates, conflicts, project.Config), nil
}

// decide combines duplicate and conflict evidence into a single action.
//
// Precedence matters: an exact duplicate outranks a scope conflict, because "this work
// already exists" is more useful than "this file is busy" — joining the existing task
// resolves both at once.
func decide(duplicates []db.DuplicateCandidate, conflicts []db.ScopeConflict, cfg domain.ProjectConfig) IntentDecision {
	d := IntentDecision{Outcome: domain.OutcomeAllow, Duplicates: duplicates, Conflicts: conflicts}

	for _, dup := range duplicates {
		if dup.Exact {
			if cfg.DuplicatePolicy == "allow" {
				d.Outcome = domain.OutcomeAllowWithWarning
				d.Reason = "identical intent already tracked as " + dup.TaskRef
				d.Advice = "This work is already tracked as " + dup.TaskRef +
					" (owner " + dup.Owner + "). Attach to it rather than starting a second copy."
				return d
			}
			if cfg.DuplicatePolicy == "block_exact_warn_similar" {
				d.Outcome = domain.OutcomeBlockDuplicate
				d.Reason = "identical intent already tracked as " + dup.TaskRef
				d.Advice = dup.TaskRef + " (owner " + dup.Owner +
					") is already this exact work. Attach to it, review it, or file a dependent task."
				return d
			}
			d.Outcome = domain.OutcomeCoordinate
			d.Reason = "identical intent already tracked as " + dup.TaskRef
			d.Advice = dup.TaskRef + " (owner " + dup.Owner +
				") is already this exact work. Attaching to it is still the cheapest move; " +
				"if you go ahead anyway, say so in the channel so you are not both writing the same patch."
			return d
		}
	}

	if len(duplicates) > 0 {
		d.Outcome = domain.OutcomeSuggestJoin
		d.Reason = "similar work already in flight"
		d.Advice = duplicates[0].TaskRef + " (owner " + duplicates[0].Owner +
			") looks like the same work. Join it, or narrow your scope so the two do not overlap."
	}

	// A contested scope. Under the default policy the matrix returns coordinate rather than
	// block_conflict, so this is no longer a refusal — it is the moment both efforts become
	// visible to each other, and the advice says how to spend it.
	if contested := firstContested(conflicts); contested != nil {
		d.Outcome = contested.Outcome
		if d.Outcome == domain.OutcomeBlockDuplicate {
			d.Outcome = domain.OutcomeBlockConflict
		}
		d.Reason = "scope overlap on " + contested.ResourceKey
		d.Advice = ConflictAdvice(*contested)
		return d
	}

	if len(conflicts) > 0 && d.Outcome == domain.OutcomeAllow {
		d.Outcome = domain.OutcomeAllowWithWarning
		d.Reason = "advisory overlap with " + conflicts[0].HolderTaskRef
		d.Advice = "Overlaps " + conflicts[0].HolderTaskRef + " (" +
			string(conflicts[0].HolderMode) + " by " + conflicts[0].HolderOwner +
			"). Proceed, but expect to coordinate on merge."
	}
	return d
}

// firstContested returns the conflict that decides the outcome: the first one that is
// neither a plain allow nor a mere advisory warning.
//
// It replaces a scan for `Outcome.Blocks()`. Under the default policy nothing blocks any
// more, but a contested write is still a contested write and still the thing the caller
// needs told about, so the selection is by "this overlap is contested" rather than by "this
// overlap stops you".
func firstContested(conflicts []db.ScopeConflict) *db.ScopeConflict {
	for i := range conflicts {
		if conflicts[i].Outcome.Blocks() || conflicts[i].Outcome == domain.OutcomeCoordinate {
			return &conflicts[i]
		}
	}
	return nil
}

// ConflictAdvice explains one contested overlap in a sentence a person or agent can act on.
//
// Two holders look the same in the reservation table and mean different things. One is
// editing the files right now: split, join, or pool what you have each found. The other has
// finished and is waiting for a merge: the files' new contents sit in an unmerged pull
// request, and the useful moves are to build on that branch or go and review it. Saying
// "wait" in both cases sent people to ping a teammate who was not doing anything.
//
// Under the default policy none of this is a refusal; the caller is already free to edit.
// The advice is therefore phrased as what is cheapest, not what is permitted.
func ConflictAdvice(c db.ScopeConflict) string {
	if c.PendingMerge() {
		where := "an unmerged branch"
		if c.HolderPullRequest != "" {
			where = "an unmerged pull request (" + c.HolderPullRequest + ")"
		}
		return c.HolderOwner + "'s " + c.HolderTaskRef + " changed " + c.ResourceKey +
			" and is waiting to merge (" + string(c.HolderStatus) + "); the new contents are in " +
			where + ". Build on their branch or review it rather than editing the old contents, " +
			"and say which you are doing in the coordination channel."
	}
	if c.Outcome.Blocks() {
		return c.HolderOwner + " holds " + c.ResourceKey +
			" for " + c.HolderTaskRef + " (" + string(c.HolderMode) +
			"), and this project's policy refuses a second writer here. Wait for it (you will " +
			"get a scope.released event when it frees), split your scope, or join their task."
	}
	return c.HolderOwner + " is working " + c.ResourceKey +
		" for " + c.HolderTaskRef + " (" + string(c.HolderMode) +
		"). You are not blocked. Before you edit it, read the coordination channel for what " +
		"they have already tried, and post what you are about to change — that is what stops " +
		"the two of you writing the same patch twice."
}

// fingerprint returns the intent fingerprint and MinHash signature, computing them under the
// tenant key unless the client supplied its own fingerprint.
func (s *Service) fingerprint(ctx context.Context, req IntentRequest) (string, []int64, error) {
	key, err := s.Store.DedupeKeyForProject(ctx, req.ProjectID)
	if err != nil {
		return "", nil, err
	}
	scopes := make([]string, 0, len(req.Scopes))
	for _, sc := range req.Scopes {
		scopes = append(scopes, sc.Resource)
	}
	env := privacy.Envelope{Summary: req.Summary, Scopes: scopes, ExternalRef: req.ExternalRef}

	fp := req.Fingerprint
	if fp == "" {
		fp = env.Fingerprint(key)
	}
	return fp, env.Signature(key), nil
}

// ---------------------------------------------------------------------------
// Starting work
// ---------------------------------------------------------------------------

// StartWorkRequest implements coord_start_work (DESIGN.md §18.1).
type StartWorkRequest struct {
	IntentRequest
	Title string
	// AttachTo names an existing task to claim instead of creating a new one.
	AttachTo domain.ID
	// Force proceeds despite a duplicate suggestion, creating a deliberate alternative.
	// Speculative work is legitimate; it just has to be declared rather than accidental.
	Force              bool
	Harness            string
	HarnessVersion     string
	ModelAlias         string
	ResolvedModel      string
	ReasoningEffort    domain.Effort
	Role               domain.AgentRole
	Branch             string
	BaseSHA            string
	WorktreePath       string
	RunnerID           domain.ID
	AcceptanceCriteria []domain.AcceptanceCriterion
	Priority           int
}

// StartWorkResult is the coord_start_work response.
type StartWorkResult struct {
	Outcome      domain.Outcome          `json:"outcome"`
	Task         *privacy.TaskView       `json:"task,omitempty"`
	TaskID       domain.ID               `json:"task_id,omitempty"`
	TaskRef      string                  `json:"task_ref,omitempty"`
	AttemptID    domain.ID               `json:"attempt_id,omitempty"`
	LeaseID      domain.ID               `json:"lease_id,omitempty"`
	FencingEpoch int64                   `json:"fencing_epoch,omitempty"`
	TaskCardURI  string                  `json:"task_card_uri,omitempty"`
	ExpiresAt    *time.Time              `json:"lease_expires_at,omitempty"`
	Duplicates   []db.DuplicateCandidate `json:"duplicates,omitempty"`
	Conflicts    []db.ScopeConflict      `json:"conflicts,omitempty"`
	Advice       string                  `json:"advice,omitempty"`
	// Channels are the coordination channels this task was enrolled in because its work
	// overlaps someone else's. Read them before editing the contested files.
	Channels []domain.CoordinationChannel `json:"channels,omitempty"`
}

// StartWork declares intent, checks for duplicates and conflicts, then creates or attaches to
// a task and acquires a lease when permitted.
//
// The order is the point: check first, mutate second. A blocked caller learns who holds what
// without having created a phantom task that someone else now has to clean up.
func (s *Service) StartWork(ctx context.Context, c Caller, req StartWorkRequest) (StartWorkResult, error) {
	project, err := s.Store.GetProject(ctx, req.ProjectID)
	if err != nil {
		return StartWorkResult{}, err
	}

	decision, err := s.evaluateIntent(ctx, c, req.IntentRequest)
	if err != nil {
		return StartWorkResult{}, err
	}

	// Record the intent regardless of outcome. A blocked attempt is exactly the signal a
	// teammate needs to see on the presence view.
	fingerprint, signature, err := s.fingerprint(ctx, req.IntentRequest)
	if err != nil {
		return StartWorkResult{}, err
	}
	visibility := req.Visibility
	if visibility == "" {
		visibility = project.Config.DefaultVisibility
	}
	if _, err := s.Store.RecordIntent(ctx, domain.Intent{
		ProjectID:     req.ProjectID,
		SessionID:     req.SessionID,
		PrincipalID:   c.Principal.ID,
		ExternalRef:   req.ExternalRef,
		Visibility:    visibility,
		PublicSummary: req.Summary,
		Verb:          req.Verb,
		Resource:      req.Resource,
		Fingerprint:   fingerprint,
		MinHash:       signature,
		Scopes:        req.Scopes,
		Outcome:       decision.Outcome,
	}, 15*time.Minute); err != nil {
		return StartWorkResult{}, err
	}

	// Only an explicit project policy refuses now. suggest_join used to stop start-work
	// unless the caller passed --force, which taught agents to pass --force by reflex and
	// told the team nothing; it is advice, and advice does not need a gate.
	if decision.Outcome.Blocks() {
		s.announceIntent(ctx, c, project, decision)
		return StartWorkResult{
			Outcome:    decision.Outcome,
			Duplicates: decision.Duplicates,
			Conflicts:  decision.Conflicts,
			Advice:     decision.Advice,
		}, nil
	}

	// Create or attach.
	taskID := req.AttachTo
	if taskID == "" {
		title := req.Title
		if title == "" {
			title = req.Summary
		}
		task, err := s.Store.CreateTask(ctx, db.CreateTaskParams{
			ProjectID:          req.ProjectID,
			CreatedBy:          c.Principal.ID,
			ExternalRef:        req.ExternalRef,
			Title:              privacy.ClampSummary(title),
			Objective:          privacy.ClampSummary(req.Summary),
			AcceptanceCriteria: req.AcceptanceCriteria,
			Status:             domain.TaskReady,
			Visibility:         visibility,
			Priority:           req.Priority,
			ModelAlias:         req.ModelAlias,
			HarnessPref:        req.Harness,
			MaxAttempts:        project.Config.MaxAttempts,
			Fingerprint:        fingerprint,
			MinHash:            signature,
			BaseSHA:            req.BaseSHA,
			WorkflowSHA:        project.WorkflowSHA,
		})
		if err != nil {
			return StartWorkResult{}, err
		}
		taskID = task.ID
	}

	claim, err := s.Store.Claim(ctx, db.ClaimParams{
		TaskID:            taskID,
		ProjectID:         req.ProjectID,
		HolderPrincipal:   c.Principal.ID,
		SponsorPrincipal:  c.Principal.ID,
		SessionID:         req.SessionID,
		RunnerID:          req.RunnerID,
		Role:              req.Role,
		Harness:           req.Harness,
		ModelAlias:        req.ModelAlias,
		ResolvedModel:     req.ResolvedModel,
		ReasoningEffort:   req.ReasoningEffort,
		Branch:            req.Branch,
		WorktreePath:      req.WorktreePath,
		BaseCommitSHA:     req.BaseSHA,
		WorkflowSHA:       project.WorkflowSHA,
		ProjectConfigSHA:  project.ConfigSHA,
		LeaseTTL:          project.Config.LeaseTTL.OrDefault(90 * time.Second),
		Scopes:            req.Scopes,
		ScopePolicy:       config.ScopePolicyFrom(project.Config),
		AllowWarnings:     true,
		MemberTokenBudget: project.Config.Budget.MemberTokens,
	})
	if err != nil {
		if errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrAlreadyClaimed) {
			return StartWorkResult{
				Outcome:   domain.OutcomeBlockConflict,
				Conflicts: decision.Conflicts,
				Advice:    "The task or its scopes were taken between the check and the claim. Re-check and retry.",
			}, nil
		}
		return StartWorkResult{}, err
	}

	// Claiming the work settles any offer of it. The session that was offered the task and
	// took it fulfils its own offer; anyone else claiming first cancels it, so an offer never
	// outlives the opening it was made for.
	if req.SessionID != "" {
		if err := s.Store.FulfilledByAttempt(ctx, claim.Task.ID, req.SessionID); err != nil {
			return StartWorkResult{}, err
		}
	}
	if _, err := s.Store.CancelAssignmentsForTask(ctx, claim.Task.ID, "task was claimed"); err != nil {
		return StartWorkResult{}, err
	}

	view, err := s.taskView(ctx, c, claim.Task)
	if err != nil {
		return StartWorkResult{}, err
	}

	// The work is claimed and authorized at this point. Opening the channels is the last
	// step and cannot fail the claim: ensureCoordination logs and returns nothing if the
	// store refuses, because losing a channel costs coordination while failing here would
	// cost the work itself.
	//
	// The decision's conflicts are used rather than claim.Warnings because the decision saw
	// the overlap at full fidelity, including the holder principal a channel needs.
	channels := s.ensureCoordination(ctx, c, project, claim.Task.ID, decision)

	outcome := domain.OutcomeAllow
	if len(channels) > 0 {
		// Say what actually happened. Reporting "allow" after enrolling the caller in a
		// channel would hide the one fact they need to act on.
		outcome = domain.OutcomeCoordinate
	}
	return StartWorkResult{
		Outcome:      outcome,
		Task:         &view,
		TaskID:       claim.Task.ID,
		TaskRef:      claim.Task.Ref,
		AttemptID:    claim.Attempt.ID,
		LeaseID:      claim.Lease.ID,
		FencingEpoch: claim.Fence.FencingEpoch,
		TaskCardURI:  "coord://tasks/" + claim.Task.ID + "/card",
		ExpiresAt:    &claim.Lease.ExpiresAt,
		Conflicts:    claim.Warnings,
		Advice:       decision.Advice,
		Channels:     channels,
	}, nil
}

// ---------------------------------------------------------------------------
// Scope expansion
// ---------------------------------------------------------------------------

// ExpandScopeResult reports whether additional territory was granted.
type ExpandScopeResult struct {
	Outcome   domain.Outcome            `json:"outcome"`
	Granted   []domain.ScopeReservation `json:"granted,omitempty"`
	Conflicts []db.ScopeConflict        `json:"conflicts,omitempty"`
	Advice    string                    `json:"advice,omitempty"`
}

// ExpandScope implements coord_expand_scope (DESIGN.md §18.3).
//
// Scope drift is the normal case, not an error: an agent discovers mid-task that it needs an
// adjacent file. The right behaviour is to grant it when free and pause when contested, which
// is what this does.
func (s *Service) ExpandScope(ctx context.Context, c Caller, fence domain.Fence, projectID domain.ID, requests []domain.ScopeRequest, source domain.ReservationSource) (ExpandScopeResult, error) {
	project, err := s.Store.GetProject(ctx, projectID)
	if err != nil {
		return ExpandScopeResult{}, err
	}
	if err := s.assertLeaseAuthority(ctx, c, fence); err != nil {
		return ExpandScopeResult{}, err
	}
	if err := s.Store.AssertFence(ctx, fence); err != nil {
		return ExpandScopeResult{}, err
	}

	granted, conflicts, err := s.Store.AcquireScopes(ctx, db.AcquireScopesParams{
		ProjectID:     projectID,
		TaskID:        fence.TaskID,
		AttemptID:     fence.AttemptID,
		LeaseID:       fence.LeaseID,
		PrincipalID:   c.Principal.ID,
		Requests:      requests,
		Source:        source,
		Policy:        config.ScopePolicyFrom(project.Config),
		AllowWarnings: true,
	})
	if err != nil {
		if errors.Is(err, domain.ErrConflict) {
			// Pause the attempt rather than letting it keep editing contested ground.
			if _, uerr := s.Store.UpdateAttempt(ctx, fence.AttemptID, db.AttemptProgress{
				State: domain.AttemptPausedConflict,
			}); uerr != nil && !errors.Is(uerr, domain.ErrIllegalTransition) {
				return ExpandScopeResult{}, uerr
			}
			if _, uerr := s.Store.UpdateTaskStatus(ctx, fence.TaskID, domain.TaskBlockedConflict); uerr != nil &&
				!errors.Is(uerr, domain.ErrIllegalTransition) {
				return ExpandScopeResult{}, uerr
			}
			// The paused attempt is now waiting on that territory; note it so the holder's
			// release tells this task's owner to resume.
			if werr := s.noteWaiter(ctx, c, IntentRequest{
				ProjectID: projectID, Scopes: requests, SessionID: c.SessionID,
			}, fence.TaskID, domain.OutcomeBlockConflict); werr != nil {
				return ExpandScopeResult{}, werr
			}
			advice := "Scope expansion blocked."
			for _, cf := range conflicts {
				if cf.Outcome.Blocks() {
					advice = ConflictAdvice(cf)
					break
				}
			}
			return ExpandScopeResult{
				Outcome:   domain.OutcomeBlockConflict,
				Conflicts: conflicts,
				Advice:    advice,
			}, nil
		}
		return ExpandScopeResult{}, err
	}

	outcome := domain.OutcomeAllow
	if len(conflicts) > 0 {
		outcome = domain.OutcomeAllowWithWarning
	}
	return ExpandScopeResult{Outcome: outcome, Granted: granted, Conflicts: conflicts}, nil
}

// ---------------------------------------------------------------------------
// Progress and completion
// ---------------------------------------------------------------------------

// ProgressReport implements coord_report_progress (DESIGN.md §18.4). Every field is
// structural; Summary is clamped so it cannot become a transcript channel.
type ProgressReport struct {
	Phase        string
	Summary      string
	PercentHint  int
	Blocker      string
	ChangedPaths []string
	TokensIn     int64
	TokensOut    int64
	CostUSD      float64
	Turns        int
}

// ReportProgress records structured progress against a leased attempt.
func (s *Service) ReportProgress(ctx context.Context, c Caller, fence domain.Fence, projectID domain.ID, r ProgressReport) error {
	project, err := s.Store.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	if err := s.assertLeaseAuthority(ctx, c, fence); err != nil {
		return err
	}
	if _, err := s.Store.HeartbeatLease(ctx, fence,
		project.Config.LeaseTTL.OrDefault(90*time.Second)); err != nil {
		return err
	}

	state := domain.AttemptRunning
	if r.Blocker != "" {
		state = domain.AttemptPausedConflict
	}
	attempt, err := s.Store.UpdateAttempt(ctx, fence.AttemptID, db.AttemptProgress{
		State:        state,
		ChangedPaths: r.ChangedPaths,
		TokensIn:     r.TokensIn,
		TokensOut:    r.TokensOut,
		CostUSD:      r.CostUSD,
		Turns:        r.Turns,
	})
	if err != nil && !errors.Is(err, domain.ErrIllegalTransition) {
		return err
	}
	if err == nil {
		// The ledger sees what the attempt row sees, so `conductor usage` covers runner work
		// without a second reporting path.
		if err := s.recordAttemptUsage(ctx, c, attempt); err != nil {
			return err
		}
	}

	task, err := s.Store.GetTask(ctx, fence.TaskID)
	if err != nil {
		return err
	}
	if task.Status == domain.TaskClaimed {
		if _, err := s.Store.UpdateTaskStatus(ctx, task.ID, domain.TaskRunning); err != nil &&
			!errors.Is(err, domain.ErrIllegalTransition) {
			return err
		}
	}

	return s.Store.AppendEvent(ctx, task.OrganizationID, projectID, c.Principal.ID,
		"attempt", fence.AttemptID, "attempt.progress", task.Visibility, map[string]any{
			"task_ref": task.Ref, "phase": r.Phase,
			"summary": privacy.ClampSummary(r.Summary), "percent_hint": r.PercentHint,
			"blocker": r.Blocker, "changed_paths": r.ChangedPaths,
			"tokens_in": r.TokensIn, "tokens_out": r.TokensOut, "cost_usd": r.CostUSD,
		})
}

// FinishRequest implements coord_finish_work (DESIGN.md §18.6).
type FinishRequest struct {
	Fence          domain.Fence
	ProjectID      domain.ID
	Outcome        string // succeeded | failed | cancelled | blocked
	FailureClass   string
	FailureSummary string
	Evidence       *domain.EvidenceManifest
	RunnerID       domain.ID
}

// FinishResult reports the resulting task state and any missing verification.
type FinishResult struct {
	TaskStatus    domain.TaskStatus   `json:"task_status"`
	AttemptState  domain.AttemptState `json:"attempt_state"`
	MissingChecks []string            `json:"missing_checks,omitempty"`
	Advice        string              `json:"advice,omitempty"`
}

// FinishWork validates the fence and evidence, then transitions the task.
//
// Completion requires a commit plus validation evidence (DESIGN.md §11 of the principles, and
// §15.2). A worker that says it succeeded without evidence gets sent back rather than
// marked done, because the alternative is a ledger full of unverified claims.
func (s *Service) FinishWork(ctx context.Context, c Caller, req FinishRequest) (FinishResult, error) {
	project, err := s.Store.GetProject(ctx, req.ProjectID)
	if err != nil {
		return FinishResult{}, err
	}
	if err := s.assertLeaseAuthority(ctx, c, req.Fence); err != nil {
		return FinishResult{}, err
	}
	if err := s.Store.AssertFence(ctx, req.Fence); err != nil {
		return FinishResult{}, err
	}

	if req.Evidence != nil {
		// A runner id is what makes evidence count toward required checks, so it is the
		// caller's own runner or none: anyone else naming one would be passing off their
		// claims as a runner's results.
		if req.RunnerID != "" && !c.System {
			runner, err := s.Store.GetRunner(ctx, req.RunnerID)
			if err != nil && !errors.Is(err, domain.ErrNotFound) {
				return FinishResult{}, err
			}
			if err != nil || runner.PrincipalID != c.Principal.ID {
				return FinishResult{}, fmt.Errorf("%w: runner %s is not the caller's", domain.ErrNotPermitted, req.RunnerID)
			}
		}
		ev := *req.Evidence
		ev.TaskID, ev.AttemptID = req.Fence.TaskID, req.Fence.AttemptID
		ev.LeaseID, ev.FencingEpoch = req.Fence.LeaseID, req.Fence.FencingEpoch
		if err := s.Store.SubmitEvidence(ctx, ev, req.RunnerID); err != nil {
			return FinishResult{}, err
		}
	}

	var attemptState domain.AttemptState
	var nextStatus domain.TaskStatus
	var missing []string

	switch req.Outcome {
	case "succeeded":
		ok, m, err := s.Store.RequiredChecksPassed(ctx, req.Fence.AttemptID, project.Config.RequiredChecks)
		if err != nil {
			return FinishResult{}, err
		}
		missing = m
		if !ok {
			// Not a failure — the work may be fine, but it is not verified. Hand it back
			// with a specific reason rather than accepting an unproven success.
			return FinishResult{
				TaskStatus:    domain.TaskRunning,
				AttemptState:  domain.AttemptRunning,
				MissingChecks: missing,
				Advice: "Required checks have no passing result yet: " +
					joinComma(missing) + ". Run them and resubmit evidence.",
			}, nil
		}
		attemptState, nextStatus = domain.AttemptSucceeded, domain.TaskVerifying
	case "failed":
		attemptState = domain.AttemptFailedRetryable
		nextStatus = ""
	case "cancelled":
		attemptState, nextStatus = domain.AttemptCancelled, domain.TaskCancelled
	case "blocked":
		attemptState, nextStatus = domain.AttemptPausedConflict, domain.TaskBlockedInput
	default:
		return FinishResult{}, fmt.Errorf("%w: outcome=%q", domain.ErrInvalidEnum, req.Outcome)
	}

	if req.Outcome == "blocked" {
		// A blocked task keeps its lease and territory; it is paused, not handed back.
		if _, err := s.Store.UpdateAttempt(ctx, req.Fence.AttemptID,
			db.AttemptProgress{State: attemptState}); err != nil &&
			!errors.Is(err, domain.ErrIllegalTransition) {
			return FinishResult{}, err
		}
		task, err := s.Store.UpdateTaskStatus(ctx, req.Fence.TaskID, nextStatus)
		if err != nil {
			return FinishResult{}, err
		}
		return FinishResult{TaskStatus: task.Status, AttemptState: attemptState}, nil
	}

	task, err := s.Store.Release(ctx, db.ReleaseParams{
		Fence:          req.Fence,
		Reason:         req.Outcome,
		NextTaskStatus: nextStatus,
		AttemptState:   attemptState,
		FailureClass:   req.FailureClass,
		FailureSummary: privacy.ClampSummary(req.FailureSummary),
	})
	if err != nil {
		return FinishResult{}, err
	}
	if task.Status.IsTerminal() {
		if err := s.Store.CloseConflictsForTask(ctx, task.ID); err != nil {
			return FinishResult{}, err
		}
	}
	return FinishResult{TaskStatus: task.Status, AttemptState: attemptState, MissingChecks: missing}, nil
}

func joinComma(in []string) string {
	out := ""
	for i, s := range in {
		if i > 0 {
			out += ", "
		}
		out += s
	}
	return out
}

// ---------------------------------------------------------------------------
// Handoff
// ---------------------------------------------------------------------------

// Handoff packages a task for continuation elsewhere (DESIGN.md §8.4, §18.7).
//
// The bundle is assembled from ledger state — decisions, scopes, validation, branch — not
// from the outgoing session's conversation. That is what lets Claude hand to Codex without
// either one seeing the other's transcript.
func (s *Service) Handoff(ctx context.Context, c Caller, fence domain.Fence, toHarness, toRole string, bundle domain.HandoffBundle) (domain.Handoff, error) {
	if err := s.assertLeaseAuthority(ctx, c, fence); err != nil {
		return domain.Handoff{}, err
	}
	task, err := s.Store.GetTask(ctx, fence.TaskID)
	if err != nil {
		return domain.Handoff{}, err
	}
	reservations, err := s.Store.ReservationsForTask(ctx, task.ID)
	if err != nil {
		return domain.Handoff{}, err
	}
	validation, err := s.Store.ListValidation(ctx, task.ID)
	if err != nil {
		return domain.Handoff{}, err
	}

	bundle.TaskID = task.ID
	bundle.TaskRef = task.Ref
	bundle.FromAttemptID = fence.AttemptID
	bundle.CreatedAt = s.Store.Now()
	bundle.Objective = task.Objective
	bundle.AcceptanceCriteria = task.AcceptanceCriteria
	bundle.Scopes = reservations
	bundle.Validation = validation
	bundle.BaseSHA = task.BaseSHA
	if bundle.Visibility == "" {
		bundle.Visibility = task.Visibility
	}
	if attempt, err := s.Store.GetAttempt(ctx, fence.AttemptID); err == nil {
		bundle.Branch = attempt.Branch
		bundle.CommitSHA = attempt.CommitSHA
		if bundle.BaseSHA == "" {
			bundle.BaseSHA = attempt.BaseCommitSHA
		}
	} else if !errors.Is(err, domain.ErrNotFound) {
		return domain.Handoff{}, err
	}

	return s.Store.CreateHandoff(ctx, domain.Handoff{
		TaskID:        task.ID,
		FromAttemptID: fence.AttemptID,
		ToHarness:     toHarness,
		ToRole:        toRole,
		Visibility:    bundle.Visibility,
		Bundle:        bundle,
		CreatedBy:     c.Principal.ID,
	}, fence, true)
}

// ---------------------------------------------------------------------------
// Views
// ---------------------------------------------------------------------------

// taskView builds the privacy-projected view of a task for this caller.
func (s *Service) taskView(ctx context.Context, c Caller, task domain.Task) (privacy.TaskView, error) {
	owner, err := s.Store.GetPrincipal(ctx, task.CreatedBy)
	if err != nil {
		return privacy.TaskView{}, err
	}
	reservations, err := s.Store.ReservationsForTask(ctx, task.ID)
	if err != nil {
		return privacy.TaskView{}, err
	}
	scopes := make([]string, 0, len(reservations))
	for _, r := range reservations {
		scopes = append(scopes, r.Resource())
	}

	proj := privacy.TaskProjection{
		Owner:     privacy.Owner{PrincipalID: owner.ID, Handle: owner.Handle},
		Scopes:    scopes,
		DependsOn: task.DependsOn,
	}
	// The latest attempt, not the active one: a finished task has no active attempt, and its
	// commit and branch are the whole point of looking at it.
	if attempt, err := s.Store.LatestAttempt(ctx, task.ID); err == nil {
		proj.Branch = attempt.Branch
		proj.CommitSHA = attempt.CommitSHA
		proj.Harness = attempt.Harness
	} else if !errors.Is(err, domain.ErrNotFound) {
		return privacy.TaskView{}, err
	}

	self := c.Principal.ID == owner.ID
	if self || task.Visibility.AtLeast(domain.VisibilityTeamArtifacts) {
		if proj.Artifacts, err = s.Store.ListArtifacts(ctx, task.ID); err != nil {
			return privacy.TaskView{}, err
		}
		if proj.Validation, err = s.Store.ListValidation(ctx, task.ID); err != nil {
			return privacy.TaskView{}, err
		}
	}
	return privacy.ProjectTask(c.Viewer(), task, proj), nil
}

// TaskView is the exported single-task projection.
func (s *Service) TaskView(ctx context.Context, c Caller, taskID domain.ID) (privacy.TaskView, error) {
	task, err := s.Store.GetTask(ctx, taskID)
	if err != nil {
		return privacy.TaskView{}, err
	}
	return s.taskView(ctx, c, task)
}

// ListTaskViews projects a filtered task list.
func (s *Service) ListTaskViews(ctx context.Context, c Caller, projectID domain.ID, f db.ListTasksFilter) ([]privacy.TaskView, error) {
	tasks, err := s.Store.ListTasks(ctx, projectID, f)
	if err != nil {
		return nil, err
	}
	owners := make([]domain.ID, 0, len(tasks))
	for _, t := range tasks {
		owners = append(owners, t.CreatedBy)
	}
	principals, err := s.Store.PrincipalsByID(ctx, owners)
	if err != nil {
		return nil, err
	}
	reservations, err := s.Store.ListReservations(ctx, projectID)
	if err != nil {
		return nil, err
	}
	scopesByTask := map[domain.ID][]string{}
	for _, r := range reservations {
		scopesByTask[r.TaskID] = append(scopesByTask[r.TaskID], r.Resource())
	}

	out := make([]privacy.TaskView, 0, len(tasks))
	for _, t := range tasks {
		owner := principals[t.CreatedBy]
		out = append(out, privacy.ProjectTask(c.Viewer(), t, privacy.TaskProjection{
			Owner:  privacy.Owner{PrincipalID: owner.ID, Handle: owner.Handle},
			Scopes: scopesByTask[t.ID],
		}))
	}
	return out, nil
}
