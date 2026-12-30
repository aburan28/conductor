package domain

import (
	"fmt"
	"strings"
	"time"
)

// IDs are UUIDs carried as strings. SQL casts them explicitly (`$1::uuid`, `id::text`) so no
// database-specific UUID type has to leak into the domain package.
type ID = string

type Organization struct {
	ID        ID        `json:"id"`
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// DedupeKey is never serialized. It exists on the struct only so the intent engine can
	// receive it from the store; `json:"-"` keeps it out of every API response.
	DedupeKey []byte `json:"-"`
}

type Principal struct {
	ID             ID            `json:"id"`
	OrganizationID ID            `json:"organization_id"`
	Kind           PrincipalKind `json:"kind"`
	Handle         string        `json:"handle"`
	DisplayName    string        `json:"display_name"`
	Email          string        `json:"email,omitempty"`
	CreatedAt      time.Time     `json:"created_at"`
}

type Project struct {
	ID              ID            `json:"id"`
	OrganizationID  ID            `json:"organization_id"`
	Slug            string        `json:"slug"`
	DisplayName     string        `json:"display_name"`
	CanonicalRemote string        `json:"canonical_remote"`
	DefaultBranch   string        `json:"default_branch"`
	WorktreeRoot    string        `json:"worktree_root"`
	RepoPath        string        `json:"repo_path"`
	Config          ProjectConfig `json:"config"`
	ConfigSHA       string        `json:"config_sha"`
	WorkflowSHA     string        `json:"workflow_sha"`
	CreatedAt       time.Time     `json:"created_at"`
}

// ProjectConfig is the runtime view of .conductor/project.yaml plus policies.yaml. It is
// stored as jsonb so a project's policy travels with its row and an attempt can be explained
// by the config hash recorded against it (DESIGN.md §20.4).
type ProjectConfig struct {
	DefaultVisibility  Visibility       `json:"default_visibility"`
	ClaimMode          EnforcementLevel `json:"claim_mode"`
	LeaseTTL           Duration         `json:"lease_ttl"`
	HeartbeatInterval  Duration         `json:"heartbeat_interval"`
	OfflineGrace       Duration         `json:"offline_grace"`
	StartupTimeout     Duration         `json:"startup_timeout"`
	StalledTurnTimeout Duration         `json:"stalled_turn_timeout"`

	DuplicateThreshold float64 `json:"duplicate_threshold"`
	DuplicatePolicy    string  `json:"duplicate_policy"`
	WriteConflict      Outcome `json:"write_conflict_policy"`
	ReadWriteConflict  Outcome `json:"read_write_conflict_policy"`
	// ProtectedConflict governs a protected_exclusive reservation meeting a write, and two
	// protected reservations meeting each other. It is the one cell most projects should
	// consider setting to block_conflict: a migration lane or a generated schema is unsafe
	// to work concurrently, not merely wasteful, and a channel does not make it safe.
	ProtectedConflict Outcome `json:"protected_conflict_policy"`
	// ProtectedVsRead governs protected meeting a read or a review.
	ProtectedVsRead Outcome `json:"protected_vs_read_policy"`
	// SpeculativeConflict governs a speculative write meeting a real one.
	SpeculativeConflict Outcome `json:"speculative_conflict_policy"`

	// CoordinationAutoOpen decides which overlaps open a channel: "off", "overlap" (the
	// default — converging outcomes only), or "all" (advisory warnings too).
	CoordinationAutoOpen string `json:"coordination_auto_open"`

	MaxConcurrentAttempts int `json:"max_concurrent_attempts"`
	MaxPerPrincipal       int `json:"max_per_principal"`
	MaxAttempts           int `json:"max_attempts"`

	ProtectedScopes []string `json:"protected_scopes"`
	RequiredChecks  []string `json:"required_checks"`

	Isolation      string `json:"isolation"`
	NetworkDefault string `json:"network_default"`

	// Publication switches from .conductor/project.yaml §20.2. Model and harness identity
	// are coordination state a project may choose to share; they default to on because
	// "which model produced this" is usually what a reviewer needs first.
	PublishModelIdentity   bool `json:"publish_model_identity"`
	PublishHarnessIdentity bool `json:"publish_harness_identity"`

	Budget BudgetPolicy `json:"budget"`

	// Queue caps how much may be active at once; past the cap, work waits for a ticket
	// rather than failing (see AdmissionTicket).
	Queue QueuePolicy `json:"queue"`

	// RouterRules and FeaturePaths are policies.yaml's router section, stored so a runner
	// anywhere evaluates the same rules the repository declares. Dispatch is
	// dispatch.yaml. All three are optional; absent, the built-in defaults apply.
	RouterRules  []RouterRule      `json:"router_rules,omitempty"`
	FeaturePaths FeaturePathPolicy `json:"feature_paths"`
	Dispatch     *DispatchPolicy   `json:"dispatch,omitempty"`
}

// DefaultProjectConfig returns the defaults from DESIGN.md §10.1 and §20.2. Every value is
// policy, not a constant, and can be overridden per project.
func DefaultProjectConfig() ProjectConfig {
	return ProjectConfig{
		DefaultVisibility:  VisibilityTeamSummary,
		ClaimMode:          EnforceCooperative,
		LeaseTTL:           Duration(90 * time.Second),
		HeartbeatInterval:  Duration(20 * time.Second),
		OfflineGrace:       Duration(45 * time.Second),
		StartupTimeout:     Duration(120 * time.Second),
		StalledTurnTimeout: Duration(900 * time.Second),
		DuplicateThreshold: 0.60,
		// Coordinate rather than refuse. Detection is unchanged and still runs on every
		// check; what changed is what Conductor does with it. A refused agent does not stop
		// — it edits anyway, or rephrases until the check passes — so the refusal bought no
		// safety and cost the one moment both efforts were reachable. A project with
		// resources that are genuinely unsafe to share sets the cell back to block_conflict
		// in .conductor/policies.yaml.
		DuplicatePolicy:        "coordinate",
		WriteConflict:          OutcomeCoordinate,
		ReadWriteConflict:      OutcomeAllowWithWarning,
		ProtectedConflict:      OutcomeCoordinate,
		ProtectedVsRead:        OutcomeCoordinate,
		SpeculativeConflict:    OutcomeAllowWithWarning,
		CoordinationAutoOpen:   CoordinationAutoOpenOverlap,
		MaxConcurrentAttempts:  4,
		MaxPerPrincipal:        2,
		MaxAttempts:            4,
		Isolation:              "git-worktree",
		NetworkDefault:         "deny",
		PublishModelIdentity:   true,
		PublishHarnessIdentity: true,
		Budget:                 DefaultBudgetPolicy(),
	}
}

