#!/usr/bin/env bash
# prepare_datasets.sh [--oracle]: prepares ACB_WORK_DIR/datasets on the harness host.
#  1. Downloads the four Harbor datasets: terminal-bench@2.0, swebench-verified@1.0, aider-polyglot@1.0,
#     swebench_multilingual@1.0 (export layout: datasets/<dataset>/<task>/).
#  2. Builds datasets/swe-polyglot60: one symlink per task of tasks/swe-bench-polyglot60.tsv.
#  3. Pulls the SWE-bench image of every polyglot60 task (pull failures are listed, the script exits 1).
#  4. With --oracle: runs Harbor's oracle agent (the reference solution) on the 60 tasks as jobs/oracle-polyglot60;
#     every task must pass. A task whose reference solution fails here belongs in
#     tasks/swe-bench-polyglot60-broken.tsv, and select_polyglot60.py chooses the list again.
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd); TSV="$HERE/../tasks/swe-bench-polyglot60.tsv"
: "${ACB_WORK_DIR:?set ACB_WORK_DIR}"
cd "$ACB_WORK_DIR"
mkdir -p datasets
for d in terminal-bench@2.0 swebench-verified@1.0 aider-polyglot@1.0 swebench_multilingual@1.0; do
  [[ -d "datasets/${d%@*}" ]] || harbor datasets download "$d" -o datasets
done
mkdir -p datasets/swe-polyglot60
while IFS=$'\t' read -r _ ds task _; do
  ln -sfn "../$ds/$task" "datasets/swe-polyglot60/$task"
done < "$TSV"
failed=0
while IFS=$'\t' read -r _ ds task _; do
  img=$(grep -m1 -i "^FROM" "datasets/$ds/$task/environment/Dockerfile" | cut -d" " -f2)
  if ! docker pull -q "$img" > /dev/null; then echo "pull failed: $img ($task)"; failed=1; fi
done < "$TSV"
if [[ ${1:-} == --oracle ]]; then
  INC=(); while IFS=$'\t' read -r _ _ task _; do INC+=(-i "$task"); done < "$TSV"
  harbor run -p datasets/swe-polyglot60 "${INC[@]}" -a oracle -n 3 --memory limit -o jobs --job-name oracle-polyglot60
fi
exit $failed
