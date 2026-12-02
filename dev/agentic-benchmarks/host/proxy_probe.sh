#!/usr/bin/env bash
# proxy_probe.sh ROUTING_MODEL_ID PORT: one non-streaming and one streaming request through the usage proxy on
# PORT; exits 0 only when both answered 200 and both were logged with token counts. Run in ACB_WORK_DIR
# (reads gw-key there, or GATEWAY_KEY_FILE).
set -u
M=$1; P=$2; K=$(cat "${GATEWAY_KEY_FILE:-gw-key}"); LOGF=usage-requests-$P.jsonl
before=$(wc -l < "$LOGF" 2>/dev/null || echo 0)
for s in false true; do
  curl -s -m 600 -o /dev/null -w "stream=$s %{http_code}\n" -H "Authorization: Bearer $K" -H "X-Session-Id: probe-$s" \
    -H 'Content-Type: application/json' \
    --data "{\"model\":\"$M\",\"max_tokens\":64,\"stream\":$s,\"messages\":[{\"role\":\"user\",\"content\":\"Say OK.\"}]}" \
    "http://127.0.0.1:$P/v1/chat/completions"
done
tail -n +$((before + 1)) "$LOGF" | python3 -c '
import json, sys
r = [json.loads(line) for line in sys.stdin]
ok = [x for x in r if x["http_status"] == 200 and x["completion_tokens"] is not None]
print(json.dumps(r))
sys.exit(0 if len(ok) >= 2 else 1)'