type BudgetPolicy struct {
	MonthlyUSD  float64 `json:"monthly_usd"`
	DownshiftAt float64 `json:"downshift_at"`
	PauseAt     float64 `json:"pause_at"`
	// MemberTokens is each member's token allowance (input + output) over a rolling
	// 30-day window. 0 disables per-member budgeting. The allowance is a starting
	// position, not a wall: members move tokens between each other with budget grants,
	// so a teammate mid-refactor can borrow from one who is on vacation.
	MemberTokens int64 `json:"member_tokens,omitempty"`
}

func DefaultBudgetPolicy() BudgetPolicy {
	return BudgetPolicy{MonthlyUSD: 0, DownshiftAt: 0.75, PauseAt: 0.95}
}

// BudgetGrant is one transfer of token allowance from one member to another (DESIGN.md
// §13.8). The ledger is append-only: a grant is not revocable, and "undo" is the recipient
// sharing back, so every balance is explained by the ledger rather than by mutation history.
type BudgetGrant struct {
	ID            ID        `json:"id"`
	ProjectID     ID        `json:"project_id"`
	FromPrincipal ID        `json:"from_principal"`
	ToPrincipal   ID        `json:"to_principal"`
	FromHandle    string    `json:"from_handle,omitempty"`
	ToHandle      string    `json:"to_handle,omitempty"`
	Tokens        int64     `json:"tokens"`
	Note          string    `json:"note,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// MemberBudget is one member's token position in the current window: what policy issued,
// what their attempts consumed, and what moved in or out through grants. Remaining can go
// negative — an attempt that overruns is recorded, not clipped — and a negative balance is
// exactly the state a teammate's grant repairs.
type MemberBudget struct {
	PrincipalID ID     `json:"principal_id"`
	Handle      string `json:"handle"`
	Allowance   int64  `json:"allowance_tokens"`
	Spent       int64  `json:"spent_tokens"`
	SharedIn    int64  `json:"shared_in_tokens"`
	SharedOut   int64  `json:"shared_out_tokens"`
	Remaining   int64  `json:"remaining_tokens"`
}

// Budget is the per-task/attempt envelope of DESIGN.md §13.8.
type Budget struct {
	Class               string   `json:"class,omitempty"`
	MaxInputTokens      int64    `json:"max_input_tokens,omitempty"`
	MaxOutputTokens     int64    `json:"max_output_tokens,omitempty"`
	MaxReasoningLevel   Effort   `json:"max_reasoning_level,omitempty"`
	MaxWallClock        Duration `json:"max_wall_clock,omitempty"`
	MaxAttempts         int      `json:"max_attempts,omitempty"`
	MaxEstimatedCostUSD *float64 `json:"max_estimated_cost_usd,omitempty"`
}

type Membership struct {
	ProjectID   ID        `json:"project_id"`
	PrincipalID ID        `json:"principal_id"`
	Role        Role      `json:"role"`
	CreatedAt   time.Time `json:"created_at"`
}

type Runner struct {
	ID             ID                 `json:"id"`
	OrganizationID ID                 `json:"organization_id"`
	ProjectID      ID                 `json:"project_id,omitempty"`
	PrincipalID    ID                 `json:"principal_id,omitempty"`
	Name           string             `json:"name"`
	Capabilities   RunnerCapabilities `json:"capabilities"`
	MaxConcurrency int                `json:"max_concurrency"`
	InFlight       int                `json:"in_flight"`
	State          string             `json:"state"`
	RegisteredAt   time.Time          `json:"registered_at"`
	HeartbeatAt    time.Time          `json:"heartbeat_at"`
}

// RunnerCapabilities is what a runner advertises (DESIGN.md §7.10).
type RunnerCapabilities struct {
	Harnesses    []string `json:"harnesses"`
	Models       []string `json:"models"`
	Sandbox      string   `json:"sandbox"`
	Platform     string   `json:"platform"`
	RepoPath     string   `json:"repo_path"`
	WorktreeRoot string   `json:"worktree_root"`
}

type Session struct {
	ID             ID                  `json:"id"`
	ProjectID      ID                  `json:"project_id"`
	PrincipalID    ID                  `json:"principal_id"`
	RunnerID       ID                  `json:"runner_id,omitempty"`
	Harness        string              `json:"harness"`
	HarnessVersion string              `json:"harness_version,omitempty"`
	MachineID      string              `json:"machine_id,omitempty"`
	BaseSHA        string              `json:"base_sha,omitempty"`
	Branch         string              `json:"branch,omitempty"`
	WorktreePath   string              `json:"worktree_path,omitempty"`
	Visibility     Visibility          `json:"visibility"`
	ActiveTaskID   ID                  `json:"active_task_id,omitempty"`
	State          SessionState        `json:"state"`
	Capabilities   SessionCapabilities `json:"capabilities"`
	StartedAt      time.Time           `json:"started_at"`
	HeartbeatAt    time.Time           `json:"heartbeat_at"`
	ExpiresAt      time.Time           `json:"expires_at"`
	ClosedAt       *time.Time          `json:"closed_at,omitempty"`
}

// UsageBucket is one row of the token ledger: one harness session, one model, one hour
// (DESIGN.md §26.1). Counters are absolute for the hour, so re-reporting is idempotent.
type UsageBucket struct {
	ID                ID        `json:"id,omitempty"`
	ProjectID         ID        `json:"project_id"`
	PrincipalID       ID        `json:"principal_id"`
	SessionID         ID        `json:"session_id,omitempty"`
	AttemptID         ID        `json:"attempt_id,omitempty"`
	Source            string    `json:"source"`
	Harness           string    `json:"harness"`
	Model             string    `json:"model,omitempty"`
	Provider          string    `json:"provider,omitempty"`
	Effort            string    `json:"reasoning_effort,omitempty"`
	ExternalSessionID string    `json:"external_session_id"`
	BucketStart       time.Time `json:"bucket_start"`
	Requests          int64     `json:"requests"`
	InputTokens       int64     `json:"input_tokens"`
	CacheReadTokens   int64     `json:"cache_read_tokens"`
	CacheWriteTokens  int64     `json:"cache_write_tokens"`
	OutputTokens      int64     `json:"output_tokens"`
	ReasoningTokens   int64     `json:"reasoning_tokens"`
	CostUSD           float64   `json:"cost_usd"`
	CostSource        string    `json:"cost_source,omitempty"`
	UpdatedAt         time.Time `json:"updated_at,omitempty"`
}

// UsageRow is one line of a usage report: the dimensions it was grouped by, and the totals.
// Dimension fields that were not asked for are empty.
type UsageRow struct {
	Period            *time.Time `json:"period,omitempty"` // start of the day or hour
	PrincipalID       ID         `json:"principal_id,omitempty"`
	Principal         string     `json:"principal,omitempty"`
	Harness           string     `json:"harness,omitempty"`
	Model             string     `json:"model,omitempty"`
	Provider          string     `json:"provider,omitempty"`
	Effort            string     `json:"reasoning_effort,omitempty"`
	Source            string     `json:"source,omitempty"`
	ExternalSessionID string     `json:"external_session_id,omitempty"`
	SessionID         ID         `json:"session_id,omitempty"`
	Requests          int64      `json:"requests"`
	InputTokens       int64      `json:"input_tokens"`
	CacheReadTokens   int64      `json:"cache_read_tokens"`
	CacheWriteTokens  int64      `json:"cache_write_tokens"`
	OutputTokens      int64      `json:"output_tokens"`
	ReasoningTokens   int64      `json:"reasoning_tokens"`
	TotalTokens       int64      `json:"total_tokens"`
	CostUSD           float64    `json:"cost_usd"`
	// Redacted marks a row whose model was withheld because the viewer is not its principal
	// and the project does not publish model identity.
	Redacted bool `json:"redacted,omitempty"`
}

// SessionCapabilities is what a live session can actually do: which model it is driving, how
// hard it is allowed to think, and what the catalog says that combination is worth
// (DESIGN.md §7.3, §13).
//
// A runner advertises what a *machine* could run (RunnerCapabilities). This advertises what
// one *running session* is, right now — which is the thing you need to know before handing it
// work that requires a frontier model at xhigh effort.
//
// Declared fields are what the session said about itself. Resolved fields (Tier, Capability
// tags, ContextWindow, ProfileID) are filled in by the control plane from the organization's
// model catalog, so a session cannot promote itself into a tier by asserting one. Resolved is
// false when the model matched no catalog profile — such a session is still usable, but only
// for requirements that do not name a tier or capability floor.
type SessionCapabilities struct {
	Model         string   `json:"model,omitempty"`
	Alias         string   `json:"alias,omitempty"`
	Effort        Effort   `json:"reasoning_effort,omitempty"`
	MaxEffort     Effort   `json:"max_reasoning_effort,omitempty"`
	Roles         []string `json:"roles,omitempty"`
	MaxQueue      int      `json:"max_queue,omitempty"`
	Tier          Tier     `json:"tier,omitempty"`
	Capabilities  []string `json:"capabilities,omitempty"`
	ContextWindow int      `json:"context_window,omitempty"`
	ProfileID     ID       `json:"profile_id,omitempty"`
	Resolved      bool     `json:"resolved"`
}

// Ceiling is the highest effort this session can be asked for. A session that declared only
// its current effort is assumed unable to go higher: assuming otherwise would route xhigh
// work to a session running at low and silently get low.
func (c SessionCapabilities) Ceiling() Effort {
	if c.MaxEffort != "" {
		return c.MaxEffort
	}
	return c.Effort
}

// HasCapabilities reports whether the session satisfies every capability tag in floor.
func (c SessionCapabilities) HasCapabilities(floor []string) bool {
	have := make(map[string]bool, len(c.Capabilities))
	for _, tag := range c.Capabilities {
		have[tag] = true
	}
	for _, want := range floor {
		if !have[want] {
			return false
		}
	}
	return true
}

// ServesRole reports whether the session accepts work in the given role. A session that
// declared no roles accepts any: the common case is one person at one terminal, and making
// them enumerate roles before they can be handed anything would be pointless ceremony.
func (c SessionCapabilities) ServesRole(role AgentRole) bool {
	if role == "" || len(c.Roles) == 0 {
		return true
	}
	for _, r := range c.Roles {
		if r == string(role) {
			return true
		}
	}
	return false
}

// CapabilityRequirement is the floor a session must meet to be handed a piece of work
// (DESIGN.md §7.7, §13.5).
//
// Every field is optional and every populated field is a floor, never a preference. That is
// deliberate: "this coordinator work needs xhigh on a T4 model" must not be satisfiable by a
// cheaper session that happens to be idle. Preferences that may be traded away belong in the
// ranking, not here.
type CapabilityRequirement struct {
	Tier          Tier      `json:"tier,omitempty"`
	Effort        Effort    `json:"reasoning_effort,omitempty"`
	Capabilities  []string  `json:"capabilities,omitempty"`
	Harness       string    `json:"harness,omitempty"`
	Model         string    `json:"model,omitempty"`
	Role          AgentRole `json:"role,omitempty"`
	ContextWindow int       `json:"context_window,omitempty"`
	// ExcludeSession keeps a session from being handed work it just escalated away.
	ExcludeSession ID `json:"exclude_session,omitempty"`
}

// Empty reports whether the requirement constrains anything at all.
func (r CapabilityRequirement) Empty() bool {
	return r.Tier == "" && r.Effort == "" && len(r.Capabilities) == 0 &&
		r.Harness == "" && r.Model == "" && r.Role == "" && r.ContextWindow == 0
}

// Describe renders the requirement for a human or an audit record.
func (r CapabilityRequirement) Describe() string {
	var parts []string
	if r.Tier != "" {
		parts = append(parts, "tier ≥ "+string(r.Tier))
	}
	if r.Effort != "" {
		parts = append(parts, "effort ≥ "+string(r.Effort))
	}
	if r.Model != "" {
		parts = append(parts, "model "+r.Model)
	}
	if r.Harness != "" {
		parts = append(parts, "harness "+r.Harness)
	}
	if r.Role != "" {
		parts = append(parts, "role "+string(r.Role))
	}
	if r.ContextWindow > 0 {
		parts = append(parts, fmt.Sprintf("context ≥ %d", r.ContextWindow))
	}
	for _, c := range r.Capabilities {
		parts = append(parts, "can "+c)
	}
	if len(parts) == 0 {
		return "no requirement"
	}
	return strings.Join(parts, ", ")
}

// Assignment is an offer of a task to one session (DESIGN.md §7.7).
//
// It carries no instruction text of its own. What the receiving session should do is the task
// card and the handoff bundle — both already assembled from ledger state — so an assignment
// can never become a side channel for one principal's prose to reach another's context.
type Assignment struct {
	ID          ID                    `json:"id"`
	TaskID      ID                    `json:"task_id"`
	TaskRef     string                `json:"task_ref,omitempty"`
	ProjectID   ID                    `json:"project_id"`
	SessionID   ID                    `json:"session_id"`
	HandoffID   ID                    `json:"handoff_id,omitempty"`
	Requirement CapabilityRequirement `json:"requirement"`
	State       AssignmentState       `json:"state"`
	Rationale   string                `json:"rationale,omitempty"`
	Response    string                `json:"response,omitempty"`
	CreatedBy   ID                    `json:"created_by,omitempty"`
	CreatedAt   time.Time             `json:"created_at"`
	ExpiresAt   time.Time             `json:"expires_at"`
	RespondedAt *time.Time            `json:"responded_at,omitempty"`
}

type AcceptanceCriterion struct {
	Text     string `json:"text"`
	Status   string `json:"status,omitempty"`   // pending | pass | fail
	Evidence string `json:"evidence,omitempty"` // command_id of the validation that proves it
}

type Task struct {
	ID                 ID                    `json:"id"`
	OrganizationID     ID                    `json:"organization_id"`
	ProjectID          ID                    `json:"project_id"`
	Ref                string                `json:"ref"`
	ParentID           ID                    `json:"parent_id,omitempty"`
	ExternalRef        string                `json:"external_ref,omitempty"`
	Title              string                `json:"title"`
	Objective          string                `json:"objective,omitempty"`
	AcceptanceCriteria []AcceptanceCriterion `json:"acceptance_criteria"`
	Status             TaskStatus            `json:"status"`
	Visibility         Visibility            `json:"visibility"`
	Priority           int                   `json:"priority"`
	RiskLevel          RiskLevel             `json:"risk_level"`
	BaseSHA            string                `json:"base_sha,omitempty"`
	WorkflowSHA        string                `json:"workflow_sha,omitempty"`
	ActiveLeaseID      ID                    `json:"active_lease_id,omitempty"`
	FencingEpoch       int64                 `json:"fencing_epoch"`
	ModelAlias         string                `json:"model_alias,omitempty"`
	HarnessPref        string                `json:"harness_pref,omitempty"`
	// Labels are free-form tags ("docs", "backend", "flaky-test") that dispatch rules match
	// on and people filter by. They are coordination metadata, visible with the title.
	Labels        []string     `json:"labels,omitempty"`
	Budget        Budget       `json:"budget"`
	Features      TaskFeatures `json:"features"`
	AttemptsCount int          `json:"attempts_count"`
	MaxAttempts   int          `json:"max_attempts"`
	SupersededBy  ID           `json:"superseded_by,omitempty"`
	CreatedBy     ID           `json:"created_by"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
	CompletedAt   *time.Time   `json:"completed_at,omitempty"`
	// PullRequestURL is the pull request the work travels in, once one is known, and
	// PullRequestState is GitHub's word for where it stands (open, merged, closed).
	PullRequestURL   string `json:"pull_request_url,omitempty"`
	PullRequestState string `json:"pull_request_state,omitempty"`

	// Fingerprint and MinHash are coordination metadata, never rendered to another
	// principal. See internal/privacy for why they can be stored without exposing text.
	Fingerprint string  `json:"-"`
	MinHash     []int64 `json:"-"`

	// Populated by joins when requested.
	DependsOn    []ID               `json:"depends_on,omitempty"`
	Reservations []ScopeReservation `json:"reservations,omitempty"`
}

