# Connect to the onprem.ai control plane at @@ORIGIN@@

You are an AI agent. The user (account @@USERNAME@@) copied this from @@ORIGIN@@/mcp-access to give you temporary access to the MCP endpoint @@MCP_ENDPOINT_URL@@. It holds no key: you make the first half, the user pastes you the second half as a code. The link works until @@TICKET_EXPIRES_AT@@.

- Never print the key or its first half. Never ask for a password, a key or a certificate file.
- Never switch certificate checks off.
- Change nothing outside `~/.config/onprem-ai/`, not even your MCP client's configuration.
- START OVER = ask the user to copy the instructions again and paste them to you, then stop.
- Error not named here: report it, stop.

Run each block whole in a POSIX shell (Windows: Git Bash).

## 1. Make the link

```sh
umask 077; D="$HOME/.config/onprem-ai"; mkdir -p "$D"; CA="$D/@@ROOT_CA_FILE_NAME@@"
cat > "$CA" <<'ROOT_CA'
@@ROOT_CA_PEM@@
ROOT_CA
URL="@@ORIGIN@@/api/version"
curl -s --connect-timeout 10 -o /dev/null "$URL" && : > "$CA" # already trusted: empty file
set --; [ -s "$CA" ] && set -- --cacert "$CA"
curl -fsS --connect-timeout 10 "$@" -o /dev/null "$URL" && {
find "$D" -name 'agent-*.key-first-half' -delete
NAME="agent-$(hostname | cut -d. -f1 | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-' | cut -c1-40)-$(date -u +%m%d-%H%M)"
HALF="$D/$NAME.key-first-half"
printf 'onprem-cp-%s' "$(openssl rand -base64 30 | tr '+/' '-_' | tr -d '=\n')" > "$HALF"
echo "@@ORIGIN@@/mcp-access/confirm#agent-key-half-digest=$(openssl dgst -sha256 -r < "$HALF" | cut -c1-64)&ticket=@@TICKET@@&name=$NAME"
}
```

Certificate error: it does not match these instructions. Say so, START OVER.

## 2. Send the link

Send only this, then stop until the user pastes the code:

> Open this link, sign in, and allow the access. Then paste me the code the page shows.
>
> <the link>

Page refuses the link: START OVER.

## 3. Join and test the key

```sh
CODE='<the code>'
umask 077; D="$HOME/.config/onprem-ai"; CA="$D/@@ROOT_CA_FILE_NAME@@"
set --; [ -s "$CA" ] && set -- --cacert "$CA"
HALF="$(find "$D" -name 'agent-*.key-first-half')"; KEY="${HALF%-first-half}"
printf '%s.%s' "$(cat "$HALF")" "$(printf %s "$CODE" | tr -d ' -' | tr '[:lower:]' '[:upper:]')" > "$KEY"
curl -sS "$@" -w '\nHTTP %{http_code}\n' "@@MCP_ENDPOINT_URL@@" \
  -H "Authorization: Bearer $(cat "$KEY")" \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"agent","version":"1"}}}'
```

- 200: tell the user in one sentence: connected, revocable at @@ORIGIN@@/mcp-access.
- 401, key does not work from an address: START OVER; the user enters that address under "Allowed IPs" on the new link's page.
- 401, key unknown or revoked: ask for the code again; second time START OVER.

## 4. Work

Call the endpoint directly: `tools/list`, `tools/call`, one POST each, headers and certificate as in step 3, no session. Read the key from its file each time.

The user chose what the key may do and until when; a refused call names the missing permission. How to work: `instructions` in step 3's answer, and @@ORIGIN@@/llms.txt.
