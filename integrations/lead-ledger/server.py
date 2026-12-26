"""Lead ledger MCP server. Run: python server.py --db .agent/leads.db"""

import argparse

from mcp.server.fastmcp import FastMCP

from ledger import connect, eligibility, get, query, record, set_context


parser = argparse.ArgumentParser()
parser.add_argument("--db", default=".agent/leads.db")
args = parser.parse_args() if __name__ == "__main__" else parser.parse_args([])
mcp = FastMCP("lead-ledger")


@mcp.tool()
def ledger_record(lead_id: str, route: str, assumptions: list[str],
                  problem_scope: str, status: str, failure_mode: str = "",
                  evidence_refs: list[str] | None = None,
                  reopen_conditions: dict | None = None,
                  last_head_sha: str | None = None) -> dict:
    """Save a research lead. ruled_out requires a concrete evidence reference."""
    with connect(args.db) as conn:
        return record(conn, lead_id=lead_id, route=route, assumptions=assumptions,
                      problem_scope=problem_scope, status=status,
                      failure_mode=failure_mode, evidence_refs=evidence_refs,
                      reopen_conditions=reopen_conditions, last_head_sha=last_head_sha)


@mcp.tool()
def ledger_query(route: str, assumptions: list[str], head_sha: str | None = None,
                 problem_scope: str | None = None) -> list[dict]:
    """Find overlapping leads with identical assumptions and current eligibility."""
    with connect(args.db) as conn:
        return query(conn, route=route, assumptions=assumptions,
                     head_sha=head_sha, problem_scope=problem_scope)


@mcp.tool()
def ledger_get(lead_id: str, head_sha: str | None = None,
               problem_scope: str | None = None) -> dict | None:
    """Read one lead and check whether a ruled-out lead may be reopened."""
    with connect(args.db) as conn:
        lead = get(conn, lead_id)
        return {"lead": lead, "eligibility": eligibility(lead, head_sha=head_sha,
                                                          problem_scope=problem_scope)} if lead else None


@mcp.tool()
def ledger_set_context(lead_id: str, problem_scope: str,
                       context_key: str = "__session__") -> dict:
    """Select the current lead and scope for a session's native Stop hook."""
    with connect(args.db) as conn:
        return set_context(conn, context_key=context_key, lead_id=lead_id,
                           problem_scope=problem_scope)


if __name__ == "__main__":
    mcp.run(transport="stdio")
