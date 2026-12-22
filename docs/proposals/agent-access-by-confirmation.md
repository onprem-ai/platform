# Agent access by confirmation: a time-limited, address-limited key the agent asks for

Status: proposed, 2026-12-22. Decisions A1 to A4 are made (see "Decided"); B1 to B5
and C1 to C7 are this document's proposals and open to be struck.

## Why

Connecting an agent to the MCP endpoint takes a person through Settings → MCP access
today: create a control plane API key, copy it once, and put it into the agent's
client configuration by hand. The key is a secret that travels through the clipboard
and often through a chat window, it works from every network address, and the
dialog's shortest lifetime is seven days.

The account server already has a better pattern for SSH access to an instance: the
person pastes a text block to their agent, the agent makes its own key pair and
answers with a link, and the signed-in person confirms the link once, for a chosen
time and one network address. No secret is ever copied.

This proposal brings that pattern to the control plane, next to the existing keys,
not in place of them.

## Goals

- A person connects their agent by pasting one text block and confirming one page.
- The secret never leaves the agent's machine. The control plane never learns it.
- Access ends by itself after hours or days, and works only from the confirmed
  network addresses.
- The person can give the agent less than they may do themselves, with one click for
  "read only".
- The audit log shows which user acted, with which key, and that it came through MCP.

## Non-goals

- Replacing control plane API keys. Long-lived keys for scripts stay as they are.
- OAuth for the MCP endpoint. It can be added later as a second door (see
  "Approaches").
- One person confirming access for another account.

## Anti-goals

- A route that takes a request or changes anything without a credential. The
  control plane has no request rate limiting, so this design needs none. (Open,
  fixed text such as `/llms.txt` is not meant.)
- A second kind of credential with its own table, its own check and its own list.

## Approaches

| | Digest link (chosen) | OAuth device flow | OAuth as the MCP standard specifies it |
|---|---|---|---|
| What the person does | Paste a text block, confirm one page | Paste a text block, enter a code | Enter the address; the browser opens |
| Who makes the secret | The agent | The control plane | The control plane |
| Routes open to anyone | None | Start and poll | Metadata, registration, token |
| Agent on another machine | Works | Works | Breaks: the browser must run on the agent's machine |
| Hosted clients that cannot run commands | Does not work | Does not work | Works, if they can reach the control plane |
| Plain addresses and the control plane's own root CA | Works | Works | Untested in MCP clients |
| New data structures | One column | A table of pending requests | Tables for clients, grants and tokens |
| Address limit | Built in | Added by us | Added by us |

**Chosen: the digest link (A1).** It is the smallest change, it has no open route, and
it ends in an ordinary control plane API key row, so the list, revocation, scopes,
expiry and audit that exist today apply unchanged. OAuth can later issue the same
kind of row, so nothing built here is thrown away.

Security in short: against the device flow it is not weaker, and better in two
points (no open route, and the confirmation is bound to a network address). Against
OAuth it is weaker in two points: OAuth returns the token to the machine the browser
runs on, which defeats a link sent by an attacker, and its tokens are short-lived and
renewed. The address limit and the short lifetimes here cover most of that. One point
is weaker than both: the agent makes the secret, and a digest cannot be checked for
randomness (B1).

## How it works

```text
person                         agent                          control plane
  | copy text block  ------------------------------------------>  (Settings → MCP access)
  | paste  ------------------->|
  |                            | make a key, keep it in a file
  |                            | compute its SHA-256 digest
  |<--- link + short code -----|
  | open link, signed in  ------------------------------------->  confirm page
  | compare code, choose addresses, time, scopes, click  ------>  key row from the digest
  |                            | try /mcp every 10 s  --------->  401 ... then 200
  |                            | write the MCP client configuration
```

1. **Copy.** Settings → MCP access gets a button "Copy instructions for my AI agent".
   The text holds the control plane's address, the MCP endpoint, how to trust the
   control plane's root CA, and the commands below. It holds no secret.
