"""write_agentbench.py: writes one agentic benchmark file per model (suite coding, without the values the
control plane derives from the task lines) from the data refresh_data.sh pulled into the state directory.

    python3 write_agentbench.py --state-dir STATE_DIR --out OUT_DIR SHORT [SHORT...]
        [--benches tb,swep,aider] [--compose COMPOSE_FILE] [--derived]

Reads, in STATE_DIR: export-*.jsonl (host/trial_export.py), jobtimes.jsonl, ledger*.jsonl (one line per job:
agents, retry, usage proxy), proxy-*.jsonl and ipmap-*.jsonl (usage proxy logs, task container addresses), and
the card's compose file (default compose-SHORT.yaml; --compose for a run that used another version of the
card). Task lists and Terminal-Bench tables come from ../tasks, model settings from ../models.json.

Rules: real values only; null where nothing recorded the value (never 0); a retry job replaces the original
attempt of the same task and sets harness_retries 1. token_source is gateway when every job in the file went
through the usage proxy (tokens and requests per task from its log), harness otherwise.
--benches writes a file with only those benchmarks (a polyglot run on a changed card gets a file of its own).
--derived adds the values the control plane derives (passed, outcomes, efficiency, wall seconds).
"""
import argparse
import collections
import glob
import hashlib
import json
import os
import re
from datetime import datetime, timezone


def statistics_mean(v):
    v = [x for x in v if x is not None]
    return sum(v) / len(v) if v else 0.0


HERE = os.path.dirname(os.path.abspath(__file__))
TASKS = os.path.join(HERE, "..", "tasks")
ap = argparse.ArgumentParser(description="Write agentic benchmark files (suite coding).")
ap.add_argument("--state-dir", required=True, help="the state directory refresh_data.sh pulled the data into")
ap.add_argument("--out", required=True, help="directory the files are written to")
ap.add_argument("--benches", default="tb,swep,aider", help="benchmarks in the file (comma separated)")
ap.add_argument("--compose", help="compose file of the card the runs used (default STATE_DIR/compose-SHORT.yaml)")
ap.add_argument("--derived", action="store_true", help="also write the values the control plane derives")
ap.add_argument("shorts", nargs="+", metavar="SHORT", help="model keys of models.json")
A = ap.parse_args()
DATA, OUT, SHORTS, DERIVED = A.state_dir, A.out, A.shorts, A.derived
MODELS = json.load(open(os.path.join(HERE, "..", "models.json")))


def jsonl(pattern):
    return [json.loads(line) for f in sorted(glob.glob(os.path.join(DATA, pattern))) for line in open(f) if line.strip()]


