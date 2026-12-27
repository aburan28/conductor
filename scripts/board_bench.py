#!/usr/bin/env python3
"""Board vs. pre-board coordination: a controlled, seeded swarm benchmark (docs/BOARD.md).

Run it through scripts/board-bench.sh, which starts a control plane, bootstraps the
principals and writes the token file this script reads.

Preregistered design (written before any run):
  Swarm: N agents, each a distinct principal with a claimed task and running attempt.
  Background chatter: every agent reports progress every CHATTER_S seconds (phase updates), as
    a real swarm does; this is the same in both arms and is what an observer must sift.
  Facts to coordinate: every FACT_S seconds a uniformly chosen agent (seeded RNG) raises a
    blocker addressed to another uniformly chosen agent. The fact carries a unique marker.
  Observers: every agent polls for new facts every POLL_S seconds (identical in both arms).
  Arm "events" (what Conductor had before the board): the blocked agent publishes the fact
    the only way it could, as the `blocker` field of coord_report_progress; observers poll
    GET /events?limit=200 and scan attempt.progress payloads for blockers (no addressing exists,
    so every agent must read every event).
  Arm "board": the blocked agent posts kind=blocker with @handle; observers poll
    GET /board/posts?since=<cursor>&kind=blocker,question (and addressed agents could use
    mention=me; we measure the broader read to be conservative).
  Metrics, per arm, per run:
    detect_latency_s  : publish -> first observation by ANY other agent (p50, p95)
    addressed_latency : publish -> observation by the addressed agent (p50, p95)
    completeness      : facts observed by the addressed agent / facts published
    bytes_per_agent   : response bytes each observer downloaded to stay informed (mean)
    reqs_per_agent    : requests each observer made (mean; equal by design)
    bytes_per_fact    : bytes downloaded per fact observed (the cost of one coordination fact)
    agent_ctx_bytes   : bytes an LLM agent would read to answer "what blocks whom right now"
                        once: coord_project_status + events scan (events arm) vs
                        coord_board_read kind=blocker (board arm)
  Caveat: detection latency is bounded below by the poll period in both arms and is NOT a
    differentiator of this design; the board's wake-up signal (board.posted on the SSE stream,
    and the digest in coord_get_work) is not exercised here.
  Controls: same seed per repetition index in both arms; same N, durations, poll period; arms
    alternate order per repetition; the control plane and database are shared and warm.
"""
import json, os, random, statistics, sys, threading, time, urllib.request, urllib.error

ENDPOINT = os.environ.get("ENDPOINT", "http://127.0.0.1:8090")
PROJECT = os.environ.get("PROJECT", "swarm")
N = int(os.environ.get("N", "8"))
DURATION_S = float(os.environ.get("DURATION_S", "90"))
POLL_S = float(os.environ.get("POLL_S", "3"))
FACT_S = float(os.environ.get("FACT_S", "6"))
CHATTER_S = float(os.environ.get("CHATTER_S", "2"))
REPS = int(os.environ.get("REPS", "3"))

tokens = {}
TOKENS_FILE = os.environ.get("TOKENS_FILE", os.path.join(os.path.dirname(__file__), "tokens.env"))
AGENTS = [f"agent{i}" for i in range(N)]

def load_tokens():
    for line in open(TOKENS_FILE):
        k, v = line.strip().split("=", 1)
        tokens[k] = v

class Stats:
    def __init__(self): self.lock = threading.Lock(); self.bytes = {a: 0 for a in AGENTS}; self.reqs = {a: 0 for a in AGENTS}

def api(agent, method, path, body=None, stats=None):
    req = urllib.request.Request(ENDPOINT + path, method=method,
        data=json.dumps(body).encode() if body is not None else None,
        headers={"Authorization": "Bearer " + tokens[agent], "Content-Type": "application/json"})
    for attempt in range(5):
        try:
            with urllib.request.urlopen(req, timeout=20) as r:
                raw = r.read()
                if stats is not None:
                    with stats.lock: stats.bytes[agent] += len(raw); stats.reqs[agent] += 1
                return r.status, (json.loads(raw) if raw else None)
        except urllib.error.HTTPError as e:
            raw = e.read()
            if stats is not None:
                with stats.lock: stats.bytes[agent] += len(raw); stats.reqs[agent] += 1
            try: return e.code, json.loads(raw)
            except Exception: return e.code, raw.decode(errors="replace")
        except Exception as e:
            if attempt == 4: raise
            time.sleep(0.2 * (attempt + 1))