// TaskFeatures is the deterministic feature record the router consumes (DESIGN.md §13.3).
// Every field is derivable from scopes, paths, dependency structure, and attempt history —
// none of it requires reading a prompt.
type TaskFeatures struct {
	EstimatedFiles        int      `json:"estimated_files"`
	EstimatedLOC          int      `json:"estimated_loc"`
	Languages             []string `json:"languages,omitempty"`
	CrossModuleEdges      int      `json:"cross_module_edges"`
	PublicAPIChange       bool     `json:"public_api_change"`
	SchemaOrMigration     bool     `json:"schema_or_migration"`
	SecuritySensitive     bool     `json:"security_sensitive"`
	CryptographySensitive bool     `json:"cryptography_sensitive"`
	InfraOrDeployment     bool     `json:"infra_or_deployment"`
	UnknownCodeRatio      float64  `json:"unknown_code_ratio"`
	TestCoverageSignal    float64  `json:"test_coverage_signal"`
	AcceptanceAmbiguity   float64  `json:"acceptance_ambiguity"`
	PlannerConfidence     float64  `json:"planner_confidence"`
	ScopeConflictScore    float64  `json:"scope_conflict_score"`
	PriorAttemptFailures  int      `json:"prior_attempt_failures"`
	ReviewRejections      int      `json:"review_rejections"`
	BaseBranchDrift       int      `json:"base_branch_drift"`
	LatencyPriority       float64  `json:"latency_priority"`
	ScopeGrowthRatio      float64  `json:"scope_growth_ratio"`
}

