# Connect to the onprem.ai control plane at @@ORIGIN@@

You are an AI agent. The person you work for copied these instructions from the control plane's page Settings > MCP access, to connect you to its MCP endpoint. Do the steps in order. Where a step says "stop", send the message it names and wait for the person's answer before you go on.

- Control plane: @@ORIGIN@@
- MCP endpoint: @@MCP_ENDPOINT_URL@@
- Copied by the account: @@USERNAME@@
- The ticket in step 2 is valid until @@TICKET_EXPIRES_AT@@, @@TICKET_MINUTES@@ minutes after the instructions were copied. After that time, ask the person to copy the instructions again under Settings > MCP access (@@ORIGIN@@/mcp-access).

These instructions hold no key. The key has two halves. You make the first half in step 2 and keep it on this machine. The control plane makes the second half and shows it to the person as a short code, after they allowed the access.

Rules for every step:

- Never ask the person for a password.
- Never ask the person to create a key or to paste a whole key.
- Never print the first half or the key in a message.
- Never switch certificate checks off (`curl -k`, `--insecure`).
- Never change anything on this machine outside the folder `~/.config/onprem-ai/`: no certificate store, no certificate bundle, no environment variable, no shell profile, no setting of another program. The one exception is the server entry of your own MCP client in step 5.

The commands need a POSIX shell with `openssl` and `curl`: macOS, Linux, or Git Bash on Windows (PowerShell and cmd do not work). Run each block as one command, in one shell.

## Step 1: check the connection and the certificate

The block below holds the root certificate of this control plane's own certificate authority. It is public, and it came to you with these instructions from the person's signed-in page, so you can trust it for this control plane. Never ask the person for a certificate file.

```sh
umask 077
mkdir -p "$HOME/.config/onprem-ai"
CA="$HOME/.config/onprem-ai/@@ROOT_CA_FILE_NAME@@"
cat > "$CA" <<'ROOT_CA'
@@ROOT_CA_PEM@@
ROOT_CA
curl -sS -o /dev/null @@ORIGIN@@/api/version 2>/dev/null && rm -f "$CA"
set --; [ -f "$CA" ] && set -- --cacert "$CA"
curl -sS "$@" -o /dev/null -w 'HTTP %{http_code}\n' @@ORIGIN@@/api/version
```

The block first tries the certificates this machine trusts already. Only when they do not accept the control plane's certificate does it keep the root certificate file, and every later block then uses that file by itself. No block switches the certificate check off.

- `HTTP 200`: go to step 2.
- A certificate error: the control plane's certificate is not signed by the root certificate above. It was replaced after the instructions were copied, or the address reaches another server. Tell the person that, ask them to copy the instructions again under Settings > MCP access, then stop.
- Any other error (no connection, a timeout, another status): tell the person the error and that this machine cannot reach @@ORIGIN@@, then stop.

## Step 2: make the first half and the link

Always make a new first half: each one works for one link only. Never reuse a file from an earlier attempt.

```sh
umask 077
mkdir -p "$HOME/.config/onprem-ai"
rm -f "$HOME/.config/onprem-ai/"agent-*.key-first-half
NAME="agent-$(hostname | cut -d. -f1 | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9-' | cut -c1-40)-$(date -u +%m%d-%H%M)"
HALF_FILE="$HOME/.config/onprem-ai/$NAME.key-first-half"
printf 'onprem-cp-%s' "$(openssl rand -base64 30 | tr '+/' '-_' | tr -d '=\n')" > "$HALF_FILE"
DIGEST="$(printf %s "$(cat "$HALF_FILE")" | openssl dgst -sha256 -r | cut -c1-64)"
printf '%s\n' "@@ORIGIN@@/mcp-access/confirm#agent-key-half-digest=$DIGEST&ticket=@@TICKET@@&name=$NAME"
```

