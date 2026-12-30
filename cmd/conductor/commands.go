package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aburan28/conductor/internal/checkpoint"
	"github.com/aburan28/conductor/internal/client"
	"github.com/aburan28/conductor/internal/coord"
	"github.com/aburan28/conductor/internal/db"
	"github.com/aburan28/conductor/internal/domain"
	"github.com/aburan28/conductor/internal/localstate"
	"github.com/aburan28/conductor/internal/privacy"
)

// scopeFlag collects repeatable --scope values.
type scopeFlag []domain.ScopeRequest

func (s *scopeFlag) String() string { return "" }

func (s *scopeFlag) Set(v string) error {
	mode := domain.ModeWriteExclusive
	resource := v
	// "path/to/file.go:read" selects a mode without a second flag.
	if idx := strings.LastIndex(v, ":"); idx > 0 {
		switch suffix := v[idx+1:]; suffix {
		case "read", "read_shared":
			resource, mode = v[:idx], domain.ModeReadShared
		case "write", "write_exclusive":
			resource, mode = v[:idx], domain.ModeWriteExclusive
		case "review", "review_shared":
			resource, mode = v[:idx], domain.ModeReviewShared
		case "protected", "protected_exclusive":
			resource, mode = v[:idx], domain.ModeProtectedExclusive
		case "speculative", "speculative_write":
			resource, mode = v[:idx], domain.ModeSpeculativeWrite
		}
	}
	*s = append(*s, domain.ScopeRequest{Resource: resource, Mode: mode})
	return nil
}

// ---------------------------------------------------------------------------
// status
// ---------------------------------------------------------------------------

func cmdStatus(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	var summary coord.StatusSummary
	if err := api.Get(ctx, "/v1/projects/"+ref+"/status", &summary); err != nil {
		return err
	}
	if *asJSON {
		return emit(summary)
	}

	fmt.Printf("%s\n\n", summary.Project)

	if len(summary.Counts) > 0 {
		keys := make([]string, 0, len(summary.Counts))
		for k := range summary.Counts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s %d", k, summary.Counts[k]))
		}
		fmt.Printf("  %s\n\n", strings.Join(parts, "   "))
	}

	if len(summary.Active) > 0 {
		fmt.Println("In flight")
		for _, t := range summary.Active {
			printTaskLine(t)
		}
		fmt.Println()
	}
	if len(summary.Ready) > 0 {
		fmt.Println("Ready")
		for _, t := range summary.Ready {
			printTaskLine(t)
		}
		fmt.Println()
	}
	if len(summary.Conflicts) > 0 {
		fmt.Println("Conflicts")
		for _, c := range summary.Conflicts {
			printConflict(c)
		}
		fmt.Println()
	}
	if len(summary.Presence) > 0 {
		fmt.Println("Live now")
		for _, p := range summary.Presence {
			printPresence(p)
		}
	}
	printQuotaStatus(ctx, api, ref)
	printStatusNextStep(os.Stdout, summary)
	return nil
}

// issueWeb is the GitHub web address issue links are printed under; taskList sets it from the
// project's issue sync status, so a GitHub Enterprise host is linked right. Empty means
// github.com.
var issueWeb string

func printTaskLine(t privacy.TaskView) {
	title := t.Title
	if title == "" {
		title = "(private)"
	}
	fmt.Printf("  %-8s %-18s %-10s %s\n", t.Ref, t.Status, t.Owner, title)
	if len(t.Scopes) > 0 {
		fmt.Printf("           %s\n", strings.Join(t.Scopes, "  "))
	}
	if t.PullRequestURL != "" {
		fmt.Printf("           %s (%s)\n", t.PullRequestURL, t.PullRequestState)
	}
	if u := issueLink(issueWeb, t.ExternalRef); u != "" {
		fmt.Printf("           issue %s\n", u)
	}
}

func printConflict(c privacy.ConflictView) {
	fmt.Printf("  [%s] %s ↔ %s (%s)\n", c.Severity, c.Mine.TaskRef, c.Other.TaskRef, c.Other.Owner)
	fmt.Printf("           %s → %s\n", c.Reason, c.Suggestion)
	if len(c.Resources) > 0 {
		fmt.Printf("           %s\n", strings.Join(c.Resources, "  "))
	}
}

func printPresence(p domain.PresenceEntry) {
	task := p.TaskRef
	if p.TaskTitle != "" {
		task += " — " + p.TaskTitle
	} else if p.TaskRef != "" {
		task += " — (private)"
	}
	sponsor := ""
	if p.SponsoredBy != "" {
		sponsor = " for " + p.SponsoredBy
	}
	fmt.Printf("  %-12s %-12s %-10s %s\n", p.Principal, p.Harness+sponsor, p.State, task)
	if len(p.Scopes) > 0 {
		fmt.Printf("           %s\n", strings.Join(p.Scopes, "  "))
	}
}

// ---------------------------------------------------------------------------
// presence
// ---------------------------------------------------------------------------

