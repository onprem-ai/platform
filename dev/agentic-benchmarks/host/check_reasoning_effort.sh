#!/usr/bin/env bash
# check_reasoning_effort.sh ROUTING_MODEL_ID TEMPERATURE TOP_P PORT: does the model accept a top-level
# reasoning_effort and think with it? Sends one question with reasoning_effort high and one without it through
# the usage proxy on PORT and prints the HTTP status and the length of the reasoning text of each. Prints
# EFFORT=high when the field works, EFFORT=none otherwise. Run in ACB_WORK_DIR.
set -u
M=$1; T=$2; TP=$3; P=$4; K=$(cat "${GATEWAY_KEY_FILE:-gw-key}")
ask() {
  curl -s -m 600 -H "Authorization: Bearer $K" -H 'Content-Type: application/json' -H "X-Session-Id: effort-check" \
    --data "{\"model\":\"$M\",\"max_tokens\":2048,\"temperature\":$T,\"top_p\":$TP$1,\"messages\":[{\"role\":\"user\",\"content\":\"What is 17 * 23? Answer with the number.\"}]}" \
    -w '\n%{http_code}' "http://127.0.0.1:$P/v1/chat/completions"
}
res() {
  python3 -c '
import json, sys
body, code = sys.stdin.read().rsplit("\n", 1)
try:
    m = json.loads(body)["choices"][0]["message"]
except (ValueError, KeyError, IndexError) as e:
    print(code, -1, "unreadable answer (%s): %s" % (e, body[:200]))
    sys.exit(0)
r = m.get("reasoning_content") or m.get("reasoning") or ""
print(code, len(r), (m.get("content") or "").strip()[:40])'
}
a=$(ask ', "reasoning_effort": "high"' | res); b=$(ask '' | res)
echo "top-level reasoning_effort=high: $a"; echo "no reasoning_effort field:      $b"
read -r code len _ <<< "$a"
if [[ "$code" == 200 && "$len" -gt 0 ]]; then echo "EFFORT=high"; else echo "EFFORT=none"; fi
