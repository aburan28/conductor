# Lead ledger and Conductor MCP

Conductor coordinates work on a repository. A research lead ledger answers a
different question: whether a proposed approach has already been tried under
the same assumptions, and when it may be reconsidered. Keep the lead ledger as
an optional, local MCP server beside Conductor rather than adding lead state to
Conductor's shared task API.

## Guardrail assessment

| Guardrail | Conductor today | Needed in a lead ledger |
| --- | --- | --- |
| Evidence for `ruled_out` | `memory_remember` accepts a summary and kind; neither its tool schema nor the stored `Observation` has status or evidence references (`internal/mcp/memory.go:37-44`, `internal/memory/store.go:23-34`). | Reject a ruling unless `evidence_refs` contains a repo path and line, commit SHA, or test/benchmark identifier. |
| Route deduplication | `conductor_check_conflicts` checks task intent and file scope (`internal/mcp/tools.go:42-58`). Its duplicate signature uses task summary and scopes (`internal/coord/service.go:491-508`, `internal/privacy/fingerprint.go:113-132`). | Compare research routes under *identical assumptions*, including rephrased route names. Do not treat a similar task as proof that a lead is ruled out. |
| No-op circuit breaker and compact redirect | Conductor's Stop hooks checkpoint sessions and observe private memory (`internal/integrations/hooks.go:22-29`, `internal/integrations/hooks.go:46-55`). They do not enforce a repeated zero-diff pivot rule. | Count consecutive identical no-change turns; after two, return a pivot/escalation action. Pass only lead ID, failure mode, evidence references, and next action to the model. |
| Reopening | The private memory record has no `last_head_sha`, `problem_scope`, or `reopen_conditions` fields (`internal/memory/store.go:23-34`). | Store those fields with each ruling and recalculate eligibility when HEAD changes or scope relaxes. |

## Placement and hook contract

The control-plane MCP gateway is designed as a thin translator with no
independent state and a small tool set (`docs/DESIGN.md:257-272`). Personal
observations are deliberately kept out of the shared API, Postgres, and HTTP
MCP endpoint (`docs/DESIGN.md:233-238`). Conductor exposes private memory tools
only through its local stdio gateway (`internal/mcp/server.go:259-263`,
`internal/mcp/tools.go:291-297`). A local SQLite ledger follows that privacy
boundary without changing task duplicate decisions or requiring the shared
control plane to understand research approaches.

Conductor's integration preserves unrelated hooks while adding its own
(`internal/integrations/hooks.go:63-70`, `internal/integrations/hooks.go:88-115`). A
separate Stop hook can therefore coexist with its checkpoint and memory hooks.
Conductor's native hook parser reads session, working directory, event, tool,
and file-path data, but no lead ID or problem scope (`cmd/conductor/hook.go:68-80`).
Lead-specific blocking and scope reopening require the ledger's own session
state or a runner that supplies those fields. HEAD can be read from Git locally;
it should never be inferred from a transcript excerpt. No full log or
transcript should appear in a Stop-hook redirect.

## Verification boundary

The four deterministic cases for the separate ledger are: reject an empty
`evidence_refs` ruling; match the rephrased moment-oracle route under identical
assumptions; pivot on the third identical zero-diff turn; and allow a ruling to
be reconsidered after a matching HEAD or scope change. Conductor's existing
task-duplicate and private-memory tests do not establish these lead-specific
behaviors. Validate them against the ledger's MCP tool and Stop hook before
advertising this integration as enforcing the guardrails.