LEDGER = {j["job"]: j for j in jsonl("ledger*.jsonl")}   # job -> {"n": agents, "retry": bool, "usage_proxy": bool}
JOB_N = {k: v["n"] for k, v in LEDGER.items()}
RETRY_JOBS = {k for k, v in LEDGER.items() if v.get("retry")}
BENCH = {
    "tb": {"benchmark": "terminal-bench-subset40/1.0.0", "tasks_total": 40,
           "harness": {"name": "terminus-2", "version": "harbor-0.27.0", "agent_timeout_seconds": None, "max_model_calls": None},
           "dataset": {"name": "terminal-bench (Harbor registry)", "revision": "2.0"}, "order": "terminal-bench-subset40.txt"},
    # swe: SWE-bench Verified Mini, no longer in the bundle; kept to write the files of the earlier runs again.
    "swe": {"benchmark": "swe-bench-verified-mini/1.0.0", "tasks_total": 50,
            "harness": {"name": "mini-swe-agent", "version": "2.4.6", "agent_timeout_seconds": 3000, "max_model_calls": None},
            "dataset": {"name": "MariusHobbhahn/swe-bench-verified-mini (tasks from the Harbor swebench-verified 1.0 dataset)",
                        "revision": "b316c349947c29963fce3f4a65967c9807a4b673"}, "order": "swe-bench-verified-mini.txt"},
    "swep": {"benchmark": "swe-bench-polyglot60/1.0.0", "tasks_total": 60,
             "harness": {"name": "mini-swe-agent", "version": "2.4.6", "agent_timeout_seconds": 3000, "max_model_calls": None},
             "dataset": {"name": "princeton-nlp/SWE-bench_Verified (Python) and SWE-bench/SWE-bench_Multilingual (JavaScript, Rust, Go, Java), tasks from the Harbor swebench-verified 1.0 and swebench_multilingual 1.0 datasets",
                         "revision": "c104f840cc67f8b6eec6f759ebc8b2693d585d4a (Verified), 846e647b9f33c0b51b739d005d13d85493c9af09 (Multilingual)"},
             "order": "swe-bench-polyglot60.tsv"},
    "aider": {"benchmark": "aider-polyglot-pass1/1.0.0", "tasks_total": 225,
              "harness": {"name": "aider", "version": "0.86.2", "agent_timeout_seconds": 1800, "max_model_calls": None},
              "dataset": {"name": "aider-polyglot (Harbor registry)", "revision": "1.0"}, "order": None},
}
BENCH = {b: BENCH[b] for b in A.benches.split(",")}
OUTCOME = {"pass": "passed", "wrong_answer": "wrong_answer", "timeout": "timeout", "context_exceeded": "context_exceeded",
           "tool_call_parse": "tool_call_parse_error", "compile_error": "compile_error", "harness_error": "harness_error"}


def parse_ts(s): return datetime.fromisoformat(s.replace("Z", "+00:00"))
def z(s): return parse_ts(s).astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
def split(job):
    b, _, rest = job.partition("-")
    m = re.sub(r"-r\d+[a-z]?$", "", rest)
    return b, m


rows = jsonl("export-*.jsonl")
jobs = jsonl("jobtimes.jsonl")
aider_order = sorted({r["task"] for r in rows if r["job"].startswith("aider-")})
TB_TIMEOUT = json.load(open(os.path.join(TASKS, "terminal-bench-timeouts.json")))  # each Terminal-Bench task's own agent limit
TB_CATEGORY = json.load(open(os.path.join(TASKS, "terminal-bench-categories.json")))  # each Terminal-Bench task's metadata.category
GROUPED_BY = {"tb": "category", "swe": "repository", "swep": "language", "aider": "language"}
SWEP = {line.split("\t")[2]: line.split("\t")[0] for line in open(os.path.join(TASKS, "swe-bench-polyglot60.tsv")) if line.strip()}
def group_of(b, task):
    if b == "tb":
        return TB_CATEGORY[task]
    if b == "swep":  # the task's language, from the selection list
        return SWEP[task]
    if b == "swe":   # instance id owner__repo-number: the repository's name
        return task.split("__", 1)[1].rsplit("-", 1)[0]
    return task.split("_")[1]  # polyglot_<language>_<exercise>
AIDER_DEVIATION = {"temperature": 0, "top_p": None, "reasoning_effort": None,
                   "reason": "Aider 0.86.2 sent its default for unknown models (temperature 0, no top_p, no reasoning setting); thinking followed the engine's default"}


def proxy_usage():
    """Requests per trial from the usage proxy's logs: TB and SWE by the X-Session-ID header (<trial>__agent),
    Aider by the requesting container's address at the request's time. Address matching stays within one
    harness host (proxy-HOST.jsonl with ipmap-HOST.jsonl): every host's task containers use the same Docker
    subnet, so the same address names different trials on different hosts."""
    by = collections.defaultdict(list)
    for pf in sorted(glob.glob(os.path.join(DATA, "proxy-*.jsonl"))):
        host = os.path.basename(pf)[len("proxy-"):-len(".jsonl")]
        ipmap = collections.defaultdict(list)
        for m in jsonl("ipmap-%s.jsonl" % host):
            ipmap[m["ip"]].append((m["t"], m["trial"]))
        for r in jsonl(os.path.basename(pf)):
            sess = r.get("session") or ""
            if sess.endswith("__agent"):
                by[sess[:-len("__agent")].lower()].append(r)
            elif r.get("client_ip") in ipmap:
                near = [tr for t, tr in ipmap[r["client_ip"]] if abs(t - r["time_start"]) <= 20]
                if near:
                    by[near[0].lower()].append(r)   # ipmap has the container name: lower case
    return by