2. **The agent makes the key.** It writes `onprem-cp-` and 30 random bytes
   (`openssl rand`) into a file only its user can read, and computes the digest the
   way `control_plane.auth.hash_control_plane_api_key` does
   (`printf %s "$KEY" | sha256sum`).
3. **The agent answers with a link and a code.** The link is
   `https://<address>/mcp-access/confirm?key-digest=<64 hex>&name=<name>`. The code
   is the first eight characters of the digest as `3f9a-c21e`. The link holds only
   the digest; whoever sees it cannot use it.
4. **The person confirms.** The page requires sign-in and survives it. Opening it
   changes nothing. It shows the code to compare, the sentence "Only continue if your
   own AI agent sent you this link.", and three choices:
   - **Works from:** prefilled with the address of the person's own browser. It can
     be edited to another address or a range, more can be added, and the limit can
     be removed (A3). The address is never taken from the link: a link sent by an
     attacker would otherwise open access for the attacker's network.
   - **For:** 1 hour, 8 hours (default), 1 day, 3 days, 7 days (A4).
   - **May do:** everything I may do (default), read only, or chosen permissions.
5. **The control plane stores a key row** from the digest, for the signed-in user.
6. **The agent finds out by itself.** It calls `/mcp` every 10 seconds for 15
   minutes; the answer turns from 401 to 200. Then it writes its MCP client
   configuration with the key from the file. If it gives up, and it does not run on
   the person's machine, it tells the person its own public address to enter.

After the click the page says that access is on, until when, from which addresses,
and that the key is listed and can be revoked under Settings → MCP access. The link
works once: the digest is then taken, and a second click is refused with "This link
has been used already", for every user alike and without naming the key. Nothing
looks a key up by its digest.

## What is stored, and where

Following `extend-before-adding`, every fact goes into a structure that already owns
its concept. No new table.

| Fact | Home | Change |
|---|---|---|
| The credential, its owner, scopes, end time, revocation | `control_plane_api_keys` | None. A row made from a digest already exists as a kind: the provisioned key (`provisioned_control_plane_api_key.py`), with `key_prefix` NULL. |
| A digest is never accepted twice | `control_plane_api_keys.key_digest` is unique, and rows are never deleted | None |
| Which addresses the key works from | `control_plane_api_keys` | New nullable column `allowed_source_ranges TEXT[]`; NULL means any address. Never an empty array (check constraint). |
| Who confirmed, when, from where | The audit record `control-plane-api-key.create` | It gains `client_ip` (today it passes none) and the ranges and lifetime in its parameters. |
| That an action came through MCP | `control_plane_audit_log.trigger_kind`, a closed vocabulary | New value `mcp` beside `api`, `grpc`, `internal`. |

The new column is a column on the table that owns the concept, so it needs no
approval as a new table; it is named here so the approval of this proposal covers it.

## Interfaces

### The create route, extended

`POST /api/v1/control-plane/api-keys/create` gains three optional fields. A separate
"confirm" route would be a second way to create a key; the confirm page calls this
one.

```text
lifetime_hours: integer | null
    How many hours the key works, 1 to 168. Give lifetime_days or lifetime_hours,
    never both.
key_digest: string | null
    Register a key the caller generated itself, by its digest: the lowercase hex
    SHA-256 (64 characters) of the key's UTF-8 bytes. The control plane then
    generates no key and never learns it. Omitted: the control plane generates the
    key.
allowed_source_ranges: list[string] | null
    The network addresses the key works from: each entry one IPv4 or IPv6 address
    or a CIDR range, at most 8. A request with the key from any other address is
    refused. An address is stored as its range (/32, /128). null: the key works
    from any address; a key registered by key_digest then ends within 24 hours.
```

With `key_digest`, a lifetime must be given: the default of 30 days is for keys the
control plane makes.

The response's `control_plane_api_key` is null when the request gave `key_digest`.
`store_secret_value` is refused together with `key_digest`: there is no key to store.

