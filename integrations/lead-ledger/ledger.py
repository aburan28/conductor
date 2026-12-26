"""SQLite-backed lead ledger shared by the MCP server and stop hook."""

from __future__ import annotations

import json
import re
import sqlite3
from pathlib import Path


SCOPES = {"exact": 0, "certified_approximation": 1, "approximation": 2}
STATUSES = {"open", "active", "ruled_out"}
REFERENCE = re.compile(r"(?:[\w./-]+:\d+)|(?:\b[0-9a-f]{7,40}\b)|(?:\b(?:test|bench(?:mark)?)[\w./:#-]*\b)", re.I)


def connect(db: str) -> sqlite3.Connection:
    path = Path(db)
    path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(path)
    conn.row_factory = sqlite3.Row
    conn.executescript("""
        PRAGMA journal_mode=WAL;
        CREATE TABLE IF NOT EXISTS leads (
            lead_id TEXT PRIMARY KEY,
            route TEXT NOT NULL,
            assumptions TEXT NOT NULL,
            problem_scope TEXT NOT NULL,
            status TEXT NOT NULL,
            failure_mode TEXT NOT NULL DEFAULT '',
            evidence_refs TEXT NOT NULL DEFAULT '[]',
            reopen_conditions TEXT NOT NULL DEFAULT '{}',
            last_head_sha TEXT,
            updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
        );
        CREATE TABLE IF NOT EXISTS hook_state (
            state_key TEXT PRIMARY KEY,
            fingerprint TEXT NOT NULL,
            noop_count INTEGER NOT NULL,
            repo_fingerprint TEXT
        );
        CREATE TABLE IF NOT EXISTS lead_context (
            context_key TEXT PRIMARY KEY,
            lead_id TEXT NOT NULL,
            problem_scope TEXT NOT NULL
        );
    """)
    return conn


def _tokens(value: str) -> set[str]:
    # Formula punctuation and generic search words should not hide the route's
    # distinctive concepts when a researcher rephrases a query.
    stop = {"the", "a", "an", "and", "or", "route", "via", "for", "with", "low", "high"}
    return {t for t in re.findall(r"[a-z][a-z0-9_]*", value.lower()) if len(t) > 1 and t not in stop}


def _assumptions(value: list[str]) -> list[str]:
    if not isinstance(value, list) or any(not isinstance(v, str) for v in value):
        raise ValueError("assumptions must be a list of strings")
    return sorted({" ".join(v.lower().split()) for v in value})


def _lead(row: sqlite3.Row) -> dict:
    item = dict(row)
    for key in ("assumptions", "evidence_refs", "reopen_conditions"):
        item[key] = json.loads(item[key])
    return item


def record(conn: sqlite3.Connection, *, lead_id: str, route: str,
           assumptions: list[str], problem_scope: str, status: str,
           failure_mode: str = "", evidence_refs: list[str] | None = None,
           reopen_conditions: dict | None = None, last_head_sha: str | None = None) -> dict:
    if not lead_id.strip() or not route.strip():
        raise ValueError("lead_id and route are required")
    if status not in STATUSES:
        raise ValueError(f"status must be one of {sorted(STATUSES)}")
    if problem_scope not in SCOPES:
        raise ValueError(f"problem_scope must be one of {sorted(SCOPES)}")
    refs = evidence_refs if evidence_refs is not None else []
    if not isinstance(refs, list) or any(not isinstance(v, str) for v in refs):
        raise ValueError("evidence_refs must be a list of strings")
    if len(refs) > 20 or any(len(v) > 160 or "\n" in v for v in refs):
        raise ValueError("evidence_refs must contain at most 20 short, single-line identifiers")
    if status == "ruled_out" and not any(REFERENCE.search(v) for v in refs):
        raise ValueError("ruled_out requires a repo path:line, commit SHA, or test/benchmark identifier in evidence_refs")
    conditions = reopen_conditions if reopen_conditions is not None else {}
    if not isinstance(conditions, dict):
        raise ValueError("reopen_conditions must be an object")
    if status == "ruled_out" and not conditions:
        conditions = {"on_head_change": True, "on_scope_relaxation": True}
    normalized = _assumptions(assumptions)
    conn.execute("""
        INSERT INTO leads (lead_id, route, assumptions, problem_scope, status,
                           failure_mode, evidence_refs, reopen_conditions, last_head_sha)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(lead_id) DO UPDATE SET
            route=excluded.route, assumptions=excluded.assumptions,
            problem_scope=excluded.problem_scope, status=excluded.status,
            failure_mode=excluded.failure_mode, evidence_refs=excluded.evidence_refs,
            reopen_conditions=excluded.reopen_conditions, last_head_sha=excluded.last_head_sha,
            updated_at=CURRENT_TIMESTAMP
    """, (lead_id, route, json.dumps(normalized), problem_scope, status,
          failure_mode, json.dumps(refs), json.dumps(conditions), last_head_sha))
    conn.commit()
    return get(conn, lead_id)


