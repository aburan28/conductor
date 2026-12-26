import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from ledger import connect, query, record, set_context  # noqa: E402
from scripts.ledger_hook import decide  # noqa: E402


class LedgerTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.db = str(Path(self.temp.name) / "leads.db")
        self.conn = connect(self.db)
        self.addCleanup(self.conn.close)

    def test_gate_rejects_empty_evidence_via_mcp_tool(self):
        import server
        original = server.args.db
        server.args.db = self.db
        try:
            with self.assertRaisesRegex(ValueError, "ruled_out requires"):
                server.ledger_record("lead-1", "moment route", [], "exact",
                                     "ruled_out", evidence_refs=[])
        finally:
            server.args.db = original

    def test_dedup_rephrased_route(self):
        record(self.conn, lead_id="moment-1", route="moment route / B^{1+o(1)} oracle",
               assumptions=["bounded B", "oracle available"], problem_scope="exact", status="open")
        matches = query(self.conn, route="low/high moment oracle",
                        assumptions=["oracle available", "bounded B"])
        self.assertEqual([m["lead"]["lead_id"] for m in matches], ["moment-1"])
        self.assertEqual(query(self.conn, route="low/high moment oracle",
                               assumptions=["different assumptions"]), [])

    def test_circuit_breaker_on_third_identical_noop(self):
        event = {"lead_id": "route-1", "failure_mode": "no repository changes / O(B^3)",
                 "diff_bytes": 0, "cwd": self.temp.name}
        outputs = [decide(self.conn, event, 2) for _ in range(3)]
        self.assertEqual([v["decision"] for v in outputs], ["allow", "allow", "block"])
        self.assertEqual([v["noop_count"] for v in outputs], [1, 2, 3])
        self.assertEqual(outputs[2]["redirect"]["next_allowed_action"], "pivot_or_escalate")
        self.assertEqual(set(outputs[2]["redirect"]),
                         {"lead_id", "failure_mode", "evidence_refs", "next_allowed_action"})
        self.assertEqual(decide(self.conn, {**event, "diff_bytes": 5}, 2)["noop_count"], 0)

    def test_reopen_on_head_or_relaxed_scope(self):
        record(self.conn, lead_id="dead-end", route="moment oracle", assumptions=[],
               problem_scope="exact", status="ruled_out", failure_mode="O(B^3)",
               evidence_refs=["tests/test_oracle.py:42"],
               reopen_conditions={"on_head_change": True, "on_scope_relaxation": True},
               last_head_sha="abc1234")
        base = {"lead_id": "dead-end", "failure_mode": "O(B^3)", "diff_bytes": 0,
                "head_sha": "abc1234", "problem_scope": "exact", "cwd": self.temp.name}
        self.assertEqual(decide(self.conn, base, 2)["decision"], "block")
        changed = decide(self.conn, {**base, "head_sha": "def5678"}, 2)
        relaxed = decide(self.conn, {**base, "problem_scope": "certified_approximation"}, 2)
        self.assertEqual(changed["redirect"]["next_allowed_action"], "reconsider_lead")
        self.assertEqual(relaxed["redirect"]["next_allowed_action"], "reconsider_lead")
        self.assertEqual(changed["decision"], "allow")
        self.assertEqual(relaxed["decision"], "allow")

    def test_native_stop_uses_context_to_reopen(self):
        record(self.conn, lead_id="dead-end", route="moment oracle", assumptions=[],
               problem_scope="exact", status="ruled_out", failure_mode="O(B^3)",
               evidence_refs=["tests/test_oracle.py:42"], last_head_sha="abc1234")
        set_context(self.conn, context_key="session-1", lead_id="dead-end",
                    problem_scope="exact")
        event = {"session_id": "session-1", "head_sha": "abc1234",
                 "cwd": self.temp.name}
        self.assertEqual(decide(self.conn, event, 2)["decision"], "block")
        set_context(self.conn, context_key="session-1", lead_id="dead-end",
                    problem_scope="certified_approximation")
        reopened = decide(self.conn, event, 2)
        self.assertEqual(reopened["decision"], "allow")
        self.assertEqual(reopened["redirect"]["next_allowed_action"], "reconsider_lead")


if __name__ == "__main__":
    unittest.main()