type Attempt struct {
	ID                ID           `json:"id"`
	TaskID            ID           `json:"task_id"`
	ProjectID         ID           `json:"project_id"`
	AttemptNumber     int          `json:"attempt_number"`
	SponsorPrincipal  ID           `json:"sponsor_principal"`
	ExecutorPrincipal ID           `json:"executor_principal,omitempty"`
	RunnerID          ID           `json:"runner_id,omitempty"`
	SessionID         ID           `json:"session_id,omitempty"`
	Role              AgentRole    `json:"role"`
	Harness           string       `json:"harness"`
	ModelProfileID    ID           `json:"model_profile_id,omitempty"`
	ModelAlias        string       `json:"model_alias"`
	ResolvedModel     string       `json:"resolved_model"`
	ReasoningEffort   Effort       `json:"reasoning_effort"`
	State             AttemptState `json:"state"`
	Branch            string       `json:"branch,omitempty"`
	WorktreePath      string       `json:"worktree_path,omitempty"`
	BaseCommitSHA     string       `json:"base_commit_sha,omitempty"`
	CommitSHA         string       `json:"commit_sha,omitempty"`
	ChangedPaths      []string     `json:"changed_paths,omitempty"`
	TokensIn          int64        `json:"tokens_in"`
	TokensOut         int64        `json:"tokens_out"`
	CostUSD           float64      `json:"cost_usd"`
	Turns             int          `json:"turns"`
	WorkflowSHA       string       `json:"workflow_sha,omitempty"`
	ProjectConfigSHA  string       `json:"project_config_sha,omitempty"`
	RouterPolicyVer   string       `json:"router_policy_version,omitempty"`
	ModelCatalogVer   string       `json:"model_catalog_version,omitempty"`
	FailureClass      string       `json:"failure_class,omitempty"`
	FailureSummary    string       `json:"failure_summary,omitempty"`
	StartedAt         *time.Time   `json:"started_at,omitempty"`
	EndedAt           *time.Time   `json:"ended_at,omitempty"`
	LastEventAt       time.Time    `json:"last_event_at"`
	CreatedAt         time.Time    `json:"created_at"`
}