def get(conn: sqlite3.Connection, lead_id: str) -> dict | None:
    row = conn.execute("SELECT * FROM leads WHERE lead_id=?", (lead_id,)).fetchone()
    return _lead(row) if row else None


def set_context(conn: sqlite3.Connection, *, context_key: str,
                lead_id: str, problem_scope: str) -> dict:
    if not context_key.strip():
        raise ValueError("context_key is required")
    if not get(conn, lead_id):
        raise ValueError("lead_id does not exist")
    if problem_scope not in SCOPES:
        raise ValueError(f"problem_scope must be one of {sorted(SCOPES)}")
    conn.execute("""INSERT INTO lead_context (context_key, lead_id, problem_scope)
                    VALUES (?, ?, ?) ON CONFLICT(context_key) DO UPDATE SET
                    lead_id=excluded.lead_id, problem_scope=excluded.problem_scope""",
                 (context_key, lead_id, problem_scope))
    conn.commit()
    return {"context_key": context_key, "lead_id": lead_id,
            "problem_scope": problem_scope}


def get_context(conn: sqlite3.Connection, context_key: str) -> dict | None:
    row = conn.execute("SELECT * FROM lead_context WHERE context_key=?", (context_key,)).fetchone()
    return dict(row) if row else None


def eligibility(lead: dict, *, head_sha: str | None = None,
                problem_scope: str | None = None) -> dict:
    if lead["status"] != "ruled_out":
        return {"eligible": True, "reason": "open"}
    rules = lead["reopen_conditions"]
    if (rules.get("on_head_change") and head_sha and lead["last_head_sha"]
            and head_sha != lead["last_head_sha"]):
        return {"eligible": True, "reason": "head_changed"}
    if (rules.get("on_scope_relaxation") and problem_scope in SCOPES
            and SCOPES[problem_scope] > SCOPES[lead["problem_scope"]]):
        return {"eligible": True, "reason": "scope_relaxed"}
    return {"eligible": False, "reason": "ruled_out"}


def query(conn: sqlite3.Connection, *, route: str, assumptions: list[str],
          head_sha: str | None = None, problem_scope: str | None = None) -> list[dict]:
    sought = _tokens(route)
    normalized = _assumptions(assumptions)
    matches = []
    for row in conn.execute("SELECT * FROM leads"):
        lead = _lead(row)
        if lead["assumptions"] != normalized:
            continue
        terms = _tokens(lead["route"])
        common = sought & terms
        if not sought or not terms or len(common) < 2 or len(common) / min(len(sought), len(terms)) < 0.67:
            continue
        matches.append({"lead": lead, "overlap_terms": sorted(common),
                        "eligibility": eligibility(lead, head_sha=head_sha,
                                                   problem_scope=problem_scope)})
    return matches
