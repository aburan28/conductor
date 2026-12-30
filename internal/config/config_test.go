package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aburan28/conductor/internal/domain"
	"github.com/aburan28/conductor/internal/policy"
	"github.com/aburan28/conductor/internal/router"
)

// The shipped .conductor files are documentation as much as configuration, and documentation
// drifts. This loads the repository's own policy and asserts it still produces a working
// runtime config — so a typo in the YAML is a failing test rather than a lease that expires
// instantly in production.
func TestLoadRepositoryPolicy(t *testing.T) {
	root := repoRoot(t)

	bundle, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if bundle.ProjectSHA == "" || bundle.PoliciesSHA == "" ||
		bundle.ModelsSHA == "" || bundle.WorkflowSHA == "" {
		t.Errorf("every policy file should hash: project=%q policies=%q models=%q workflow=%q",
			bundle.ProjectSHA, bundle.PoliciesSHA, bundle.ModelsSHA, bundle.WorkflowSHA)
	}

	cfg := bundle.ProjectConfig()

	// The lease defaults of DESIGN.md §10.1.
	if got := cfg.LeaseTTL.Std(); got != 90*time.Second {
		t.Errorf("lease TTL = %s, want 90s", got)
	}
	if got := cfg.HeartbeatInterval.Std(); got != 20*time.Second {
		t.Errorf("heartbeat = %s, want 20s", got)
	}
	if got := cfg.OfflineGrace.Std(); got != 45*time.Second {
		t.Errorf("offline grace = %s, want 45s", got)
	}
	if got := cfg.StalledTurnTimeout.Std(); got != 900*time.Second {
		t.Errorf("stall timeout = %s, want 900s", got)
	}

	// A heartbeat that is not comfortably shorter than the lease means every session dies
	// on a single missed beat.
	if cfg.HeartbeatInterval.Std()*3 > cfg.LeaseTTL.Std() {
		t.Errorf("heartbeat %s is too close to lease TTL %s; a single missed beat would expire the lease",
			cfg.HeartbeatInterval, cfg.LeaseTTL)
	}

	// This repository coordinates overlapping writes rather than refusing them, which is
	// the shipped default. What matters is that the file is read at all, and that the value
	// is one the matrix understands.
	if cfg.WriteConflict != domain.OutcomeCoordinate {
		t.Errorf("write/write conflict policy = %s, want coordinate", cfg.WriteConflict)
	}
	if cfg.DuplicateThreshold <= 0 || cfg.DuplicateThreshold >= 1 {
		t.Errorf("duplicate threshold %.2f is not a usable fraction", cfg.DuplicateThreshold)
	}
	if cfg.MaxConcurrentAttempts <= 0 {
		t.Error("max concurrent attempts must be positive or nothing will ever dispatch")
	}
	if len(cfg.ProtectedScopes) == 0 {
		t.Error("the repository declares no protected scopes; migrations would not be serialized")
	}

	// The matrix policy derived from the file carries the file's values through, and no
	// cell it produces may refuse while the repository ships the coordinating defaults.
	policy := bundle.ScopePolicy()
	if policy.WriteWrite != domain.OutcomeCoordinate {
		t.Errorf("derived scope policy write/write = %s, want coordinate", policy.WriteWrite)
	}
	if policy.ProtectedVsWrite != domain.OutcomeCoordinate {
		t.Errorf("derived scope policy protected/write = %s, want coordinate", policy.ProtectedVsWrite)
	}
}