func cmdPresence(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("presence", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	watch := fs.Bool("watch", false, "refresh every few seconds")
	if err := fs.Parse(args); err != nil {
		return err
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	show := func() error {
		var out struct {
			Presence []domain.PresenceEntry `json:"presence"`
		}
		if err := api.Get(ctx, "/v1/projects/"+ref+"/presence", &out); err != nil {
			return err
		}
		if *asJSON {
			return emit(out.Presence)
		}
		if len(out.Presence) == 0 {
			fmt.Println("No live sessions.")
			return nil
		}
		for _, p := range out.Presence {
			printPresence(p)
		}
		return nil
	}

	if !*watch {
		return show()
	}
	for {
		fmt.Print("\033[H\033[2J") // clear
		fmt.Printf("%s — %s\n\n", ref, time.Now().Format(time.Kitchen))
		if err := show(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(3 * time.Second):
		}
	}
}

// ---------------------------------------------------------------------------
// check
// ---------------------------------------------------------------------------

func cmdCheck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	summary := fs.String("summary", "", "one sentence describing the work")
	externalRef := fs.String("ref", "", "issue key, if any")
	asJSON := fs.Bool("json", false, "machine-readable output")
	var scopes scopeFlag
	fs.Var(&scopes, "scope", "resource you intend to touch (repeatable), e.g. path:internal/api.go or dir:internal/router:read")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `conductor check — can I start this work?

Runs the duplicate and conflict engine without changing anything. Exit code 0 means go,
3 means someone else is already there.

  conductor check --summary "add retry-aware routing" --scope dir:internal/router

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *summary == "" && len(scopes) == 0 {
		return errors.New("nothing to check: pass --summary and/or --scope")
	}

	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	var decision coord.IntentDecision
	if err := api.Post(ctx, "/v1/projects/"+ref+"/intents/check", map[string]any{
		"summary": *summary, "scopes": []domain.ScopeRequest(scopes), "external_ref": *externalRef,
	}, &decision); err != nil {
		return err
	}
	if *asJSON {
		return emit(decision)
	}

	switch decision.Outcome {
	case domain.OutcomeAllow:
		fmt.Println("Clear. Nothing else in flight touches this.")
		return nil
	case domain.OutcomeAllowWithWarning:
		fmt.Printf("Proceed with care: %s\n", decision.Reason)
	case domain.OutcomeCoordinate:
		fmt.Printf("Go ahead — and you are not alone here: %s\n", decision.Reason)
	default:
		fmt.Printf("%s: %s\n", decision.Outcome, decision.Reason)
	}
	if decision.Advice != "" {
		fmt.Printf("\n  %s\n", decision.Advice)
	}
	for _, d := range decision.Duplicates {
		title := d.Title
		if title == "" {
			title = "(private)"
		}
		kind := "similar"
		if d.Exact {
			kind = "identical"
		}
		fmt.Printf("\n  %-9s %s  %s  owner %s  [%s]\n", kind, d.TaskRef, title, d.Owner, d.Status)
	}
	for _, c := range decision.Conflicts {
		fmt.Printf("\n  %-9s %s\n", c.Outcome, describeHolding(c))
	}
	for _, ch := range decision.Channels {
		fmt.Printf("\n  channel   %s  %s\n", ch.Ref, ch.Topic)
		fmt.Printf("            conductor channel show %s\n", ch.Ref)
	}
	if len(decision.Channels) == 0 && decision.Outcome == domain.OutcomeCoordinate {
		fmt.Printf("\n  A coordination channel opens when you start work (conductor channel list).\n")
	}

	if decision.Outcome.Blocks() {
		// Exit 3 so a hook or wrapper can stop the edit without treating this as a crash.
		os.Exit(3)
	}
	return nil
}

// describeHolding says who holds a contested resource and in what way. Finished work waiting
// to merge reads differently from work in progress, because the right response differs: the
// holder is not editing, their changes are sitting in a pull request.
func describeHolding(c db.ScopeConflict) string {
	if c.PendingMerge() {
		line := fmt.Sprintf("%s changed in %s's %s, waiting to merge (%s)",
			c.ResourceKey, c.HolderOwner, c.HolderTaskRef, c.HolderStatus)
		if c.HolderPullRequest != "" {
			line += " — " + c.HolderPullRequest
		}
		return line
	}
	return fmt.Sprintf("%s held by %s for %s (%s)", c.ResourceKey, c.HolderOwner, c.HolderTaskRef, c.HolderMode)
}

// ---------------------------------------------------------------------------
// conflicts
// ---------------------------------------------------------------------------

func cmdConflicts(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("conflicts", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	resolve := fs.String("resolve", "", "conflict id to resolve")
	state := fs.String("state", "resolved", "acknowledged | resolved | ignored")
	note := fs.String("note", "", "why (required when ignoring)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	if *resolve != "" {
		var out map[string]any
		if err := api.Post(ctx, "/v1/conflicts/"+*resolve+"/resolve",
			map[string]any{"state": *state, "note": *note}, &out); err != nil {
			return err
		}
		fmt.Printf("Conflict %s marked %s.\n", *resolve, *state)
		return nil
	}

	var out struct {
		Conflicts []privacy.ConflictView `json:"conflicts"`
	}
	if err := api.Get(ctx, "/v1/projects/"+ref+"/conflicts", &out); err != nil {
		return err
	}
	if *asJSON {
		return emit(out.Conflicts)
	}
	if len(out.Conflicts) == 0 {
		fmt.Println("No open conflicts.")
		return nil
	}
	for _, c := range out.Conflicts {
		printConflict(c)
		fmt.Printf("           id %s\n\n", c.ID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// task
// ---------------------------------------------------------------------------

func cmdTask(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: conductor task <list|show|create|claim|release|done|reopen|handoff|assign|export|link-pr|unlink-pr>")
	}
	sub, rest := args[0], args[1:]

	switch sub {
	case "list":
		return taskList(ctx, rest)
	case "show":
		return taskShow(ctx, rest)
	case "create":
		return taskCreate(ctx, rest)
	case "claim":
		return taskClaim(ctx, rest)
	case "release":
		return taskRelease(ctx, rest)
	case "done":
		return taskDone(ctx, rest)
	case "reopen":
		return taskReopen(ctx, rest)
	case "handoff":
		return taskHandoff(ctx, rest)
	case "assign":
		return cmdTaskAssign(ctx, rest)
	case "export":
		return taskExport(ctx, rest)
	case "link-pr":
		return taskLinkPR(ctx, rest)
	case "unlink-pr":
		return taskUnlinkPR(ctx, rest)
	default:
		return fmt.Errorf("unknown task subcommand %q", sub)
	}
}

func taskList(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("task list", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	all := fs.Bool("all", false, "include finished tasks")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	query := client.Query("open", boolStr(!*all))
	var out struct {
		Tasks []privacy.TaskView `json:"tasks"`
	}
	if err := api.Get(ctx, "/v1/projects/"+ref+"/tasks"+query, &out); err != nil {
		return err
	}
	if *asJSON {
		return emit(out.Tasks)
	}
	if len(out.Tasks) == 0 {
		fmt.Println("No tasks.")
		return nil
	}
	for _, t := range out.Tasks {
		if issueLink("", t.ExternalRef) != "" {
			var sync struct {
				Web string `json:"web"`
			}
			if err := api.Get(ctx, "/v1/projects/"+ref+"/github/issues", &sync); err == nil {
				issueWeb = sync.Web
			}
			break
		}
	}
	for _, t := range out.Tasks {
		printTaskLine(t)
	}
	return nil
}

func taskShow(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("task show", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	asJSON := fs.Bool("json", false, "machine-readable output")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) < 1 {
		return errors.New("usage: conductor task show <ref>")
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	if *asJSON {
		var view privacy.TaskView
		if err := api.Get(ctx, "/v1/tasks/"+positional[0]+client.Query("project", ref), &view); err != nil {
			return err
		}
		return emit(view)
	}
	card, err := api.Raw(ctx, "/v1/tasks/"+positional[0]+"/card"+client.Query("project", ref))
	if err != nil {
		return err
	}
	fmt.Print(string(card))
	// The card names an imported task's issue by its external_ref; give the link too. A task
	// with no GitHub issue (or no GitHub App here) answers 404, and prints nothing more.
	var issue struct {
		URL   string `json:"url"`
		State string `json:"state"`
	}
	if err := api.Get(ctx, "/v1/tasks/"+positional[0]+"/issue"+client.Query("project", ref), &issue); err == nil && issue.URL != "" {
		fmt.Printf("\nIssue: %s", issue.URL)
		if issue.State != "" {
			fmt.Printf(" (%s)", issue.State)
		}
		fmt.Println()
	}
	return nil
}

func taskCreate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("task create", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	title := fs.String("title", "", "task title")
	objective := fs.String("objective", "", "what done looks like")
	externalRef := fs.String("ref", "", "issue key")
	visibility := fs.String("visibility", "", "private | team_summary | team_artifacts")
	priority := fs.Int("priority", 0, "higher dispatches first")
	ready := fs.Bool("ready", true, "mark the task ready for dispatch")
	asJSON := fs.Bool("json", false, "machine-readable output")
	var scopes scopeFlag
	fs.Var(&scopes, "scope", scopeFlagHelp)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *title == "" {
		return errors.New("--title is required")
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	status := domain.TaskProposed
	if *ready {
		status = domain.TaskReady
	}
	var view privacy.TaskView
	if err := api.Post(ctx, "/v1/projects/"+ref+"/tasks", map[string]any{
		"title": *title, "objective": *objective, "external_ref": *externalRef,
		"visibility": *visibility, "priority": *priority, "status": status,
		"scopes": []domain.ScopeRequest(scopes),
	}, &view); err != nil {
		return err
	}
	if *asJSON {
		return emit(view)
	}
	fmt.Printf("Created %s — %s\n", view.Ref, view.Title)
	return nil
}

func taskClaim(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("task claim", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	next := fs.Bool("next", false, "claim the highest-priority ready task")
	asJSON := fs.Bool("json", false, "machine-readable output")
	var scopes scopeFlag
	fs.Var(&scopes, "scope", scopeFlagHelp)
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	// Inside a wrapped session the claim is bound to it at once, and the session's heartbeat
	// keeps it alive. From a plain shell it is recorded against this checkout, and the next
	// `conductor wrap` here adopts it.
	sessionID := os.Getenv("CONDUCTOR_SESSION_ID")
	body := map[string]any{
		"harness": "cli", "role": string(domain.RoleImplementer),
		"scopes": []domain.ScopeRequest(scopes), "allow_warnings": true,
		"session_id": sessionID, "worktree_path": worktreeRoot(ctx),
	}
	path := "/v1/projects/" + ref + "/claim-next"
	if !*next {
		if len(positional) < 1 {
			return errors.New("usage: conductor task claim <ref> | conductor task claim --next")
		}
		path = "/v1/tasks/" + positional[0] + "/claim" + client.Query("project", ref)
	}

	var out struct {
		Task  privacy.TaskView `json:"task"`
		Fence domain.Fence     `json:"fence"`
		Lease domain.Lease     `json:"lease"`
	}
	if err := api.Post(ctx, path, body, &out); err != nil {
		return err
	}
	if *asJSON {
		return emit(out)
	}
	fmt.Printf("Claimed %s — %s\n", out.Task.Ref, out.Task.Title)
	fmt.Printf("  lease   %s  epoch %d  expires %s\n",
		out.Fence.LeaseID, out.Fence.FencingEpoch, out.Lease.ExpiresAt.Format(time.Kitchen))
	if len(out.Task.Scopes) > 0 {
		fmt.Printf("  holding %s\n", strings.Join(out.Task.Scopes, "  "))
	}
	if sessionID != "" {
		fmt.Printf("\n  Held by this session: its heartbeat keeps the claim alive while the session runs.\n")
	} else {
		fmt.Printf("\n  No session holds this claim yet, so it lapses at %s unless one adopts it.\n"+
			"  Run `conductor wrap <tool>` in this checkout: the session takes the claim over and\n"+
			"  keeps it alive while it runs. `conductor task release %s` hands it back.\n",
			out.Lease.ExpiresAt.Local().Format(time.Kitchen), out.Task.Ref)
	}
	fmt.Printf("  When the work is merged: `conductor task done %s` (automatic with the GitHub App).\n", out.Task.Ref)
	return nil
}

func taskRelease(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("task release", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	state := fs.String("state", "", "next task status (default: decided by policy)")
	note := fs.String("note", "", "why you are handing it back")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) < 1 {
		return errors.New("usage: conductor task release <ref>")
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	var out map[string]any
	if err := api.Post(ctx, "/v1/tasks/"+positional[0]+"/release"+client.Query("project", ref),
		map[string]any{"next_status": *state, "reason": *note}, &out); err != nil {
		return err
	}
	fmt.Printf("Released %s. Its reserved scopes are free immediately.\n", positional[0])
	return nil
}

// taskDone marks a task's work as landed. With the GitHub App linked this happens by itself
// when the pull request merges; this is the same step by hand, for a repository without the
// app or work that landed some other way. It releases the task's territory.
func taskDone(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("task done", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) < 1 {
		return errors.New("usage: conductor task done <ref>")
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}
	taskPath := "/v1/tasks/" + positional[0]
	var view privacy.TaskView
	if err := api.Get(ctx, taskPath+client.Query("project", ref), &view); err != nil {
		return err
	}

	switch {
	case view.Status == domain.TaskDone:
		fmt.Printf("%s is already done.\n", view.Ref)
		return nil
	case db.PendingMerge(view.Status):
		// Finished work waiting to merge: an ordinary status change.
		if err := api.Post(ctx, taskPath+"/transition"+client.Query("project", ref),
			map[string]any{"status": domain.TaskDone}, &view); err != nil {
			return err
		}
	case view.Status == domain.TaskClaimed || view.Status == domain.TaskRunning || view.Status.IsBlocked():
		// Still claimed: ending the claim and completing the task are one step.
		var out struct {
			Task privacy.TaskView `json:"task"`
		}
		if err := api.Post(ctx, taskPath+"/complete"+client.Query("project", ref), nil, &out); err != nil {
			return err
		}
		view = out.Task
	default:
		return fmt.Errorf("%s is %s: nothing has been done on it yet, so it cannot be marked done "+
			"(cancel it with the dashboard, or claim it first)", view.Ref, view.Status)
	}
	fmt.Printf("%s is done. Its reserved scopes are free.\n", view.Ref)
	return nil
}

// taskReopen sends finished-but-unmerged work back: review asked for changes after the
// attempt ended. The task returns to ready (claimable again) and keeps its territory, because
// its branch still carries the edits.
func taskReopen(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("task reopen", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) < 1 {
		return errors.New("usage: conductor task reopen <ref>")
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}
	var view privacy.TaskView
	if err := api.Post(ctx, "/v1/tasks/"+positional[0]+"/transition"+client.Query("project", ref),
		map[string]any{"status": domain.TaskReady}, &view); err != nil {
		return err
	}
	fmt.Printf("%s is back in the queue (ready). It keeps its reserved scopes; claim it to carry on.\n", view.Ref)
	return nil
}

func taskHandoff(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("task handoff", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	to := fs.String("to", "", "target harness, e.g. codex")
	nextAction := fs.String("next", "", "what the next session should do first")
	note := fs.String("note", "", "one completed-work note")
	tier := fs.String("require-tier", "", "offer the work to a session at this tier or above")
	effort := fs.String("require-effort", "", "offer the work to a session that can run at this effort")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) < 1 {
		return errors.New("usage: conductor task handoff <ref> --to <harness>")
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	bundle := map[string]any{"recommended_next_action": *nextAction}
	if *note != "" {
		bundle["completed_work"] = []string{*note}
	}
	body := map[string]any{"to_harness": *to, "bundle": bundle}
	// A handoff that names a floor is a delegation: the server packages the bundle and then
	// offers the task to a session that clears the floor.
	if *tier != "" || *effort != "" {
		body["require"] = map[string]any{"tier": *tier, "reasoning_effort": *effort}
	}

	var out coord.DelegateResult
	if err := api.Post(ctx, "/v1/tasks/"+positional[0]+"/handoff"+client.Query("project", ref),
		body, &out); err != nil {
		return err
	}
	target := *to
	if target == "" {
		target = "whoever picks it up next"
	}
	fmt.Printf("Handed %s off to %s. The bundle carries decisions and open questions, not your chat.\n",
		positional[0], target)
	switch {
	case out.Assignment != nil:
		fmt.Printf("  Offered to %s (%s), which meets %s.\n",
			out.Choice.Principal, orDash(out.Choice.Model), out.Assignment.Requirement.Describe())
	case out.Unplaced != "":
		// The bundle is written either way; say plainly that the work is sitting ready.
		fmt.Printf("  Not offered to anyone: %s\n", out.Unplaced)
		// Per-session reasons, not just the global ceiling: with `--to codex` the ceiling
		// can look sufficient while every live session is on the wrong harness.
		if out.Choice != nil {
			for _, r := range out.Choice.Rejected {
				fmt.Printf("    %-12s %s\n", r.Principal, r.Reason)
			}
		}
		fmt.Println("  The task is ready for whoever can take it.")
	}
	return nil
}

func taskExport(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("task export", flag.ExitOnError)
	project := fs.String("project", "", "project id or slug")
	output := fs.String("output", "", "write to a file instead of stdout")
	positional, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(positional) < 1 {
		return errors.New("usage: conductor task export <ref> [--output task.md]")
	}
	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef(*project, creds)
	if err != nil {
		return err
	}

	card, err := api.Raw(ctx, "/v1/tasks/"+positional[0]+"/card"+client.Query("project", ref))
	if err != nil {
		return err
	}
	if *output == "" {
		fmt.Print(string(card))
		return nil
	}
	if err := os.WriteFile(*output, card, 0o644); err != nil {
		return err
	}
	fmt.Printf("Wrote %s\n", *output)
	return nil
}

// ---------------------------------------------------------------------------
// scope
// ---------------------------------------------------------------------------

func cmdScope(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: conductor scope <add|list>")
	}
	sub, rest := args[0], args[1:]

	api, creds, err := mustClient()
	if err != nil {
		return err
	}

	switch sub {
	case "list":
		fs := flag.NewFlagSet("scope list", flag.ExitOnError)
		project := fs.String("project", "", "project id or slug")
		asJSON := fs.Bool("json", false, "machine-readable output")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		ref, err := projectRef(*project, creds)
		if err != nil {
			return err
		}
		var out struct {
			Reservations []domain.ScopeReservation `json:"reservations"`
		}
		if err := api.Get(ctx, "/v1/projects/"+ref+"/reservations", &out); err != nil {
			return err
		}
		if *asJSON {
			return emit(out.Reservations)
		}
		if len(out.Reservations) == 0 {
			fmt.Println("Nothing reserved.")
			return nil
		}
		for _, r := range out.Reservations {
			fmt.Printf("  %-40s %-20s %s\n", r.Resource(), r.Mode, r.Source)
		}
		return nil

	case "add":
		fs := flag.NewFlagSet("scope add", flag.ExitOnError)
		project := fs.String("project", "", "project id or slug")
		var scopes scopeFlag
		fs.Var(&scopes, "scope", scopeFlagHelp)
		positional, err := parseFlags(fs, rest)
		if err != nil {
			return err
		}
		if len(positional) < 1 {
			return errors.New("usage: conductor scope add <task-ref> --scope path:file.go")
		}
		// Bare resources after the task ref are treated as scopes, so both
		// `scope add T-1 path:a.go` and `scope add T-1 --scope path:a.go` work.
		for _, arg := range positional[1:] {
			_ = scopes.Set(arg)
		}
		if len(scopes) == 0 {
			return errors.New("no scopes given")
		}
		ref, err := projectRef(*project, creds)
		if err != nil {
			return err
		}

		var result coord.ExpandScopeResult
		err = api.Post(ctx, "/v1/tasks/"+positional[0]+"/scopes"+client.Query("project", ref),
			map[string]any{"scopes": []domain.ScopeRequest(scopes), "source": "declared"}, &result)
		if err != nil {
			var apiErr *client.APIError
			if errors.As(err, &apiErr) && apiErr.Blocked() {
				fmt.Printf("Blocked: %s\n", result.Advice)
				for _, c := range result.Conflicts {
					fmt.Printf("  %s held by %s for %s\n", c.ResourceKey, c.HolderOwner, c.HolderTaskRef)
				}
				os.Exit(3)
			}
			return err
		}
		fmt.Printf("Reserved %d resource(s).\n", len(result.Granted))
		for _, c := range result.Conflicts {
			fmt.Printf("  warning: overlaps %s (%s by %s)\n", c.ResourceKey, c.HolderMode, c.HolderOwner)
		}
		return nil

	default:
		return fmt.Errorf("unknown scope subcommand %q", sub)
	}
}

// ---------------------------------------------------------------------------
// wrap
// ---------------------------------------------------------------------------

// cmdWrap registers a session, heartbeats in the background, and launches the requested tool
// (DESIGN.md §17.1).
//
// The heartbeat is a direct HTTP call from this process, not an MCP tool. A model should
// never spend tokens telling the server it is still alive (§7.2).
func cmdWrap(ctx context.Context, args []string) error {
	// Capability flags are parsed off the front only. Everything from the harness name
	// onwards belongs to the harness — `conductor wrap claude --model opus` must pass
	// `--model opus` to Claude, not eat it here.
	original := args
	declared, args := parseWrapFlags(args)
	// The consumed prefix is replayed verbatim if `conductor resume` ever relaunches this
	// session, so a revived wrap advertises the same capabilities it registered with.
	conductorFlags := original[:len(original)-len(args)]
	if len(args) == 0 {
		return errors.New("usage: conductor wrap [--model M] [--effort E] <harness> [args…]")
	}
	// Without this, a mistyped Conductor flag becomes the harness name and surfaces as a
	// baffling "executable file not found: --moddel".
	if strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("unknown flag %q before the harness name; "+
			"conductor wrap accepts --model, --effort, --max-effort, --alias, and --role", args[0])
	}
	tool, toolArgs := args[0], args[1:]
	// A project bound to an isolated account runs the harness from that account's state
	// directory; applied before anything reads the harness's environment.
	if extra := applyAccount(tool, worktreeRoot(ctx), toolArgs); len(extra) > 0 {
		toolArgs = append(extra, toolArgs...)
	}

	api, creds, err := mustClient()
	if err != nil {
		return err
	}
	ref, err := projectRef("", creds)
	if err != nil {
		return err
	}

	branch, _ := gitOutput(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	baseSHA, _ := gitOutput(ctx, "rev-parse", "HEAD")
	host, _ := os.Hostname()
	caps := detectCapabilities(declared, toolArgs)

	var session domain.Session
	if err := api.Post(ctx, "/v1/projects/"+ref+"/sessions", map[string]any{
		"harness": tool, "machine_id": host, "branch": branch, "base_sha": baseSHA,
		"capabilities": caps,
	}, &session); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Conductor session %s registered for %s. Teammates can see that you are here.\n",
		session.ID[:8], tool)
	printCapabilityNotice(session)
	// "claim, then wrap": a claim made in this checkout before the session existed is
	// carried by this session from now on, so its heartbeat keeps the claim alive.
	root := worktreeRoot(ctx)
	adoptClaims(ctx, api, session.ID, root)

	// Admission: if the project caps how many sessions run at once, take a ticket and wait
	// for a slot before launching. The sidecar heartbeats the ticket so the slot is not
	// reclaimed while the session runs; a closed session releases it (`admission` below).
	admission := admitSession(ctx, api, ref, session.ID, tool, caps.Model)

	// paused is flipped by SIGUSR1/SIGUSR2 from `conductor pause` and `conductor resume`.
	// While paused this sidecar keeps heartbeating as waiting_for_input: the session is
	// present but must not be offered work, and presence should say why nothing is moving.
	var paused atomic.Bool

	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	defer stopHeartbeat()
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				state := domain.SessionWorking
				if paused.Load() {
					state = domain.SessionWaitingForInput
				}
				b, _ := gitOutput(heartbeatCtx, "rev-parse", "--abbrev-ref", "HEAD")
				// The heartbeat renews the session and every claim it holds, and reports
				// which paths the working tree has touched since the session started, so an
				// interactive session feeds merge-risk detection the way a runner does.
				body := map[string]any{"state": string(state), "branch": b}
				if paths := observedPaths(heartbeatCtx, root, baseSHA); paths != nil {
					body["changed_paths"] = paths
				}
				_ = api.Post(heartbeatCtx, "/v1/sessions/"+session.ID+"/heartbeat", body, nil)
				admission.heartbeat(heartbeatCtx)
			}
		}
	}()

	// Use a detached context so the session is closed even when the user hit Ctrl-C.
	closeSession := func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = api.Post(closeCtx, "/v1/sessions/"+session.ID+"/close", nil, nil)
		admission.release(closeCtx)
	}

	// Auto-mount Conductor's MCP tools inside the session so the agent can claim, reserve,
	// and report from within its own run — unless the user already passed an MCP config.
	mcpArgs, mcpCleanup := wrapMCPArgs(tool, toolArgs, session.ID, ref, creds.Endpoint)
	defer mcpCleanup()
	launchArgs := append(append([]string(nil), toolArgs...), mcpArgs...)

	cmd := exec.CommandContext(ctx, tool, launchArgs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(),
		"CONDUCTOR_SESSION_ID="+session.ID,
		"CONDUCTOR_PROJECT="+ref,
		"CONDUCTOR_HARNESS="+tool,
	)
	// Project secrets from the encrypted vault (contributor+). Failure is non-fatal: a
	// vault that is empty or unavailable must not block an interactive wrap.
	if secretEnv, err := fetchSecretEnv(ctx, ref); err != nil {
		fmt.Fprintf(os.Stderr, "conductor: project secrets not loaded into this session: %v\n", err)
	} else if len(secretEnv) > 0 {
		for _, name := range sortedMapKeys(secretEnv) {
			cmd.Env = append(cmd.Env, name+"="+secretEnv[name])
		}
	}

	// Token usage. The harness writes its own usage log as it runs; this sidecar reads that
	// log — numbers, model, timestamp, nothing else — and reports hourly buckets, so the
	// team's usage is one report rather than three tools' private counters. Off with
	// CONDUCTOR_USAGE=off.
	var collector *usageCollector
	if !usageDisabled(os.Getenv) {
		launchDir, _ := os.Getwd()
		collector = newUsageCollector(api, session.ID, tool, launchDir)
		go collector.run(heartbeatCtx, time.Minute)
	}

	if err := cmd.Start(); err != nil {
		stopHeartbeat()
		closeSession()
		return err
	}

	// Record the session locally so `conductor pause` and `conductor resume` can find it.
	// Losing the record only loses pause/resume for this session, so a failure here is a
	// warning, never a reason to kill a session that has already started.
	cwd, _ := os.Getwd()
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil {
		pgid = 0
	}
	rec := localstate.Record{
		ID: session.ID, Harness: tool, Command: tool,
		Args: toolArgs, ResumeArgs: localstate.ResumeInvocation(tool), WrapFlags: conductorFlags,
		Cwd: cwd, PID: cmd.Process.Pid, PGID: pgid, WrapPID: os.Getpid(),
		TTY: localstate.CurrentTTY(), TermProgram: os.Getenv("TERM_PROGRAM"),
		SessionID: session.ID, Project: ref,
		Wrapped: true, Status: localstate.StatusRunning, StartedAt: time.Now(),
	}
	if err := localstate.Save(rec); err != nil {
		fmt.Fprintf(os.Stderr, "conductor: pause/resume unavailable for this session: %v\n", err)
	}

	// Portability. The sidecar checkpoints the conversation and the working tree every
	// few minutes into ~/.conductor/checkpoints, so a usage limit, a dead machine, or a
	// change of harness is a `conductor checkpoint resume` away. Local only; off with
	// CONDUCTOR_CHECKPOINT=off.
	var checkpointer *wrapCheckpointer
	if !checkpoint.Disabled(os.Getenv) {
		checkpointer = newWrapCheckpointer(tool, cwd, cmd.Process.Pid,
			checkpoint.ConductorRef{Project: ref, SessionID: session.ID})
		go checkpointer.run(heartbeatCtx, checkpoint.IntervalFromEnv(os.Getenv))
	}
	startQuotaWatch(heartbeatCtx, api, ref, session.ID, tool, cwd, cmd.Process.Pid)

	// SIGUSR1 pauses: SIGSTOP to the child only, so this sidecar keeps running and the shell
	// never reclaims the terminal — which is what lets SIGCONT later hand the keyboard
	// straight back. SIGUSR2 wakes. Both report the state change immediately rather than
	// waiting for the next tick.
	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGUSR1, syscall.SIGUSR2)
	defer signal.Stop(sigCh)
	go func() {
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case sig := <-sigCh:
				state := domain.SessionWorking
				if sig == syscall.SIGUSR1 {
					_ = syscall.Kill(cmd.Process.Pid, syscall.SIGSTOP)
					paused.Store(true)
					state = domain.SessionWaitingForInput
				} else {
					_ = syscall.Kill(cmd.Process.Pid, syscall.SIGCONT)
					paused.Store(false)
				}
				_ = api.Post(heartbeatCtx, "/v1/sessions/"+session.ID+"/heartbeat",
					map[string]any{"state": string(state)}, nil)
			}
		}
	}()

	// Decide the session's fate on the way down. A machine shutdown (SIGTERM from
	// init/systemd/launchd) or a closed terminal / dropped SSH connection (SIGHUP) should
	// KEEP the session for resume; a deliberate interrupt (SIGINT / Ctrl-C) should FORGET it,
	// matching a normal quit. The handler records that intent *before* it tears the harness
	// down, so the exit path never has to guess: the child cannot die (and cmd.Wait cannot
	// return) until after outcome is set. `captured` lets the exit path wait for a shutdown
	// backup to finish before it calls os.Exit.
	const (
		outcomeUnset int32 = iota
		outcomeKeep
		outcomeForget
	)
	var outcome atomic.Int32
	captured := make(chan struct{})
	termCh := make(chan os.Signal, 3)
	signal.Notify(termCh, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	defer signal.Stop(termCh)
	go func() {
		// Wait on the signal alone, not on heartbeatCtx: this process's context is cancelled
		// only by SIGINT/SIGTERM (main's NotifyContext), which are the very signals delivered
		// here too — so selecting on ctx.Done() would race the signal and could drop the
		// keep/forget intent. On a clean exit no signal arrives and this goroutine simply ends
		// with the process.
		sig, ok := <-termCh
		if !ok {
			return
		}
		keep := sig != syscall.SIGINT
		if keep {
			outcome.Store(outcomeKeep)
			if checkpointer != nil {
				checkpointer.final(checkpoint.ReasonSignal)
			}
			if err := localstate.KeepForResume(rec); err != nil {
				fmt.Fprintf(os.Stderr, "conductor: could not save this session for resume: %v\n", err)
			} else {
				fmt.Fprintf(os.Stderr, "\nConductor saved this session; `conductor resume` reopens it.\n")
			}
			// Push off-host synchronously here (bounded), so a terminated cloud instance's
			// records reach S3 before the process goes away. close(captured) then releases the
			// exit path.
			backupOnShutdown(rec)
		} else {
			outcome.Store(outcomeForget)
		}
		close(captured)
		// Tear the harness down. SIGCONT first in case it was paused (SIGSTOP'd by
		// `conductor pause`), or a stopped child would ignore the term signal and hang
		// cmd.Wait. main's ctx cancellation also kills the child on SIGTERM/SIGINT, but not on
		// SIGHUP, so this is what guarantees teardown there.
		_ = syscall.Kill(cmd.Process.Pid, syscall.SIGCONT)
		_ = syscall.Kill(cmd.Process.Pid, syscall.SIGTERM)
	}()

	runErr := cmd.Wait()

	// Decide the record's fate (the exit-code path below calls os.Exit, which skips defers).
	// The handler above sets `outcome` before it kills the child, so on a signal-driven exit
	// the intent is already recorded. When a signal killed the child but no intent is set yet
	// — main's ctx-cancel can kill it a hair before the handler runs — wait briefly for the
	// handler, which only ever needs to finish a small file write.
	if outcome.Load() == outcomeUnset && killedBySignal(runErr) {
		select {
		case <-captured:
		case <-time.After(2 * time.Second):
		}
	}
	kept, _ := localstate.Get(rec.ID)
	switch {
	case outcome.Load() == outcomeForget:
		// The user interrupted the wrapped session: forget it, as a quit would.
		_ = localstate.Remove(rec.ID)
	case outcome.Load() == outcomeKeep || kept.Saved || killedBySignal(runErr):
		// Shutdown, closed terminal, an explicit `sessions save`, or a crash: keep it so
		// `conductor resume` can reopen it. (KeepForResume is idempotent if the handler
		// already ran.)
		if err := localstate.KeepForResume(rec); err != nil {
			fmt.Fprintf(os.Stderr, "conductor: could not save this session for resume: %v\n", err)
		}
	default:
		// Clean exit the user chose: a stale record would make the next pause chase a dead pid.
		_ = localstate.Remove(rec.ID)
	}
	stopHeartbeat()
	if checkpointer != nil && outcome.Load() != outcomeKeep {
		// The harness has finished writing its transcript: one last bundle, so the session
		// is portable even if nothing changed in the last interval.
		checkpointer.final(checkpoint.ReasonExit)
	}
	if checkpointer != nil {
		if line := checkpointer.exitLine(); line != "" {
			fmt.Fprintln(os.Stderr, line)
		}
	}
	if collector != nil {
		// The harness has finished writing; report the tail, on a context that survives Ctrl-C.
		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		collector.flush(flushCtx)
		cancel()
		if calls, tokens, cost := collector.totals(); calls > 0 {
			line := fmt.Sprintf("Conductor recorded %s calls, %s tokens", humanTokens(calls), humanTokens(tokens))
			if cost > 0 {
				line += ", " + dollars(cost)
			}
			if collector.lastErr != nil {
				line += " (last report failed: " + errString(collector.lastErr) + ")"
			}
			fmt.Fprintln(os.Stderr, line+" for this session. `conductor usage` has the team view.")
		}
	}
	closeSession()

	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			os.Exit(exitErr.ExitCode())
		}
		return runErr
	}
	return nil
}

func gitOutput(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", args...).Output()
	return strings.TrimSpace(string(out)), err
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return ""
}

// killedBySignal reports whether a finished child was terminated by a signal (shutdown's
// SIGTERM/SIGKILL, a terminal's SIGHUP, or a crash) rather than exiting on its own. A
// signalled exit means the session did not end by the user's choice, so its resume record is
// worth keeping.
func killedBySignal(runErr error) bool {
	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) {
		return false
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled()
}
