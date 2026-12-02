"""select_polyglot60.py DATASETS_DIR [BROKEN_FILE]: the task list of swe-bench-polyglot60/1.0.0.

Rule (seed "swe-bench-polyglot60/1.0.0"):
- Python from Harbor's swebench-verified 1.0 (princeton-nlp/SWE-bench_Verified @ c104f840cc67f8b6eec6f759ebc8b2693d585d4a);
  JavaScript, Rust, Go and Java from Harbor's swebench_multilingual 1.0
  (SWE-bench/SWE-bench_Multilingual @ 846e647b9f33c0b51b739d005d13d85493c9af09), by the task's language tag.
- Within each repository the tasks are ordered by sha256(seed + ":" + instance_id).
- 12 per language: round-robin over the language's repositories in alphabetical order, one task per repository per
  round, until 12; a repository with no tasks left is skipped.
- A task listed in BROKEN_FILE (tasks/swe-bench-polyglot60-broken.tsv: instance id, tab, reason; its reference solution did not pass its own tests in this harness: Harbor's oracle
  agent) is skipped, so the next task of the same repository takes its place.
Prints the list (one instance id per line) and, on stderr, the repositories per language.
"""
import collections
import hashlib
import os
import sys
import tomllib

SEED = "swe-bench-polyglot60/1.0.0"
LANGS = ["python", "javascript", "rust", "go", "java"]
root = sys.argv[1]
broken = {line.split("\t")[0].strip() for line in open(sys.argv[2]) if line.strip() and not line.startswith("#")} if len(sys.argv) > 2 else set()


def key(t):
    return hashlib.sha256((SEED + ":" + t).encode()).hexdigest()


def repo(t):
    return t.rsplit("-", 1)[0].replace("__", "/")


pool = collections.defaultdict(lambda: collections.defaultdict(list))  # lang -> repo -> tasks
for t in os.listdir(os.path.join(root, "swebench-verified")):
    pool["python"][repo(t)].append(("swebench-verified", t))
ml = os.path.join(root, "swebench_multilingual")
for t in os.listdir(ml):
    tags = tomllib.load(open(os.path.join(ml, t, "task.toml"), "rb"))["metadata"].get("tags", [])
    for lang in LANGS[1:]:
        if lang in tags:
            pool[lang][repo(t)].append(("swebench_multilingual", t))
out = []
for lang in LANGS:
    repos = {r: sorted((x for x in v if x[1] not in broken), key=lambda x: key(x[1])) for r, v in pool[lang].items()}
    chosen = []
    while len(chosen) < 12 and any(repos.values()):
        for r in sorted(repos):
            if repos[r] and len(chosen) < 12:
                chosen.append((r, repos[r].pop(0)))
    out += [(lang, r, ds, t) for r, (ds, t) in chosen]
    print("%-10s %2d tasks: %s" % (lang, len(chosen), dict(collections.Counter(r for r, _ in chosen))), file=sys.stderr)
for lang, r, ds, t in out:
    print("%s\t%s\t%s\t%s" % (lang, ds, t, r))