type Lease struct {
	ID              ID         `json:"id"`
	TaskID          ID         `json:"task_id"`
	AttemptID       ID         `json:"attempt_id"`
	ProjectID       ID         `json:"project_id"`
	FencingEpoch    int64      `json:"fencing_epoch"`
	HolderPrincipal ID         `json:"holder_principal"`
	SessionID       ID         `json:"session_id,omitempty"`
	AcquiredAt      time.Time  `json:"acquired_at"`
	HeartbeatAt     time.Time  `json:"heartbeat_at"`
	ExpiresAt       time.Time  `json:"expires_at"`
	ReleasedAt      *time.Time `json:"released_at,omitempty"`
	ReleaseReason   string     `json:"release_reason,omitempty"`
}

// Active reports whether the lease is unreleased and unexpired as of now.
func (l Lease) Active(now time.Time) bool {
	return l.ReleasedAt == nil && l.ExpiresAt.After(now)
}

// Fence is the tuple every execution-time mutation must present (DESIGN.md §7.5).
type Fence struct {
	TaskID       ID    `json:"task_id"`
	AttemptID    ID    `json:"attempt_id"`
	LeaseID      ID    `json:"lease_id"`
	FencingEpoch int64 `json:"fencing_epoch"`
}

type ScopeReservation struct {
	ID               ID                `json:"id"`
	ProjectID        ID                `json:"project_id"`
	TaskID           ID                `json:"task_id"`
	AttemptID        ID                `json:"attempt_id,omitempty"`
	LeaseID          ID                `json:"lease_id,omitempty"`
	PrincipalID      ID                `json:"principal_id"`
	ResourceType     ResourceType      `json:"resource_type"`
	ResourceKey      string            `json:"resource_key"`
	Mode             ReservationMode   `json:"mode"`
	Source           ReservationSource `json:"source"`
	AlternativeGroup string            `json:"alternative_group,omitempty"`
	Active           bool              `json:"active"`
	CreatedAt        time.Time         `json:"created_at"`
	ReleasedAt       *time.Time        `json:"released_at,omitempty"`
}

// Resource renders the reservation as its canonical `type:key` string.
func (r ScopeReservation) Resource() string {
	return string(r.ResourceType) + ":" + r.ResourceKey
}

type Artifact struct {
	ID            ID         `json:"id"`
	ProjectID     ID         `json:"project_id"`
	TaskID        ID         `json:"task_id"`
	AttemptID     ID         `json:"attempt_id,omitempty"`
	Kind          string     `json:"kind"`
	URI           string     `json:"uri"`
	ContentSHA256 string     `json:"content_sha256"`
	SizeBytes     int64      `json:"size_bytes"`
	Visibility    Visibility `json:"visibility"`
	CreatedAt     time.Time  `json:"created_at"`
}