def project_id():
    _, projects = api("agent0", "GET", "/v1/projects")
    for p in projects["projects"]:
        if p["slug"] == PROJECT: return p["id"]
    raise SystemExit("no project")

PID = None
P = None

# One claimed task + running attempt per agent, so progress reports (the pre-board channel)
# are possible. Reused across runs: the fence is per attempt.
fences = {}
def ensure_attempts(tag):
    for i, a in enumerate(AGENTS):
        code, out = api(a, "POST", P + "/work/start", {
            "summary": f"swarm worker {a} {tag}", "title": f"worker {a} {tag}",
            "scopes": [{"resource": f"dir:svc/{a}-{tag}", "mode": "write_exclusive"}]})
        if code not in (200, 201):
            raise SystemExit(f"start work for {a}: {code} {out}")
        fences[a] = {"task_id": out["task_id"], "lease_id": out["lease_id"],
                     "attempt_id": out["attempt_id"], "fencing_epoch": out["fencing_epoch"]}

def progress(a, phase, blocker="", summary=""):
    body = dict(fences[a]); body.update({"phase": phase, "summary": summary or f"{phase} in {a}", "blocker": blocker})
    code, out = api(a, "POST", f"/v1/attempts/{fences[a]['attempt_id']}/progress", body)
    assert code == 202, (code, out)

def finish_attempts():
    for a in AGENTS:
        f = fences[a]
        api(a, "POST", "/v1/tasks/" + f["task_id"] + "/release", {"lease_id": f["lease_id"], "fencing_epoch": f["fencing_epoch"], "attempt_id": f["attempt_id"]})