// A project that opts back into refusal must get it: the knobs in policies.yaml are the
// only thing standing between "we coordinate overlaps" and "we cannot express a lane that
// must not be shared".
func TestConflictCellsCanOptBackIntoBlocking(t *testing.T) {
	var b Bundle
	b.Policies.Conflict.WriteWrite = string(domain.OutcomeBlockConflict)
	b.Policies.Conflict.ProtectedVsWrite = string(domain.OutcomeBlockConflict)

	policy := b.ScopePolicy()
	if policy.WriteWrite != domain.OutcomeBlockConflict {
		t.Errorf("write_write = %s, want block_conflict", policy.WriteWrite)
	}
	if policy.ProtectedVsWrite != domain.OutcomeBlockConflict {
		t.Errorf("protected_vs_write = %s, want block_conflict", policy.ProtectedVsWrite)
	}

	cfg := b.ProjectConfig()
	if cfg.ProtectedConflict != domain.OutcomeBlockConflict {
		t.Errorf("stored protected conflict policy = %s, want block_conflict", cfg.ProtectedConflict)
	}
	// And the stored config must survive the round trip back into a matrix policy, which is
	// the path the server actually takes: it reads policy from the database, not the file.
	if got := ScopePolicyFrom(cfg); got.ProtectedVsWrite != domain.OutcomeBlockConflict {
		t.Errorf("round-tripped protected_vs_write = %s, want block_conflict", got.ProtectedVsWrite)
	}
}