All three fields work on their own. A person can give a normal key an address limit,
or a lifetime in hours, from the existing create dialog.

Because the route is the existing one, the rule "every capability is possible
programmatically" holds: a caller with a key may confirm a digest, under the rules
that exist today (a key never makes a key with more scopes or a longer life than its
own). A key with an address limit adds one rule of the same kind: it never makes a
key with a wider address limit than its own.

### The instructions

`GET /api/v1/control-plane/api-keys/agent-access-instructions` answers the text
block as `text/markdown`, built from the address the request reached the control
plane on, the way the list route builds `mcp_endpoint_url`. It needs the permission
the list route needs, and serves the button on the page. The same text, from the
same template, is a section of the open `/llms.txt` (C3).

### The key list

`GET /api/v1/control-plane/api-keys/list` gains `allowed_source_ranges` per key and
`request_source_address`, the address this request came from, which the confirm page
and the create dialog prefill.

### The check

The address check belongs in the one place that verifies a key
(`control_plane.auth._control_plane_api_key_user`), not in the MCP endpoint: the key
also opens the HTTP API, and a limit that holds on one door only is no limit. The
address it compares is the one `source_address_of()` answers: for an MCP tool call
the agent's own address, not the 127.0.0.1 of the in-process route call. The helper
exists today in `error_reports/request_traces.py`; issue #148 makes it the one way
to read the caller's address, for audit records too.

A request from another address is refused with 401 and a text that names the key and
says it does not work from this address, without naming the allowed ones. The
refusal becomes an audit record, which is new: no 401 is audited today (C6).

### The audit record

Every record of an action taken through the MCP endpoint carries
`trigger_kind = "mcp"`, the acting user, the key, and the agent's address. The
`/audit` page shows it as "<user>, through MCP, with <key name>". The list answer
gains `actor_control_plane_api_key_name`, read from the key row, so a reader does
not have to look the key up.

### Read only

A choice on the scope picker, for the confirm page and the create dialog alike: it
ticks every permission ending in `:read` that the account's roles allow and that is
not privileged (C5), and the person can change the selection afterwards. The key stores the list as it is at that
moment; a read permission a later release adds is not in it. That is acceptable for
a key that lives hours or days.

## Proposals from the security comparison

- **B1. Secret quality.** The text block gives the exact command that makes the key.
  The control plane refuses a digest that is not 64 lowercase hex characters, and a
  digest it has seen before (the unique constraint already does this, for revoked
  keys too).
- **B2. Privileged permissions** are never part of "everything I may do". They are
  ticked one by one, as in the create dialog today.
- **B3. No address limit only for a short time.** A key made from a digest without
  `allowed_source_ranges` is refused when it would work longer than 24 hours.
- **B4. A limit on failed key attempts** on `/mcp` and the API, per source address.
  There is none today, which concerns every key. It is its own piece of work and its
  own issue; this proposal does not depend on it, because a key made by the given
  command cannot be guessed. The limit must allow the agent's one attempt every 10
  seconds.
- **B5. Issue #147 first.** The MCP endpoint must verify the key before it answers
  anything. Until then an agent's waiting loop cannot tell "not confirmed yet" from
  "confirmed" by listing tools.

## Further calls made here

- **C1. Ranges.** An entry is one address or a CIDR range. `0.0.0.0/0` and `::/0`
  are refused with the hint to remove the limit instead, so "no limit" has one
  spelling and B3 cannot be bypassed.
- **C2. The key's name** comes from the link and can be changed on the page. The
  text block proposes `agent-<host name>`. The page shows it in an input field under
  the existing name rule (lowercase letters, digits, hyphens), so a link cannot put
  free text on the page. A taken name is refused with the existing rule's text.
- **C3. `/llms.txt` carries the instructions** as a section, so a person can also
  tell an agent only the control plane's address. An agent without a credential
  cannot call the instructions route, and `/llms.txt` is open already; the text holds
  no secret.