PROXY = proxy_usage()


def gateway_fields(trial, routing):
    rs = [r for r in PROXY.get(trial.lower(), []) if r.get("model") == routing]
    if not rs:
        return {"model_calls": None, "input_tokens": None, "output_tokens": None, "reasoning_tokens": None,
                "cached_input_tokens": None, "max_prompt_tokens": None}
    def tot(k):
        v = [r[k] for r in rs if r.get(k) is not None]
        return sum(v) if v else None
    pr = [r["prompt_tokens"] for r in rs if r.get("prompt_tokens") is not None]
    return {"model_calls": len(rs), "input_tokens": tot("prompt_tokens"), "output_tokens": tot("completion_tokens"),
            "reasoning_tokens": tot("reasoning_tokens"), "cached_input_tokens": tot("cached_tokens"),
            "max_prompt_tokens": max(pr) if pr else None}


def pick(short, b):
    best = {}
    for r in rows:
        bb, m = split(r["job"])
        if bb != b or m != short:
            continue
        cur = best.get(r["task"])
        retry = r["job"] in RETRY_JOBS
        # a retry replaces the original; a cut-off retry attempt (harness_error without agent time) does not
        if cur is None or (retry and r["agent_seconds"] is not None and (cur["job"] not in RETRY_JOBS or r["job"] > cur["job"])):
            best[r["task"]] = r
    return best


def concurrency(short):
    """Most agents at once against the replica: overlap of the trial windows of every job of the model."""
    ev = []
    for r in rows:
        if split(r["job"])[1] == short and split(r["job"])[0] in BENCH and r["started_at"] and r["finished_at"]:
            ev += [(parse_ts(r["started_at"]), 1), (parse_ts(r["finished_at"]), -1)]
    cur = mx = 0
    for _, d in sorted(ev, key=lambda e: (e[0], e[1])):
        cur += d
        mx = max(mx, cur)
    win = [(parse_ts(j["started"]), parse_ts(j["finished"] or j["started"]), JOB_N.get(j["job"], 0)) for j in jobs
           if split(j["job"])[1] == short and split(j["job"])[0] in BENCH and j.get("started") and j["job"] in JOB_N]
    conf = 0
    for s, _, _ in win:
        conf = max(conf, sum(n for s2, f2, n in win if s2 <= s <= f2))
    return conf, mx


def stat(vals, passed):
    v = [x for x in vals if x is not None]
    if not v:
        return {"per_task": None, "total_per_passed": None, "total": None}
    tot = sum(v)
    return {"per_task": round(tot / len(v), 1), "total_per_passed": round(tot / passed, 1) if passed else None, "total": int(tot)}


def flow(d):
    def val(v):
        if v is None:
            return "null"
        if isinstance(v, bool):
            return "true" if v else "false"
        if isinstance(v, (int, float)):
            return repr(v)
        return "'%s'" % str(v).replace("'", "''") if re.search(r"[:\s{}\[\],#&*!|>'\"%@`]|^\d", str(v)) or str(v) in ("null", "true", "false") else str(v)
    return "{" + ", ".join("%s: %s" % (k, val(v)) for k, v in d.items()) + "}"