func TestModelProfilesSkipUnconfiguredModels(t *testing.T) {
	bundle, err := Load(repoRoot(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	profiles := bundle.ModelProfiles("org-1")
	if len(profiles) == 0 {
		t.Fatal("no model profiles loaded")
	}
	for _, p := range profiles {
		if p.Model == "" {
			t.Errorf("profile %s/%s has no model id and should have been skipped", p.Alias, p.Harness)
		}
		if p.OrganizationID != "org-1" {
			t.Errorf("profile %s carries the wrong org", p.Alias)
		}
		if p.Tier == "" || p.ReasoningEffort == "" {
			t.Errorf("profile %s/%s is missing tier or effort", p.Alias, p.Harness)
		}
	}
}

func TestOpenCodeLocalVLLMProfiles(t *testing.T) {
	bundle, err := Load(repoRoot(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// One local model may serve several aliases (Qwen 3.8 27B is both the fast worker and the
	// mechanical executor), so each wanted alias must be among the model's enabled profiles.
	want := map[string][]string{
		"vllm/qwen3.8-27b":           {"worker.fast", "executor.mechanical"},
		"vllm/zai-org/GLM-5.3-Flash": {"worker.general"},
		"vllm/glm-5.3":               {"planner.frontier"},
	}
	got := map[string][]string{}
	for _, p := range bundle.ModelProfiles("org-1") {
		// Restrict to vLLM so OpenRouter (and other) OpenCode profiles do not
		// enter this local-capacity assertion.
		if p.Harness != "opencode" || p.Provider != "vllm" || !p.Enabled {
			continue
		}
		got[p.Model] = append(got[p.Model], p.Alias)
		if p.Billing != "capacity" {
			t.Errorf("%s: billing = %q, want capacity (local GPU, not per-token)", p.Model, p.Billing)
		}
	}
	for model, aliases := range want {
		for _, alias := range aliases {
			found := false
			for _, a := range got[model] {
				found = found || a == alias
			}
			if !found {
				t.Errorf("opencode profile %s: aliases = %v, want %q among them", model, got[model], alias)
			}
		}
	}
}

func TestWorkflowFrontmatterParses(t *testing.T) {
	bundle, err := Load(repoRoot(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	fm := bundle.Workflow.Frontmatter
	if fm.Version == 0 {
		t.Error("WORKFLOW.md frontmatter did not parse")
	}
	if bundle.Workflow.Body == "" {
		t.Error("WORKFLOW.md has no prose body")
	}
	if len(fm.ProtectedScopes) == 0 {
		t.Error("WORKFLOW.md declares no protected scopes")
	}
}

// A missing .conductor directory must yield working defaults, not an error: a repository
// should be able to adopt Conductor incrementally.
func TestLoadMissingPolicyYieldsDefaults(t *testing.T) {
	bundle, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load on an empty directory: %v", err)
	}
	cfg := bundle.ProjectConfig()
	if cfg.LeaseTTL.Std() != 90*time.Second || cfg.MaxAttempts <= 0 {
		t.Errorf("defaults are not usable: %+v", cfg)
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for i := 0; i < 10; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("could not locate the repository root")
	return ""
}

// The member token allowance flows from policies.yaml into the runtime budget policy, and
// stays off when unset — turning on per-member budgets must be an explicit choice.
func TestMemberTokenBudgetParses(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, Dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	policy := "budget:\n  member:\n    monthly_tokens: 2500000\n"
	if err := os.WriteFile(filepath.Join(dir, "policies.yaml"), []byte(policy), 0o644); err != nil {
		t.Fatal(err)
	}

	bundle, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := bundle.ProjectConfig().Budget.MemberTokens; got != 2_500_000 {
		t.Errorf("member tokens = %d, want 2500000", got)
	}

	empty, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if got := empty.ProjectConfig().Budget.MemberTokens; got != 0 {
		t.Errorf("member tokens default = %d, want 0 (disabled)", got)
	}
}

// The `bounds:` block is optional and names documents outside this repository, so the only
// thing to hold the shipped project.yaml to is that it parses into the field a reader will
// look at -- yaml.v3 ignores a key the struct does not carry, and a block that silently went
// nowhere would leave every bounds.* fact absent for a reason nobody could see.
func TestBoundsBlockParses(t *testing.T) {
	bundle, err := Load(repoRoot(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if b := bundle.Project.Bounds; b.Frontier == "" || b.Verdicts == "" {
		t.Errorf("the shipped project.yaml declares no bounds documents: %+v", b)
	}

	root := t.TempDir()
	dir := filepath.Join(root, Dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	project := "bounds:\n  frontier: ../crypto/docs/bounds/frontier.json\n  verdicts: ../crypto/research/*/verdict.json\n"
	if err := os.WriteFile(filepath.Join(dir, "project.yaml"), []byte(project), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Project.Bounds.Frontier != "../crypto/docs/bounds/frontier.json" ||
		got.Project.Bounds.Verdicts != "../crypto/research/*/verdict.json" {
		t.Errorf("bounds = %+v", got.Project.Bounds)
	}

	none, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if none.Project.Bounds != (BoundsSpec{}) {
		t.Errorf("a project without the block reads bounds %+v, want none", none.Project.Bounds)
	}
}

// The shipped dispatch.yaml is documentation as much as policy, and its rules read facts by
// name. Every one of them must be a name the evaluator produces, or `conductor policy lint`
// would be warning about the repository's own example.
func TestRepositoryDispatchPolicyLintsClean(t *testing.T) {
	bundle, err := Load(repoRoot(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if bundle.Dispatch.Empty() {
		t.Fatal("the repository ships no dispatch.yaml")
	}
	_, issues := policy.CompileDispatch(&bundle.Dispatch.DispatchPolicy)
	for _, i := range issues {
		if i.Severity == "error" || strings.Contains(i.Message, "unknown fact") {
			t.Errorf("shipped dispatch.yaml: %s", i)
		} else {
			t.Logf("shipped dispatch.yaml: %s", i)
		}
	}
}

// A profile may name the models it wants instead of one id. The repository's own anthropic
// profiles do, so a provider release is adopted by discovery rather than by editing models.yaml,
// and each keeps a fixed model as the fallback until the endpoint has been listed.
func TestModelProfilesCanSelectTheirModelByDiscovery(t *testing.T) {
	bundle, err := Load(repoRoot(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	selecting := 0
	for _, p := range bundle.ModelProfilesFor("org-1", "proj-1") {
		if p.Select == nil {
			continue
		}
		selecting++
		if p.Select.ProjectID != "proj-1" || p.Select.Endpoint == "" || len(p.Select.Match) == 0 {
			t.Errorf("%s/%s: selector %+v is incomplete", p.Alias, p.Harness, p.Select)
		}
		if p.Model == "" {
			t.Errorf("%s/%s: a selecting profile needs a fallback model until discovery runs", p.Alias, p.Harness)
		}
	}
	if selecting == 0 {
		t.Fatal("no profile in .conductor/models.yaml selects its model by discovery")
	}
	// Without a project the selector has nowhere to look; ModelProfiles is the old API.
	for _, p := range bundle.ModelProfiles("org-1") {
		if p.Select != nil && p.Select.ProjectID != "" {
			t.Errorf("%s/%s: ModelProfiles must not invent a project", p.Alias, p.Harness)
		}
	}
}

func TestSelectOnlyProfileIsKeptAndWaitsForDiscovery(t *testing.T) {
	var b Bundle
	b.Models.Profiles = []ProfileSpec{
		{Alias: "worker.fast", Harness: "opencode", Provider: "ollama",
			Select: &SelectSpec{Endpoint: "ollama", Match: []string{"qwen*"}, Prefix: "ollama/"}},
		{Alias: "worker.fast", Harness: "claude"}, // neither model nor select: still skipped
		{Alias: "worker.general", Harness: "opencode", Enabled: boolPtr(false),
			Select: &SelectSpec{Endpoint: "ollama", Match: []string{"*"}}},
	}
	got := b.ModelProfilesFor("org-1", "proj-1")
	if len(got) != 2 {
		t.Fatalf("profiles = %+v", got)
	}
	if got[0].Model != "" || !got[0].Enabled || got[0].Select.Prefix != "ollama/" {
		t.Errorf("select-only profile: %+v", got[0])
	}
	if got[1].Enabled {
		t.Errorf("an operator's enabled:false must survive a selector: %+v", got[1])
	}
}

func boolPtr(v bool) *bool { return &v }

// The model-tier topology (README.md, "Model tiers"): four tiers, the frontier one at the top of the
// ladder, and the ladder the runtime derives from stored profiles kept equal to the file's.
func TestShippedModelTiers(t *testing.T) {
	bundle, err := Load(repoRoot(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	aliases := bundle.Models.Models.Aliases
	for name, tier := range map[string]domain.Tier{
		"reasoner.frontier": domain.TierT4, "planner.frontier": domain.TierT3, "reviewer.strong": domain.TierT3,
		"director": domain.TierT2, "worker.general": domain.TierT2,
		"executor.mechanical": domain.TierT1, "worker.fast": domain.TierT1, "verifier.cheap": domain.TierT1,
	} {
		a, ok := aliases[name]
		if !ok {
			t.Errorf("alias %s is missing", name)
			continue
		}
		if domain.Tier(a.Tier) != tier {
			t.Errorf("alias %s: tier %s, want %s", name, a.Tier, tier)
		}
	}
	if got := aliases["executor.mechanical"].DefaultEffort; got != string(domain.EffortLow) {
		t.Errorf("executor.mechanical effort = %s, want low", got)
	}
	if got := aliases["reasoner.frontier"].DefaultEffort; got != string(domain.EffortMax) {
		t.Errorf("reasoner.frontier effort = %s, want max", got)
	}

	ladder := bundle.Models.Models.Ladder
	if strings.Join(ladder, ",") != strings.Join(router.DefaultLadder, ",") {
		t.Errorf("models.yaml ladder %v differs from router.DefaultLadder %v", ladder, router.DefaultLadder)
	}
	for _, name := range ladder {
		if _, ok := aliases[name]; !ok {
			t.Errorf("ladder names undeclared alias %s", name)
		}
	}
	if top := ladder[len(ladder)-1]; domain.Tier(aliases[top].Tier) != domain.TierT4 {
		t.Errorf("top of the ladder %s is not the frontier tier", top)
	}

	// Every enabled profile meets its alias's capability floor, or Resolve would skip it.
	enabledByAlias := map[string]int{}
	for _, p := range bundle.ModelProfiles("org-1") {
		if !p.Enabled {
			continue
		}
		enabledByAlias[p.Alias]++
		if floor := aliases[p.Alias].CapabilityFloor; !p.HasCapabilities(floor) {
			t.Errorf("profile %s/%s (%s) misses its alias floor %v", p.Alias, p.Harness, p.Model, floor)
		}
	}
	for name := range aliases {
		if enabledByAlias[name] == 0 {
			t.Errorf("alias %s has no enabled profile", name)
		}
	}

	// Delegated director work (delphi --profile director: task-card compile and assess) runs
	// at the high effort the director contract asks for; routed sessions keep medium.
	var delphiDirector *domain.ModelProfile
	for _, p := range bundle.ModelProfiles("org-1") {
		if p.Alias == "director" && p.Harness == domain.DelphiHarness && p.Enabled {
			delphiDirector = &p
		}
	}
	if delphiDirector == nil {
		t.Fatal("no enabled delphi profile for the director alias")
	}
	if delphiDirector.Model != "claude-sonnet-5-5" || delphiDirector.ReasoningEffort != domain.EffortHigh {
		t.Errorf("delphi director = %s at %s, want claude-sonnet-5-5 at high",
			delphiDirector.Model, delphiDirector.ReasoningEffort)
	}
}

// The shipped dispatch.yaml sends breakthrough work to the frontier tier and fully specified
// work to the mechanical tier, with the director as the one step above it.
func TestShippedDispatchRoutesByTier(t *testing.T) {
	bundle, err := Load(repoRoot(t))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	d, issues := policy.CompileDispatch(&bundle.Dispatch.DispatchPolicy)
	if policy.HasErrors(issues) {
		t.Fatalf("lint: %v", issues)
	}
	opts := policy.ResolveOptions{Catalog: policy.ProfileCatalog(bundle.ModelProfiles("org-1"))}
	claude := []string{"claude"}
	resolve := func(labels []string, f domain.TaskFeatures, failures int) domain.DispatchDecision {
		t.Helper()
		dec, err := d.Resolve(policy.Facts{
			Task: domain.Task{Ref: "T-1", Labels: labels}, Features: f, Role: domain.RoleImplementer,
			PriorFailures: failures, Harnesses: claude,
		}, opts)
		if err != nil {
			t.Fatalf("resolve %v: %v", labels, err)
		}
		return dec
	}

	dec := resolve([]string{"breakthrough"}, domain.TaskFeatures{EstimatedFiles: 1}, 0)
	if dec.Lane != "frontier" || dec.Model != "claude-fable-5-1" || dec.Tier != domain.TierT4 ||
		dec.Effort != domain.EffortMax || dec.Review != "required" {
		t.Errorf("breakthrough: %+v", dec)
	}

	dec = resolve([]string{"runbook"}, domain.TaskFeatures{EstimatedFiles: 1}, 0)
	if dec.Lane != "mechanical" || dec.Model != "claude-haiku-5-5" || dec.Alias != "executor.mechanical" ||
		dec.Tier != domain.TierT1 || dec.Effort != domain.EffortLow {
		t.Errorf("mechanical: %+v", dec)
	}
	for _, failures := range []int{1, 5} {
		dec = resolve([]string{"mechanical"}, domain.TaskFeatures{EstimatedFiles: 1}, failures)
		if dec.Model != "claude-sonnet-5-5" || dec.Alias != "director" || dec.Effort != domain.EffortHigh {
			t.Errorf("mechanical after %d failure(s): want the director at high, got %+v", failures, dec)
		}
	}

	// Security work never takes the mechanical lane, and both labels mean frontier.
	dec = resolve([]string{"mechanical"}, domain.TaskFeatures{EstimatedFiles: 1, SecuritySensitive: true}, 0)
	if dec.Lane == "mechanical" {
		t.Errorf("security-sensitive work routed mechanically: %+v", dec)
	}
	dec = resolve([]string{"mechanical", "frontier"}, domain.TaskFeatures{EstimatedFiles: 1}, 0)
	if dec.Lane != "frontier" || dec.Tier != domain.TierT4 {
		t.Errorf("mechanical+frontier: %+v", dec)
	}
}