- **C4. A key made from a digest always ends.** Its lifetime is at most 168 hours,
  through `lifetime_hours` or `lifetime_days` alike, and "never expires" is refused.
  A long-lived key is made by the control plane, as today.
- **C5. "Read only" leaves out the privileged read permissions**
  (`control-plane-api-keys:read`, `users:read`, `single-sign-on-settings:read`).
  They are ticked one by one, as B2 says for every privileged permission.
- **C6. The address refusal is a new audit action**
  (`control-plane-api-key.refuse-source-address`), written at most once per key and
  source address per hour, so an agent retrying from a wrong address does not fill
  the log. The marker for "already written" is a Redis key with an expiry: losing it
  costs one more record, never a decision.
- **C7. `trigger_kind = "mcp"` means the `/mcp` and `/mcp/flat` endpoints only.** The
  built-in DevOps agent's tool calls use the same in-process marker but never pass
  the endpoint; their records stay as they are, and showing them apart is not part
  of this proposal.

## Decided

- **A1.** The digest link, not OAuth, for now.
- **A2.** Every user who may create their own keys confirms for themselves. Scopes
  are the same as for control plane API keys, default everything the user may do,
  reducible, with a "read only" choice.
- **A3.** The address limit is on by default, prefilled from the browser, editable
  to an address or a range, and removable.
- **A4.** 1 hour, 8 hours (default), 1 day, 3 days, 7 days.

## Order of work

1. Issue #147 (the MCP endpoint verifies the key) and issue #148 (one way to read
   the caller's address; audit records carry it).
2. The column, the check in the key verifier, and the three fields on the create
   route. Usable from the API and the existing create dialog.
3. `trigger_kind = "mcp"` and the audit page.
4. The "read only" choice on the scope picker.
5. The instructions route, the text block and the confirm page.
6. The guide `scripts-and-agents.md` and `/llms.txt`.

## Left to the builder

- The exact wording of the text block, tested with a real agent on macOS, Linux and
  Git Bash on Windows, against a control plane with its own root CA.
- How the confirm page keeps the link across sign-in.
- The migration number and the SQLite variant of the array column, as `scopes` does
  it.

## The cold reads

Four excerpts, each read by a fresh agent with no access to the repository
(2026-12-22).

| Excerpt | Reading | Verdict |
|---|---|---|
| The create route with `lifetime_hours`, `key_digest`, `allowed_source_ranges` | Right: creates a key; with a digest the server never sees the key and answers none. | Passes with gaps |
| `CREATE TABLE control_plane_api_keys` with `allowed_source_ranges TEXT[]` and its check constraint | Right: a list of ranges checked against the caller's address on each request; NULL is no limit; an empty array is refused on purpose. | Passes with gaps |
| The audit record with `trigger_kind` `api`, `mcp`, `grpc`, `internal` | Right: an agent's tool call is `mcp` with the key owner as the user and the key set; `api` does not include it; `client_ip` is the agent's machine. | Passes with gaps |
| The instructions route and the confirm page | Right: the route only reads; opening the page writes nothing; the click creates a key for the signed-in user from the digest; the link alone lets nobody in. | Passes with gaps |

Gaps and how each is closed:

- *Does the 24 hour rule for a key without an address limit also apply to
  `lifetime_days`, and what if no lifetime is given?* The rule is now stated on the
  key's end, not on one field, and a lifetime is required with `key_digest`.
- *Is a self-made key checked for strength?* It cannot be; B1 names what is done
  instead.
- *Which address is compared behind a proxy; are bare addresses accepted; does
  `0.0.0.0/0` mean the same as NULL?* "The check" names the address, the field
  description says an address is stored as its range, and C1 refuses the catch-all.
- *Where do I see the key and revoke it early; does the link work twice; is the
  name free text from the link?* The page's text after the click and C2 answer
  these.
- *`api` reads as "programmatic" but includes browser sessions.* That is the
  existing vocabulary and not changed here; the record's key field tells a script
  from a browser. Worth its own look when the audit page is touched (step 3).