for short in SHORTS:
    meta = MODELS[short]
    limit, effort, ngpu = meta["request_limit"], meta["reasoning_effort"], meta["gpus"]
    compose = open(A.compose or os.path.join(DATA, "compose-%s.yaml" % short), "rb").read()
    image = re.search(r"^\s*image:\s*(\S+)", compose.decode(), re.M).group(1)
    conf, observed = concurrency(short)
    # gateway tokens only when every job this file uses went through the usage proxy
    used = {r["job"] for b in BENCH for r in pick(short, b).values()}
    gateway = bool(used) and all(LEDGER.get(j, {}).get("usage_proxy") for j in used)
    results = []
    starts = []
    for b, spec in BENCH.items():
        best = pick(short, b)
        if not best:
            continue
        order = ([line.split("\t")[2] for line in open(os.path.join(TASKS, spec["order"])) if line.strip()] if spec["order"].endswith(".tsv")
                 else [line.strip() for line in open(os.path.join(TASKS, spec["order"])) if line.strip()]) if spec["order"] else aider_order
        missing = [t for t in order if t not in best]
        if missing:
            raise SystemExit("%s %s: %d tasks without a result (%s ...)" % (short, b, len(missing), missing[0]))
        tl = [best[t] for t in order]
        if gateway:
            tl = [dict(r, **gateway_fields(r["trial"], meta["routing"])) for r in tl]
        passed = sum(1 for r in tl if r["outcome"] == "pass")
        oc = collections.Counter(OUTCOME[r["outcome"]] for r in tl)
        tasks = []
        for r in tl:
            tasks.append({"task": r["task"], "group": group_of(b, r["task"]), "attempt": 1, "harness_retries": 1 if r["job"] in RETRY_JOBS else 0,
                          "outcome": OUTCOME[r["outcome"]], "started_at": z(r["started_at"]), "finished_at": z(r["finished_at"]),
                          "agent_seconds": round(r["agent_seconds"], 1), "trial_seconds": round(r["trial_seconds"], 1) if r["trial_seconds"] is not None else None,
                          "agent_timeout_seconds": TB_TIMEOUT[r["task"]] if b == "tb" else None,
                          "engine_queue_seconds": None,
                          "model_calls": None if (b == "aider" and not r["model_calls"]) or r["model_calls"] is None else int(r["model_calls"]),
                          "input_tokens": r["input_tokens"], "cached_input_tokens": r["cached_input_tokens"],
                          "output_tokens": r["output_tokens"], "reasoning_tokens": r["reasoning_tokens"],
                          "max_prompt_tokens": r["max_prompt_tokens"]})
        st = min(parse_ts(r["started_at"]) for r in tl)
        fi = max(parse_ts(r["finished_at"]) for r in tl)
        starts.append(st)
        ag = [r["agent_seconds"] for r in tl]
        results.append({
            "benchmark": spec["benchmark"], "harness": spec["harness"], "dataset": spec["dataset"],
            "settings_deviation": AIDER_DEVIATION if b == "aider" else None, "grouped_by": GROUPED_BY[b],
            "tasks_total": spec["tasks_total"], "attempts_per_task": 1, "passed": passed,
            "outcomes": {k: oc.get(k, 0) for k in ["passed", "wrong_answer", "timeout", "context_exceeded", "tool_call_parse_error", "compile_error", "harness_error"]},
            "efficiency": {"input_tokens": stat([r["input_tokens"] for r in tl], passed),
                           "cached_input_tokens": stat([r["cached_input_tokens"] for r in tl], passed),
                           "output_tokens": stat([r["output_tokens"] for r in tl], passed),
                           "reasoning_tokens": stat([r["reasoning_tokens"] for r in tl], passed),
                           "model_calls_per_task": round(statistics_mean([t["model_calls"] for t in tasks]), 2),
                           "agent_seconds": {"per_task": round(sum(ag) / len(ag), 1), "total_per_passed": round(sum(ag) / passed, 1) if passed else None, "total": round(sum(ag), 1)},
                           "engine_queue_seconds": None},
            "duration": {"started_at": st.strftime("%Y-%m-%dT%H:%M:%SZ"), "finished_at": fi.strftime("%Y-%m-%dT%H:%M:%SZ"), "wall_seconds": round((fi - st).total_seconds(), 1)},
            "tasks": tasks})
    first = min(starts)
    comparable = observed <= 8 and (limit is None or observed <= limit)
    doc_head = {
        "$schema": "https://schemas.onprem.ai/ai-deploy-profiles/v1.0.0/agentic-benchmark.schema.json",
        "measured_on": first.strftime("%Y-%m-%dT%H:%M:%SZ"), "measured_by": "onprem-ai", "suite": "coding",
        "model": {"routing_model_id": meta["routing"], "deploy_profile_path": meta["card"]},
        "subject": {"hardware": {"gpu": {"product": "nvidia-rtx-pro-6000-blackwell", "count": ngpu}}, "engine": {"image": image},
                    "compose_sha256": hashlib.sha256(compose).hexdigest()},
        "run": {"settings": {"temperature": meta["temperature"], "top_p": meta["top_p"], "reasoning_effort": effort},
                "concurrency": {"agents_configured": conf, **({"agents_observed_max": observed} if DERIVED else {}), "replica_agents_observed_max": observed,
                                "replica_request_limit": limit},
                "retry_policy": "harness-errors-once", "token_source": "gateway" if gateway else "harness"},
        "results": results, "journal": None}
    # YAML: block style, per-task entries in flow style (one line per attempt), as the example file.
    L = ["$schema: %s" % doc_head["$schema"], "measured_on: '%s'" % doc_head["measured_on"], "measured_by: onprem-ai", "suite: coding",
         "model: " + flow(doc_head["model"]), "subject:",
         "  hardware: {gpu: {product: nvidia-rtx-pro-6000-blackwell, count: %d}}" % ngpu,
         "  engine: {image: %s}" % image, "  compose_sha256: %s" % doc_head["subject"]["compose_sha256"], "run:",
         "  settings: " + flow(doc_head["run"]["settings"]), "  concurrency: " + flow(doc_head["run"]["concurrency"]),
         "  retry_policy: harness-errors-once", "  token_source: %s" % doc_head["run"]["token_source"], "results:"]
    for res in results:
        L += ["- benchmark: %s" % res["benchmark"], "  harness: " + flow(res["harness"]), "  dataset: " + flow(res["dataset"])]
        L.append("  grouped_by: %s" % res["grouped_by"])
        if res["settings_deviation"]:
            L.append("  settings_deviation: " + flow(res["settings_deviation"]))
        L += [
              "  tasks_total: %d" % res["tasks_total"], "  attempts_per_task: 1"]
        if DERIVED:
            L += ["  passed: %d" % res["passed"], "  outcomes: " + flow(res["outcomes"]), "  efficiency:"]
            for k in ["input_tokens", "cached_input_tokens", "output_tokens", "reasoning_tokens"]:
                L.append("    %s: %s" % (k, flow(res["efficiency"][k])))
            L += ["    model_calls_per_task: %s" % res["efficiency"]["model_calls_per_task"],
                  "    agent_seconds: " + flow(res["efficiency"]["agent_seconds"]), "    engine_queue_seconds: null"]
        dur = res["duration"] if DERIVED else {k: v for k, v in res["duration"].items() if k != "wall_seconds"}
        L += ["  duration: " + flow(dur), "  tasks:"]
        L += ["  - " + flow(t if DERIVED else {k: v for k, v in t.items() if k != "trial_seconds"}) for t in res["tasks"]]
    L.append("journal: null")
    name = "%s-agentbench-coding.yaml" % first.strftime("%Y-%m-%d-%H%MZ")
    os.makedirs(OUT, exist_ok=True)
    open(os.path.join(OUT, name), "w").write("\n".join(L) + "\n")
    print(short, name, "results", len(results), "concurrency configured", conf, "observed", observed, "comparable", comparable)
