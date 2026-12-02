"""collect.py JOB_DIR...: one JSON line per trial of Harbor jobs: task, reward, failure kind, tokens,
wall time, agent steps. Reads only Harbor's own result files and trajectories (no model output is copied).

Failure kinds: pass | wrong_answer | compile_error | timeout | context_exceeded | tool_call_parse | harness_error
"""
import glob
import json
import os
import re
import sys
from datetime import datetime


def ts(s):
    return datetime.fromisoformat(s.replace("Z", "+00:00")) if s else None


def steps(trial_dir):
    for p in glob.glob(os.path.join(trial_dir, "agent", "**", "trajectory.json"), recursive=True) + \
             glob.glob(os.path.join(trial_dir, "agent", "**", "*.traj.json"), recursive=True) + \
             glob.glob(os.path.join(trial_dir, "agent", "**", "*trajectory*.json"), recursive=True):
        try:
            d = json.load(open(p))
        except ValueError as e:  # a trajectory cut off by a timeout: counted from the next file
            print("collect.py: %s is not readable JSON: %s" % (p, e), file=sys.stderr)
            continue
        if isinstance(d, dict):
            for k in ("steps", "messages", "trajectory", "history"):
                if isinstance(d.get(k), list):
                    msgs = d[k]
                    n = sum(1 for m in msgs if not isinstance(m, dict) or m.get("role") in (None, "assistant") or m.get("source") == "agent")
                    return n
        if isinstance(d, list):
            return sum(1 for m in d if isinstance(m, dict) and m.get("role") == "assistant")
    calls, _, _ = aider_usage(trial_dir)
    return calls


def _num(s):
    s = s.replace(",", "")
    m = {"k": 1e3, "m": 1e6}
    return float(s[:-1]) * m[s[-1].lower()] if s[-1].lower() in m else float(s)


def aider_usage(trial_dir):
    """Aider logs '> Tokens: 2.5k sent, 1.2k received.' once per model call in its chat history."""
    h = glob.glob(os.path.join(trial_dir, "agent", "**", "aider.chat.history.md"), recursive=True)
    if not h:
        return None, None, None
    hits = re.findall(r"Tokens: ([\d.,]+[kKmM]?) sent, ([\d.,]+[kKmM]?) received", open(h[0], errors="replace").read())
    if not hits:
        return 0, None, None
    return len(hits), int(sum(_num(a) for a, _ in hits)), int(sum(_num(b) for _, b in hits))


def kind(r, trial_dir=None):
    ex = r.get("exception_info") or {}
    et = (ex.get("exception_type") or "") + " " + (ex.get("exception_message") or "")[:400]
    rew = ((r.get("verifier_result") or {}).get("rewards") or {}).get("reward")
    if rew is not None and float(rew) >= 1.0:
        return "pass"
    if not ex:
        return "wrong_answer"
    if re.search(r"RewardFile|reward file|Verifier", et, re.I):
        # The Aider Polyglot verifier stops at a failed build (set -e) before writing reward 0.
        out = ""
        for f in glob.glob(os.path.join(trial_dir or "", "verifier", "*.txt")):
            out += open(f, errors="replace").read()[-20000:]
        if re.search(r"build failed|compilation failed|error:|Error 1|cannot find symbol|SyntaxError", out):
            return "compile_error"
        return "harness_error"
    if re.search(r"timeout|timed out", et, re.I):
        return "timeout"
    if re.search(r"context.?length|context window|maximum context|too many tokens|ContextWindowExceeded|prompt is too long", et, re.I):
        return "context_exceeded"
    if re.search(r"pars(e|ing) (error|failed)|tool.?call|JSONDecodeError", et, re.I):
        return "tool_call_parse"
    return "harness_error"


def main():
  for job in sys.argv[1:]:
      for res in sorted(glob.glob(os.path.join(job, "*", "result.json"))):
          try:
              r = json.load(open(res))
          except ValueError as e:
              print("collect.py: %s is not readable JSON: %s" % (res, e), file=sys.stderr)
              continue
          ar = dict(r.get("agent_result") or {})
          ex = r.get("exception_info") or {}
          if ar.get("n_input_tokens") is None:
              _, tin, tout = aider_usage(os.path.dirname(res))
              ar["n_input_tokens"], ar["n_output_tokens"] = tin, tout
          a0, a1 = ts((r.get("agent_execution") or {}).get("started_at")), ts((r.get("agent_execution") or {}).get("finished_at"))
          t0, t1 = ts(r.get("started_at")), ts(r.get("finished_at"))
          print(json.dumps({
              "job": os.path.basename(job.rstrip("/")), "task": r.get("task_name"),
              "reward": ((r.get("verifier_result") or {}).get("rewards") or {}).get("reward"),
              "kind": kind(r, os.path.dirname(res)), "exception_type": ex.get("exception_type"),
              "exception": (ex.get("exception_message") or "")[:200] or None,
              "n_input_tokens": ar.get("n_input_tokens"), "n_output_tokens": ar.get("n_output_tokens"),
              "agent_seconds": (a1 - a0).total_seconds() if a0 and a1 else None,
              "trial_seconds": (t1 - t0).total_seconds() if t0 and t1 else None,
              "steps": steps(os.path.dirname(res)),
          }))


if __name__ == "__main__":
    main()