def run(arm, seed, rep):
    rng = random.Random(seed)
    stats = Stats()
    stop = threading.Event()
    published = {}   # marker -> (t_pub, from, to)
    seen_first = {}  # marker -> t
    seen_addressed = {}  # marker -> t
    lock = threading.Lock()
    tag = f"{arm}{rep}"
    ensure_attempts(tag)

    # Background chatter: progress every CHATTER_S from every agent (both arms).
    def chatter(a):
        k = 0
        while not stop.is_set():
            progress(a, ["planning", "implementing", "testing"][k % 3]); k += 1
            stop.wait(CHATTER_S)

    # Facts: every FACT_S a seeded agent raises a blocker addressed to a seeded other.
    def publisher():
        k = 0
        # A seeded phase offset, so publication is not aligned with the observers' poll ticks
        # (with aligned phases the latency metric only measures the alignment).
        stop.wait(rng.uniform(0, POLL_S))
        while not stop.is_set():
            stop.wait(FACT_S)
            if stop.is_set(): break
            src = rng.choice(AGENTS); dst = rng.choice([x for x in AGENTS if x != src])
            marker = f"BLK{rep}{k:04d}"; k += 1
            text = f"{marker} @{dst} I need dir:svc/{dst} released before I can run migrations"
            t0 = time.monotonic()
            if arm == "events":
                progress(src, "implementing", blocker=text, summary="blocked")
            else:
                code, out = api(src, "POST", P + "/board/posts", {"body": text, "kind": "blocker", "task": fences[src]["task_id"], "channel": "general"})
                assert code == 201, (code, out)
            with lock: published[marker] = (t0, src, dst)

    # Observers: every agent polls on the same period in both arms.
    def observer(a):
        cursor = 0
        if arm == "board":
            _, out = api(a, "GET", P + "/board/posts?limit=1")
            cursor = out["latest"]
        while not stop.is_set():
            stop.wait(POLL_S)
            t = time.monotonic()
            markers = []
            if arm == "events":
                _, out = api(a, "GET", P + "/events?limit=200", stats=stats)
                for e in out.get("events", []):
                    b = (e.get("payload") or {}).get("blocker") or ""
                    if "BLK" in b: markers.append(b.split()[0])
            else:
                _, out = api(a, "GET", P + f"/board/posts?since={cursor}&kind=blocker,question&limit=200", stats=stats)
                cursor = out["next_since"]
                for p in out["posts"]:
                    markers.append(p["body"].split()[0])
            with lock:
                for m in markers:
                    if m not in published: continue
                    _, src, dst = published[m]
                    if a == src: continue
                    seen_first.setdefault(m, t)
                    if a == dst: seen_addressed.setdefault(m, t)

    threads = [threading.Thread(target=chatter, args=(a,), daemon=True) for a in AGENTS]
    threads += [threading.Thread(target=observer, args=(a,), daemon=True) for a in AGENTS]
    threads += [threading.Thread(target=publisher, daemon=True)]
    for t in threads: t.start()
    time.sleep(DURATION_S)
    stop.set()
    for t in threads: t.join(timeout=30)
    # One final observation pass is NOT taken: completeness is what the live polling delivered.
    finish_attempts()

    # Context cost of answering "what blocks whom right now" once, as an LLM agent would.
    if arm == "events":
        _, st = api("agent0", "GET", P + "/status"); _, ev = api("agent0", "GET", P + "/events?limit=200")
        ctx = len(json.dumps(st)) + len(json.dumps(ev))
    else:
        _, bd = api("agent0", "GET", P + "/board/posts?kind=blocker,question&limit=200")
        ctx = len(json.dumps(bd))

    pubs = list(published.items())
    lat_first = [seen_first[m] - t0 for m, (t0, _, _) in pubs if m in seen_first]
    lat_addr = [seen_addressed[m] - t0 for m, (t0, _, _) in pubs if m in seen_addressed]
    def pct(xs, q):
        if not xs: return None
        xs = sorted(xs); return xs[min(len(xs) - 1, int(round(q * (len(xs) - 1))))]
    nfacts_seen = sum(1 for m, _ in pubs if m in seen_addressed)
    bytes_mean = statistics.mean(stats.bytes.values()); reqs_mean = statistics.mean(stats.reqs.values())
    return {
        "arm": arm, "rep": rep, "seed": seed, "facts_published": len(pubs),
        "completeness_addressed": nfacts_seen / len(pubs) if pubs else None,
        "completeness_any": len(lat_first) / len(pubs) if pubs else None,
        "detect_latency_p50": pct(lat_first, .5), "detect_latency_p95": pct(lat_first, .95),
        "addressed_latency_p50": pct(lat_addr, .5), "addressed_latency_p95": pct(lat_addr, .95),
        "bytes_per_agent": bytes_mean, "reqs_per_agent": reqs_mean,
        "bytes_per_fact_observed": (sum(stats.bytes.values()) / max(1, len(lat_first))),
        "agent_ctx_bytes_once": ctx,
    }

if __name__ == "__main__" and "--summary" not in sys.argv:
    load_tokens()
    PID = project_id()
    P = f"/v1/projects/{PID}"
    results = []
    for rep in range(REPS):
        seed = 1000 + rep
        order = ["events", "board"] if rep % 2 == 0 else ["board", "events"]
        for arm in order:
            r = run(arm, seed, rep); results.append(r)
            print(json.dumps(r), flush=True)
    out = os.environ.get("OUT", os.path.join(os.path.dirname(__file__), "results.jsonl"))
    with open(out, "w") as f:
        for r in results: f.write(json.dumps(r) + "\n")
    print("wrote", out)

# Summary table over results.jsonl: python3 scripts/board_bench.py --summary results.jsonl
def summarize(path):
    rows = [json.loads(l) for l in open(path) if l.strip()]
    keys = ["facts_published", "completeness_addressed", "detect_latency_p50", "detect_latency_p95",
            "addressed_latency_p95", "bytes_per_agent", "bytes_per_fact_observed", "agent_ctx_bytes_once"]
    print(f"{'metric':28s} {'events (median)':>18s} {'board (median)':>16s} {'ratio':>8s}")
    for k in keys:
        ev = [r[k] for r in rows if r["arm"] == "events" and r[k] is not None]
        bd = [r[k] for r in rows if r["arm"] == "board" and r[k] is not None]
        if not ev or not bd: continue
        e, b = statistics.median(ev), statistics.median(bd)
        ratio = (e / b) if b else float("inf")
        print(f"{k:28s} {e:18.3f} {b:16.3f} {ratio:8.1f}")

if __name__ == "__main__" and len(sys.argv) > 2 and sys.argv[1] == "--summary":
    summarize(sys.argv[2]); sys.exit(0)