type ValidationResult struct {
	ID         ID        `json:"id"`
	AttemptID  ID        `json:"attempt_id"`
	TaskID     ID        `json:"task_id"`
	CommandID  string    `json:"command_id"`
	Command    string    `json:"command"`
	ExitCode   int       `json:"exit_code"`
	DurationMS int64     `json:"duration_ms"`
	ArtifactID ID        `json:"artifact_id,omitempty"`
	RunnerID   ID        `json:"runner_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// EvidenceManifest is the worker result contract of DESIGN.md §15.1. A completion is
// accepted only with a manifest; a model asserting success is not evidence.
type EvidenceManifest struct {
	TaskID            ID                    `json:"task_id"`
	AttemptID         ID                    `json:"attempt_id"`
	LeaseID           ID                    `json:"lease_id"`
	FencingEpoch      int64                 `json:"fencing_epoch"`
	BaseSHA           string                `json:"base_sha"`
	CommitSHA         string                `json:"commit_sha"`
	DiffSHA256        string                `json:"diff_sha256"`
	WorkflowSHA       string                `json:"workflow_sha"`
	Commands          []ValidationResult    `json:"commands"`
	ChangedPaths      []string              `json:"changed_paths"`
	AcceptanceResults []AcceptanceCriterion `json:"acceptance_results"`
	RunnerID          ID                    `json:"runner_id"`
	CreatedAt         time.Time             `json:"created_at"`
}

type ReviewFinding struct {
	ID                ID        `json:"id"`
	TaskID            ID        `json:"task_id"`
	AttemptID         ID        `json:"attempt_id,omitempty"`
	ReviewerPrincipal ID        `json:"reviewer_principal,omitempty"`
	Severity          Severity  `json:"severity"`
	Category          string    `json:"category"`
	Path              string    `json:"path,omitempty"`
	Line              int       `json:"line,omitempty"`
	Summary           string    `json:"summary"`
	Resolved          bool      `json:"resolved"`
	CreatedAt         time.Time `json:"created_at"`
}

// DecisionRecord is one durable decision carried across attempts and harnesses.
type DecisionRecord struct {
	At      time.Time `json:"at"`
	By      string    `json:"by"`
	Summary string    `json:"summary"`
	Reason  string    `json:"reason,omitempty"`
}

type Blocker struct {
	Kind    string `json:"kind"`
	Summary string `json:"summary"`
	TaskRef string `json:"task_ref,omitempty"`
}

// HandoffBundle is DESIGN.md §22: the minimum state needed to continue a task in another
// session or harness. It is a structured summary by construction — there is no field here
// that can carry a transcript.
type HandoffBundle struct {
	TaskID                ID                    `json:"task_id"`
	TaskRef               string                `json:"task_ref"`
	FromAttemptID         ID                    `json:"from_attempt_id,omitempty"`
	CreatedAt             time.Time             `json:"created_at"`
	BaseSHA               string                `json:"base_sha"`
	Branch                string                `json:"branch,omitempty"`
	CommitSHA             string                `json:"commit_sha,omitempty"`
	PatchArtifactID       ID                    `json:"patch_artifact_id,omitempty"`
	Objective             string                `json:"objective"`
	AcceptanceCriteria    []AcceptanceCriterion `json:"acceptance_criteria"`
	CompletedWork         []string              `json:"completed_work"`
	Decisions             []DecisionRecord      `json:"decisions"`
	Assumptions           []string              `json:"assumptions"`
	OpenQuestions         []string              `json:"open_questions"`
	Blockers              []Blocker             `json:"blockers"`
	Scopes                []ScopeReservation    `json:"scopes"`
	Validation            []ValidationResult    `json:"validation"`
	RecommendedNextAction string                `json:"recommended_next_action"`
	RecommendedRole       AgentRole             `json:"recommended_role,omitempty"`
	Visibility            Visibility            `json:"visibility"`
}

type Handoff struct {
	ID            ID            `json:"id"`
	TaskID        ID            `json:"task_id"`
	FromAttemptID ID            `json:"from_attempt_id,omitempty"`
	ToAttemptID   ID            `json:"to_attempt_id,omitempty"`
	ToHarness     string        `json:"to_harness,omitempty"`
	ToRole        string        `json:"to_role,omitempty"`
	Visibility    Visibility    `json:"visibility"`
	Bundle        HandoffBundle `json:"bundle"`
	CreatedBy     ID            `json:"created_by"`
	CreatedAt     time.Time     `json:"created_at"`
}

// Intent is the sanitized coordination envelope of DESIGN.md §12.1. Note what is absent:
// there is no prompt field, and PublicSummary is supplied by the caller under an explicit
// visibility choice — the server never derives it from conversation.
type Intent struct {
	ID            ID             `json:"id"`
	ProjectID     ID             `json:"project_id"`
	SessionID     ID             `json:"session_id,omitempty"`
	PrincipalID   ID             `json:"principal_id"`
	TaskID        ID             `json:"task_id,omitempty"`
	ExternalRef   string         `json:"external_ref,omitempty"`
	Visibility    Visibility     `json:"visibility"`
	PublicSummary string         `json:"public_summary,omitempty"`
	Verb          string         `json:"verb,omitempty"`
	Resource      string         `json:"resource,omitempty"`
	Fingerprint   string         `json:"-"`
	MinHash       []int64        `json:"-"`
	Scopes        []ScopeRequest `json:"scopes"`
	Outcome       Outcome        `json:"outcome"`
	CreatedAt     time.Time      `json:"created_at"`
	ExpiresAt     time.Time      `json:"expires_at"`
}

// CoordinationChannel is the place two or more converging efforts talk to each other
// (DESIGN.md §11.7). Conductor opens one automatically the moment the conflict engine sees
// two tasks heading for the same territory or the same intent, and both sides keep working.
//
// What it is for is the thing a refusal never delivered: the second agent learns what the
// first has already tried, what it has ruled out, and where it is heading, so the overlap is
// spent once instead of twice. A block produced none of that — it produced a workaround.
//
// It holds posted messages only. Conductor's privacy rule is unchanged here: nothing in a
// channel is derived from a prompt, a transcript, or model output. An agent or a person
// writes a message deliberately, the same way they write a task summary, and it is clamped
// to a summary's length before it is stored.
type CoordinationChannel struct {
	ID        ID `json:"id"`
	ProjectID ID `json:"project_id"`
	// Ref is the short human handle, "C-12", unique per project.
	Ref string `json:"ref"`
	// Topic names what the two efforts collided over: a resource key for a territory
	// overlap, or "similar intent" for a duplicate. It is never a summary of either task.
	Topic string `json:"topic"`
	// Reason is the outcome that opened the channel.
	Reason Outcome `json:"reason"`
	// OverlapKey is the deterministic identity of the overlap: reopening the same check does
	// not open a second channel, and a third task meeting the same territory joins this one.
	OverlapKey string `json:"-"`
	// Resources are the contested resource keys, for a territory overlap.
	Resources []string `json:"resources,omitempty"`
	// Visibility is the narrowest of the member tasks' visibilities: a channel can never be
	// a side door onto a private task's title.
	Visibility Visibility            `json:"visibility"`
	State      CoordinationState     `json:"state"`
	Members    []CoordinationMember  `json:"members,omitempty"`
	Messages   []CoordinationMessage `json:"messages,omitempty"`
	OpenedAt   time.Time             `json:"opened_at"`
	UpdatedAt  time.Time             `json:"updated_at"`
	ClosedAt   *time.Time            `json:"closed_at,omitempty"`
	CloseNote  string                `json:"close_note,omitempty"`
}

// CoordinationAutoOpen values for ProjectConfig.CoordinationAutoOpen.
const (
	// CoordinationAutoOpenOff never opens a channel automatically; `conductor channel open`
	// still does.
	CoordinationAutoOpenOff = "off"
	// CoordinationAutoOpenOverlap opens one for every converging outcome (Outcome.Converges).
	CoordinationAutoOpenOverlap = "overlap"
	// CoordinationAutoOpenAll additionally opens one for advisory read/write warnings.
	CoordinationAutoOpenAll = "all"
)

// CoordinationState is the lifecycle of a channel.
type CoordinationState string

const (
	// CoordinationOpen is a live overlap: at least two member tasks are still unfinished.
	CoordinationOpen CoordinationState = "open"
	// CoordinationSettled means the members agreed how to divide the work; it stays
	// readable, and a later overlap on the same territory reopens it.
	CoordinationSettled CoordinationState = "settled"
	// CoordinationClosed means the overlap is gone — all but one member task finished.
	CoordinationClosed CoordinationState = "closed"
)

// CoordinationMember is one task in a channel.
type CoordinationMember struct {
	ChannelID ID     `json:"channel_id"`
	TaskID    ID     `json:"task_id"`
	TaskRef   string `json:"task_ref"`
	// Title is empty when the viewer may not see a private member task's title.
	Title       string `json:"title,omitempty"`
	PrincipalID ID     `json:"principal_id"`
	Handle      string `json:"handle"`
	// Role distinguishes the task that was already holding the territory from the one that
	// arrived second, which is what tells a reader whose findings are likely to exist yet.
	Role     CoordinationRole `json:"role"`
	JoinedAt time.Time        `json:"joined_at"`
	LeftAt   *time.Time       `json:"left_at,omitempty"`
}

// CoordinationRole says how a task came to be in the channel.
type CoordinationRole string

const (
	// RoleHolder was already working the territory when the channel opened.
	RoleHolder CoordinationRole = "holder"
	// RoleArriving ran the check that found the overlap.
	RoleArriving CoordinationRole = "arriving"
)

// CoordinationMessage is one deliberately posted note in a channel.
type CoordinationMessage struct {
	ID          ID                      `json:"id"`
	ChannelID   ID                      `json:"channel_id"`
	ProjectID   ID                      `json:"project_id"`
	PrincipalID ID                      `json:"principal_id"`
	Handle      string                  `json:"handle"`
	TaskID      ID                      `json:"task_id,omitempty"`
	TaskRef     string                  `json:"task_ref,omitempty"`
	Kind        CoordinationMessageKind `json:"kind"`
	Body        string                  `json:"body"`
	// System marks a message Conductor wrote itself (the opening note naming the overlap),
	// so a reader can tell it from something a teammate chose to say.
	System    bool      `json:"system"`
	CreatedAt time.Time `json:"created_at"`
}

// CoordinationMessageKind is the shape of a post. The kinds exist so a reader scanning a
// channel can find the one thing worth having — what the other side already learned —
// without reading everything.
type CoordinationMessageKind string

const (
	// KindNote is anything that is not one of the others.
	KindNote CoordinationMessageKind = "note"
	// KindFinding is a result: what was tried and what it showed. This is the kind that
	// stops the second effort from repeating the first.
	KindFinding CoordinationMessageKind = "finding"
	// KindDirection is where this effort is heading next, so the other side can steer clear
	// or pick up something adjacent.
	KindDirection CoordinationMessageKind = "direction"
	// KindDivision is a proposed or agreed split of the territory.
	KindDivision CoordinationMessageKind = "division"
	// KindHandoff gives the work, and the territory, to another member.
	KindHandoff CoordinationMessageKind = "handoff"
)

// ValidMessageKind reports whether k is a kind the API accepts.
func ValidMessageKind(k CoordinationMessageKind) bool {
	switch k {
	case KindNote, KindFinding, KindDirection, KindDivision, KindHandoff:
		return true
	}
	return false
}

// ScopeRequest is a requested reservation before it is granted.
type ScopeRequest struct {
	Resource         string          `json:"resource"` // canonical "type:key"
	Mode             ReservationMode `json:"mode"`
	AlternativeGroup string          `json:"alternative_group,omitempty"`
}

type ConflictEdge struct {
	ID             ID             `json:"id"`
	ProjectID      ID             `json:"project_id"`
	TaskA          ID             `json:"task_a"`
	TaskB          ID             `json:"task_b"`
	Kind           ConflictKind   `json:"kind"`
	Severity       Severity       `json:"severity"`
	Weight         float64        `json:"weight"`
	Suggestion     Outcome        `json:"suggestion"`
	Detail         ConflictDetail `json:"detail"`
	State          string         `json:"state"`
	ResolutionNote string         `json:"resolution_note,omitempty"`
	ResolvedBy     ID             `json:"resolved_by,omitempty"`
	DetectedAt     time.Time      `json:"detected_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
	ResolvedAt     *time.Time     `json:"resolved_at,omitempty"`
}

