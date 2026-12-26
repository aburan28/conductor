"""Compact JSON stop/turn-end hook; reads one event from stdin, writes one decision."""

from __future__ import annotations

import argparse
import hashlib
import json
import subprocess
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from ledger import REFERENCE, connect, eligibility, get, get_context  # noqa: E402


def compact_failure(value: object) -> str:
    return str(value or "no repository changes").splitlines()[0][:160]


def compact_refs(value: object) -> list[str]:
    if not isinstance(value, list):
        return []
    return [ref for ref in value if isinstance(ref, str) and len(ref) <= 160
            and "\n" not in ref and REFERENCE.search(ref)][:20]


def repo_fingerprint(cwd: str) -> str | None:
    """Hash tracked diff and untracked paths/content to detect a changed worktree."""
    try:
        diff = subprocess.run(["git", "diff", "HEAD", "--binary"], cwd=cwd,
                              capture_output=True, check=True).stdout
        paths = subprocess.run(["git", "ls-files", "--others", "--exclude-standard", "-z"],
                               cwd=cwd, capture_output=True, check=True).stdout.split(b"\0")
    except (OSError, subprocess.CalledProcessError):
        return None
    digest = hashlib.sha256(diff)
    for path in sorted(p for p in paths if p):
        digest.update(path)
        try:
            digest.update((Path(cwd) / path.decode()).read_bytes())
        except (OSError, UnicodeDecodeError):
            pass
    return digest.hexdigest()


def git_head(cwd: str) -> str | None:
    try:
        return subprocess.run(["git", "rev-parse", "HEAD"], cwd=cwd,
                              capture_output=True, check=True, text=True).stdout.strip()
    except (OSError, subprocess.CalledProcessError):
        return None


def decide(conn, event: dict, max_noop: int) -> dict:
    session_key = str(event.get("session_id") or "__session__")
    context = get_context(conn, session_key) or get_context(conn, "__session__")
    lead_id = str(event.get("lead_id") or (context or {}).get("lead_id") or "")
    failure_mode = compact_failure(event.get("failure_mode"))
    cwd = str(event.get("cwd") or Path.cwd())
    head_sha = event.get("head_sha") or git_head(cwd)
    problem_scope = event.get("problem_scope") or (context or {}).get("problem_scope")
    lead = get(conn, lead_id) if lead_id else None
    if not event.get("failure_mode") and lead:
        failure_mode = compact_failure(lead["failure_mode"])
    if lead:
        status = eligibility(lead, head_sha=head_sha, problem_scope=problem_scope)
        if status["eligible"] and status["reason"] in ("head_changed", "scope_relaxed"):
            return {"decision": "allow", "reason": "re_eligible", "reopen_reason": status["reason"],
                    "redirect": {"lead_id": lead_id, "failure_mode": failure_mode,
                                 "evidence_refs": compact_refs(lead["evidence_refs"]),
                                 "next_allowed_action": "reconsider_lead"}}
        if not status["eligible"]:
            return {"decision": "block", "reason": "ruled_out",
                    "redirect": {"lead_id": lead_id, "failure_mode": compact_failure(lead["failure_mode"]),
                                 "evidence_refs": compact_refs(lead["evidence_refs"]),
                                 "next_allowed_action": "choose_another_lead_or_change_scope"}}

    key = session_key + ":" + lead_id
    fingerprint = failure_mode.strip().lower()
    previous = conn.execute("SELECT * FROM hook_state WHERE state_key=?", (key,)).fetchone()
    current_repo = repo_fingerprint(cwd)
    diff_bytes = event.get("diff_bytes")
    if diff_bytes is None:
        diff_bytes = 0 if current_repo is not None and previous and current_repo == previous["repo_fingerprint"] else 1
    if not isinstance(diff_bytes, int) or diff_bytes < 0:
        raise ValueError("diff_bytes must be a nonnegative integer")
    count = previous["noop_count"] + 1 if (diff_bytes == 0 and previous and previous["fingerprint"] == fingerprint) else (1 if diff_bytes == 0 else 0)
    conn.execute("""INSERT INTO hook_state (state_key, fingerprint, noop_count, repo_fingerprint)
                    VALUES (?, ?, ?, ?) ON CONFLICT(state_key) DO UPDATE SET
                    fingerprint=excluded.fingerprint, noop_count=excluded.noop_count,
                    repo_fingerprint=excluded.repo_fingerprint""",
                 (key, fingerprint, count, current_repo))
    conn.commit()
    action = "pivot_or_escalate" if count > max_noop else ("nudge_progress" if count else "continue")
    return {"decision": "block" if count > max_noop else "allow",
            "reason": "noop_limit" if count > max_noop else "within_noop_limit",
            "noop_count": count,
            "redirect": {"lead_id": lead_id, "failure_mode": failure_mode,
                         "evidence_refs": compact_refs(lead["evidence_refs"] if lead else event.get("evidence_refs", [])),
                         "next_allowed_action": action}}


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument("--db", default=".agent/leads.db")
    parser.add_argument("--max-noop", type=int, default=2)
    args = parser.parse_args()
    try:
        event = json.load(sys.stdin)
        if not isinstance(event, dict):
            raise ValueError("hook input must be a JSON object")
        with connect(args.db) as conn:
            result = decide(conn, event, args.max_noop)
        # Claude Code Stop hooks use decision=block + reason to keep the turn open.
        if result["decision"] == "block":
            result["reason"] = json.dumps(result["redirect"], separators=(",", ":"))
        print(json.dumps(result, separators=(",", ":")))
    except (ValueError, json.JSONDecodeError) as exc:
        print(json.dumps({"decision": "allow", "error": str(exc)}))


if __name__ == "__main__":
    main()
