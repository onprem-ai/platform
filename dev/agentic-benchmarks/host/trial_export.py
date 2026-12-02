"""trial_export.py JOB_DIR...: one JSON line per trial with everything an agentic benchmark file needs:
start and end, agent and trial seconds, outcome, model calls, input/cached/output/reasoning tokens and the
largest single prompt. Sources, in this order: the ATIF trajectory's per-step usage (terminus-2,
mini-swe-agent), Harbor's agent_result, Aider's own 'Tokens: ... sent, ... received' log lines.
A value no source records is null."""
import glob
import json
import os
import sys
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import collect

def traj(d):
    p = os.path.join(d, "agent", "trajectory.json")
    if not os.path.exists(p):
        return None
    try:
        t = json.load(open(p))
    except ValueError as e:  # a trajectory cut off by a timeout: the trial falls back to the other sources
        print("trial_export.py: %s is not readable JSON: %s" % (p, e), file=sys.stderr)
        return None
    st = [s for s in t.get("steps", []) if (s.get("metrics") or {}).get("prompt_tokens") is not None]
    if not st:
        return {"calls": 0, "in": None, "out": None, "reason": None, "cached": None, "max_prompt": None}
    def ext(s, k):
        m = s["metrics"]
        e = m.get("extra") or {}
        if k == "reason":
            v = (e.get("completion_tokens_details") or {}).get("reasoning_tokens")
            return v if v is not None else (m.get("completion_tokens_details") or {}).get("reasoning_tokens")
        v = m.get("cached_tokens")
        if v is None:
            v = (m.get("prompt_tokens_details") or e.get("prompt_tokens_details") or {}).get("cached_tokens")
        return v
    rz = [ext(s, "reason") for s in st]
    cz = [ext(s, "cached") for s in st]
    return {"calls": len(st), "in": sum(s["metrics"]["prompt_tokens"] for s in st),
            "out": sum(s["metrics"].get("completion_tokens") or 0 for s in st),
            "reason": sum(r for r in rz if r is not None) if any(r is not None for r in rz) else None,
            "cached": sum(c for c in cz if c is not None) if any(c is not None for c in cz) else None,
            "max_prompt": max(s["metrics"]["prompt_tokens"] for s in st)}

for job in sys.argv[1:]:
    for res in sorted(glob.glob(os.path.join(job, "*", "result.json"))):
        d = os.path.dirname(res)
        try:
            r = json.load(open(res))
        except ValueError as e:
            print("trial_export.py: %s is not readable JSON: %s" % (res, e), file=sys.stderr)
            continue
        ae = r.get("agent_execution") or {}
        a0, a1 = collect.ts(ae.get("started_at")), collect.ts(ae.get("finished_at"))
        t0, t1 = collect.ts(r.get("started_at")), collect.ts(r.get("finished_at"))
        ar = r.get("agent_result") or {}
        tj = traj(d)
        calls, ain, aout = collect.aider_usage(d)
        if tj is not None:
            src, calls_, tin, tout, reason, cached, maxp = "trajectory", tj["calls"], tj["in"], tj["out"], tj["reason"], tj["cached"], tj["max_prompt"]
        elif calls is not None:
            src, calls_, tin, tout, reason, cached, maxp = "aider_log", calls, ain, aout, None, None, None
        else:
            src, calls_, tin, tout, reason, cached, maxp = "agent_result", None, ar.get("n_input_tokens"), ar.get("n_output_tokens"), None, None, None
        print(json.dumps({"job": os.path.basename(job.rstrip("/")), "trial": os.path.basename(d), "task": r.get("task_name"),
            "outcome": collect.kind(r, d), "exception_type": (r.get("exception_info") or {}).get("exception_type"),
            "started_at": r.get("started_at"), "finished_at": r.get("finished_at"),
            "agent_seconds": (a1 - a0).total_seconds() if a0 and a1 else None,
            "trial_seconds": (t1 - t0).total_seconds() if t0 and t1 else None,
            "token_detail_source": src, "model_calls": calls_, "input_tokens": tin, "output_tokens": tout,
            "reasoning_tokens": reason, "cached_input_tokens": cached, "max_prompt_tokens": maxp,
            "harness_agent_result_input": ar.get("n_input_tokens"), "harness_agent_result_output": ar.get("n_output_tokens")}))