// ConflictDetail explains an edge in coordination terms. It names resources and task refs,
// never content: a member on the other side of a private task learns which file is
// contested, not why the other person wants it.
type ConflictDetail struct {
	Resources   []string `json:"resources,omitempty"`
	Similarity  float64  `json:"similarity,omitempty"`
	SharedPaths []string `json:"shared_paths,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	TaskARef    string   `json:"task_a_ref,omitempty"`
	TaskBRef    string   `json:"task_b_ref,omitempty"`
	TaskAOwner  string   `json:"task_a_owner,omitempty"`
	TaskBOwner  string   `json:"task_b_owner,omitempty"`
}

type PolicyDecision struct {
	ID        ID             `json:"id"`
	ProjectID ID             `json:"project_id"`
	TaskID    ID             `json:"task_id,omitempty"`
	AttemptID ID             `json:"attempt_id,omitempty"`
	Kind      string         `json:"kind"`
	Decision  string         `json:"decision"`
	Rationale map[string]any `json:"rationale"`
	CreatedAt time.Time      `json:"created_at"`
}

// ExternalObservation is bounded coordination metadata supplied by an external
// worker. It deliberately has no prompt, transcript, free-form message, or
// evidence URI field. Evidence content stays in an owner-controlled store;
// only its digest may appear in Conductor's shared audit view.
type ExternalObservation struct {
	ID             ID        `json:"id,omitempty"`
	ProjectID      ID        `json:"project_id,omitempty"`
	TaskID         ID        `json:"task_id,omitempty"`
	AttemptID      ID        `json:"attempt_id,omitempty"`
	EventID        string    `json:"event_id"`
	Source         string    `json:"source"`
	WorkerRunID    string    `json:"worker_run_id"`
	SessionID      string    `json:"session_id,omitempty"`
	TurnID         string    `json:"turn_id,omitempty"`
	TriggerEventID string    `json:"trigger_event_id,omitempty"`
	Kind           string    `json:"kind"`
	Status         string    `json:"status,omitempty"`
	RuleID         string    `json:"rule_id,omitempty"`
	RuleVersion    string    `json:"rule_version,omitempty"`
	Action         string    `json:"action,omitempty"`
	ReasonCode     string    `json:"reason_code,omitempty"`
	SourceRevision string    `json:"source_revision,omitempty"`
	EvidenceSHA256 string    `json:"evidence_sha256,omitempty"`
	ObservedAt     time.Time `json:"observed_at"`
	CreatedAt      time.Time `json:"created_at,omitempty"`
}

type Event struct {
	ID             ID             `json:"id"`
	OrganizationID ID             `json:"organization_id"`
	ProjectID      ID             `json:"project_id"`
	AggregateType  string         `json:"aggregate_type"`
	AggregateID    ID             `json:"aggregate_id"`
	SequenceNumber int64          `json:"sequence_number"`
	Type           string         `json:"type"`
	ActorPrincipal ID             `json:"actor_principal,omitempty"`
	Visibility     Visibility     `json:"visibility"`
	Payload        map[string]any `json:"payload"`
	OccurredAt     time.Time      `json:"occurred_at"`
}

type ModelProfile struct {
	ID                ID       `json:"id"`
	OrganizationID    ID       `json:"organization_id"`
	Alias             string   `json:"alias"`
	Harness           string   `json:"harness"`
	Provider          string   `json:"provider"`
	Model             string   `json:"model"`
	ReasoningEffort   Effort   `json:"reasoning_effort"`
	Capabilities      []string `json:"capabilities"`
	Tier              Tier     `json:"tier"`
	ContextWindow     int      `json:"context_window"`
	InputCostPerMTok  *float64 `json:"input_cost_per_mtok,omitempty"`
	OutputCostPerMTok *float64 `json:"output_cost_per_mtok,omitempty"`
	Billing           string   `json:"billing"`
	Enabled           bool     `json:"enabled"`
	CatalogVersion    string   `json:"catalog_version"`
	// Select, when set, means Model is chosen by discovery from an inference endpoint's
	// served models rather than declared (see ModelSelector).
	Select *ModelSelector `json:"select,omitempty"`
	// Pinned means a person chose Model from the dashboard or CLI. Neither discovery nor
	// bootstrap changes a pinned profile's model; unpinning hands it back.
	Pinned bool `json:"pinned,omitempty"`
}

// HasCapabilities reports whether the profile satisfies every capability in floor.
func (p ModelProfile) HasCapabilities(floor []string) bool {
	have := make(map[string]bool, len(p.Capabilities))
	for _, c := range p.Capabilities {
		have[c] = true
	}
	for _, need := range floor {
		if !have[need] {
			return false
		}
	}
	return true
}

// PresenceEntry is the entire cross-principal surface (DESIGN.md §8.5). Adding a field here
// is a privacy decision, which is why the struct is small, explicit, and separate from
// Session.
type PresenceEntry struct {
	SessionID     ID            `json:"session_id"`
	Principal     string        `json:"principal"`
	PrincipalID   ID            `json:"principal_id"`
	Kind          PrincipalKind `json:"kind"`
	Harness       string        `json:"harness"`
	State         SessionState  `json:"state"`
	TaskRef       string        `json:"task_ref,omitempty"`
	TaskTitle     string        `json:"task_title,omitempty"`
	TaskStatus    TaskStatus    `json:"task_status,omitempty"`
	Branch        string        `json:"branch,omitempty"`
	Scopes        []string      `json:"scopes"`
	SponsoredBy   string        `json:"sponsored_by,omitempty"`
	StartedAt     time.Time     `json:"started_at"`
	LastHeartbeat time.Time     `json:"last_heartbeat"`
}