The block prints one link and nothing else. The file `~/.config/onprem-ai/<name>.key-first-half` holds the first half, readable only by your user. The link holds only the SHA-256 digest of the first half, the ticket and a name for the key (`agent-`, this machine's short host name, and the date and time in UTC, so a second access from this machine gets a name of its own); it opens nothing on its own.

## Step 3: give the person the link

Send the person exactly this one message, with the link the block printed, then stop:

> Open this link, sign in, and allow the access. Then paste me the code the page shows.
>
> <the link>

Do nothing else until the person pastes the code. If the person says the page refused the link, ask them to copy the instructions again under Settings > MCP access, and start again with the new instructions.

## Step 4: join the two halves and test the key

The code is 8 letters and digits, shown in two groups of four with a hyphen (for example `H7M6-AOMI`). Put it between the quotes in the third line, as the person pasted it. The block finds the name from the first half's file.

```sh
umask 077
NAME="$(basename "$(ls "$HOME/.config/onprem-ai/"agent-*.key-first-half)" .key-first-half)"
CODE="$(printf %s '<the code>' | tr -d ' -' | tr '[:lower:]' '[:upper:]')"
KEY_FILE="$HOME/.config/onprem-ai/$NAME.key"
printf '%s.%s' "$(cat "$HOME/.config/onprem-ai/$NAME.key-first-half")" "$CODE" > "$KEY_FILE"
CA="$HOME/.config/onprem-ai/@@ROOT_CA_FILE_NAME@@"; set --; [ -f "$CA" ] && set -- --cacert "$CA"
curl -sS "$@" -w '\nHTTP %{http_code}\n' -X POST @@MCP_ENDPOINT_URL@@ \
  -H "Authorization: Bearer $(cat "$KEY_FILE")" \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"agent-access-test","version":"1"}}}'
```

The key is `<first half>.<code>`, in the file `~/.config/onprem-ai/<name>.key`, readable only by your user.

- `HTTP 200`: you are connected. Go to step 5.
- `HTTP 401`: read the reason in `detail`.
  - It says the key does not work from an address: the control plane sees your requests coming from that address, and the access was allowed for another one. This happens when you do not run on the person's own machine. Send the person this one message, with the address the reason names, then stop:

    > The control plane sees my requests coming from <address>, and the access you allowed works from another address. Please copy the instructions again under Settings > MCP access and give them to me. On the page the new link opens, enter <address> under "Works from". You can revoke the key that did not work on the same page.

  - It says the key is unknown or revoked: the code does not belong to this first half. Ask the person to paste the code again. If it fails again, ask them to copy the instructions again, and start again with the new instructions.
  - Any other reason: tell the person the reason, then stop.
- Any other result: tell the person the error, then stop.

## Step 5: use the key and clean up

Look whether the file `~/.config/onprem-ai/@@ROOT_CA_FILE_NAME@@` still exists after step 1.

**It does not exist** (this machine trusts the control plane's certificate already): add the endpoint to your MCP client as a server, with the key as a bearer token. Write the key from the key file into the client's configuration yourself; never show it in a message.

```json
{
  "mcpServers": {
    "onprem-ai": {
      "type": "http",
      "url": "@@MCP_ENDPOINT_URL@@",
      "headers": { "Authorization": "Bearer <the content of the key file>" }
    }
  }
}
```

**It exists** (the control plane uses its own certificate authority), or you have no MCP client: do not add the endpoint to an MCP client. The client would refuse the certificate unless a certificate setting of this machine is changed, and you never change one. Call the endpoint with `curl` instead, as in step 4, with the same `CA` line. The MCP methods `tools/list` and `tools/call` work that way, each as one request with the key, and need no session.

Then delete the first half; the key file holds the whole key:

```sh
rm -f "$HOME/.config/onprem-ai/"agent-*.key-first-half
```

Tell the person in one or two plain sentences that you are connected, and that the access is listed under Settings > MCP access (@@ORIGIN@@/mcp-access), where they can revoke it at any time. Say nothing about certificates, files or the halves of the key, unless a step failed or the person asks.

For you to know: the person chose on the page what the key may do and when the access ends. It can be less than they may do themselves (for example reading only): a call the key may not make is refused with the permission it lacks, and only a new access changes that.

When you are connected, the MCP endpoint's own instructions and @@ORIGIN@@/llms.txt say how to work with the control plane.
