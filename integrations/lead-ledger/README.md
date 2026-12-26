# Local research lead ledger

This optional MCP server tracks attempted research routes in a project-local
SQLite database. It complements Conductor's coordination MCP: Conductor checks
task ownership and file conflicts, while this ledger checks repeated routes and
unproductive turns. Lead data stays on the machine running the coding tool.
Conductor's shared API, PostgreSQL database, and HTTP MCP endpoint do not
receive the lead records.

Requires Python 3.10+ and the `mcp` package:

```sh
python -m pip install -r integrations/lead-ledger/requirements.txt
```

Run Conductor's `conductor integrate codex` or `conductor integrate claude` as
usual. Then add this **separate** MCP server from the repository root:

```sh
codex mcp add ledger -- python integrations/lead-ledger/server.py --db .agent/leads.db
# Or, for Claude Code:
claude mcp add ledger -- python integrations/lead-ledger/server.py --db .agent/leads.db
```

Add another `Stop` hook group to `.codex/hooks.json` or
`.claude/settings.json`, leaving Conductor's hook groups intact:

```json
{
  "hooks": {
    "Stop": [{
      "hooks": [{
        "type": "command",
        "command": "python integrations/lead-ledger/scripts/ledger_hook.py --db .agent/leads.db --max-noop 2",
        "timeout": 15
      }]
    }]
  }
}
```

Merge the new `Stop` group into an existing `Stop` array; do not replace that
array. Conductor's integration merger preserves unrelated hook groups.
`.agent/leads.db*` is ignored by this repository's `.gitignore`.

## Using the tools

1. Call `ledger_query(route, assumptions, head_sha, problem_scope)` before
   retrying a route. Matches require identical normalized assumptions and at
   least two overlapping route terms.
2. Call `ledger_record` for a route and outcome. `ruled_out` requires an
   `evidence_refs` entry containing a `path:line`, commit SHA, or test/benchmark
   identifier. Pass the current HEAD as `last_head_sha` for a ruled-out route.
3. Call `ledger_set_context(lead_id, problem_scope)` to select the lead for a
   native Stop hook. If the session ID is available, pass it as `context_key`
   for isolation; the default `__session__` is shared by local sessions using
   the same database. Call it again when the problem scope changes.

Default reopen conditions are `on_head_change` and `on_scope_relaxation`. An
exact ruling becomes eligible when the current scope changes to
`certified_approximation` or `approximation`. A HEAD change also makes it
eligible when `last_head_sha` was recorded. `ledger_get` and `ledger_query`
return the effective eligibility without deleting the ruling or its evidence.

The hook reads one JSON event from stdin. Codex and Claude Code supply
`session_id` and `cwd`; the hook gets HEAD from Git and the selected lead/scope
from `ledger_set_context`. A custom runner may additionally supply `lead_id`,
`failure_mode`, `diff_bytes`, `head_sha`, `problem_scope`, and `evidence_refs`.
With no `diff_bytes`, the hook compares the Git worktree to the prior Stop event
for the same session. Two identical zero-change failures are allowed; the
third blocks the turn and requests `pivot_or_escalate`. It emits only a compact
redirect with `lead_id`, `failure_mode`, `evidence_refs`, and
`next_allowed_action`.

Test locally:

```sh
python -m unittest discover -s integrations/lead-ledger/tests -v
```
