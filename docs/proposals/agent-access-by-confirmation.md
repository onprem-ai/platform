# Agent access by confirmation: a time-limited, address-limited key the agent asks for

Status: accepted 2026-12-22, with B1 to B8 and C1 to C8. Built.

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
- No key is ever copied as a whole. The agent makes one half and keeps it; the
  control plane makes the other half and shows it once, after the person confirmed.
- A person who is tricked into confirming a request they did not start gives the
  attacker nothing that works.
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
  control plane limits failed keys only, no other request, so this design needs no more. (Open,
  fixed text such as `/llms.txt` is not meant.)
- A second kind of credential with its own table, its own check and its own list.

## Approaches

| | Digest link (chosen) | OAuth device flow | OAuth as the MCP standard specifies it |
|---|---|---|---|
| What the person does | Paste a text block, confirm one page, paste a short code back | Paste a text block, enter a code | Enter the address; the browser opens |
| Who makes the secret | The agent and the control plane, one half each | The control plane | The control plane |
| A person confirms an attacker's request | The attacker's half does not work alone | The attacker has access | Defeated, unless the person consents to an attacker's client |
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

Security in short: against the device flow it is stronger. Both have a person carry a
short code, but in the device flow the code comes from whoever started the request,
so also from an attacker, and the person types it into the page. Here the code comes
from the control plane after sign-in and goes to the person's own agent (B7).
Against OAuth it stays weaker in one point: OAuth's tokens are short-lived and
renewed. The address limit and the short lifetimes cover most of that.

## How it works

```text
person                         agent                          control plane
  | copy text block  <-----------------------------------------  ticket: this user, 15 min
  | paste  ------------------->|
  |                            | make the first half, keep it in a file
  |                            | compute its SHA-256 digest
  |<--- link ------------------|
  | open link, signed in  ------------------------------------->  confirm page checks the ticket
  | choose addresses, time, scopes, click  -------------------->  key row; second half shown once
  |<------------------------------------------------------------  "K7QF-2MXD-9P"
  | paste the code  ---------->|
  |                            | first half + "." + code  ----->  /mcp answers
  |                            | call /mcp directly with the key
```

1. **Copy.** Settings → MCP access gets a button "Copy instructions for my AI agent".
   The text holds the control plane's address, the MCP endpoint, the control plane's
   root certificate (C8), the commands below, and a ticket (B6): a signed value
   that names the user and the time, valid for 15 minutes. The ticket alone opens
   nothing.
2. **The agent makes the first half.** It writes `onprem-cp-` and 30 random bytes
   (`openssl rand`) into a file only its user can read, and computes the digest the
   way `control_plane.auth.hash_control_plane_api_key` does
   (`printf %s "$HALF" | sha256sum`).
3. **The agent answers with a link:**
   `https://<address>/mcp-access/confirm#agent-key-half-digest=<64 hex>&ticket=<ticket>&name=<name>`.
   The values are in the fragment, after `#`, which a browser never sends: the edge
   proxy's access log does not see them, as with a recovery sign-in link. Whoever
   sees the link cannot use it.
4. **The person confirms.** The page requires sign-in and survives it. Opening it
   changes nothing. A link whose ticket is another user's, older than 15 minutes or
   missing is refused, with the next step: copy the instructions again. The page
   shows the sentence "Only continue if your own AI agent sent you this link." and
   four fields:
   - **Access name:** from the link, under the existing name rule.
   - **Allowed IPs:** prefilled with the address of the person's own browser. It can
     be edited to another address or a range, more can be added, and the limit can
     be removed (A3). The address is never taken from the link. Changing it away
     from the person's own address, or removing the limit, asks for the existing
     confirmation of identity (B8).
   - **Expires in:** 1 hour, 8 hours (default), 1 day, 3 days, 7 days (A4).
   - **Permission scope:** same scope as the person (default, privileged
     permissions included: the person approves their own agent, by the human's
     decision of 2026-12-22), the same without privileged permissions, read only,
     or a custom scope. The permission lists are one step
     away, behind "Show permissions".

   The page shows no password field at first. When the control plane refuses and
   asks for the password (B8), the page draws the field with the refusal's sentence.
5. **The control plane makes the second half** and stores the key row for the
   signed-in user. The page shows the second half once, as a short code, with the
   words: "Give this code to your AI agent; it cannot connect without it. Never give
   it to anyone else, and never enter it on a web page." It also says until when
   the access works, from which addresses, and that it is listed and can be revoked
   under Settings → MCP access.
6. **The person pastes the code to the agent.** The agent joins its half and the
   code with a dot, calls `/mcp` once to check, and from then on calls it
   directly, without an MCP client. If the call is refused because of the address, and the agent does
   not run on the person's machine, it tells the person its own public address.

A lost code cannot be shown again: the person revokes the key and the agent starts
over with a new first half. The link works once: a second click is refused with "This link has been used
already", for every user alike and without naming the key. Nothing looks a key up
by a digest.

### The two halves

```text
first half    made by the agent:   onprem-cp-<30 random bytes>
second half   made by the control plane:
              the first 8 characters (base32) of
              HMAC-SHA-256(control plane signing secret, digest of the first half)
the key       <first half>.<second half>
stored        key_digest = SHA-256(<digest of the first half>.<second half>)
```

- The control plane stores neither half and no marker: a bearer value with a dot is
  split at the dot (neither half can contain one), the first half is digested, and the row is found by the digest of both.
  The existing unique constraint on `key_digest` makes a second confirmation of the
  same link fail.
- The second half is not stored and still cannot be predicted: it needs the control
  plane's signing secret. It is worth exactly as long as the key row: after the end
  time or a revocation it opens nothing.
- 8 base32 characters are 40 bits, shown like a device code in two groups of four.
  Guessing them takes requests to the control
  plane with the first half in hand, from an allowed address, before the key ends.
- A weak first half (an agent that ignored the given command) no longer makes a
  weak key: the control plane's half is always full strength.

## What is stored, and where

Following `extend-before-adding`, every fact goes into a structure that already owns
its concept. No new table.

| Fact | Home | Change |
|---|---|---|
| The credential, its owner, scopes, end time, revocation | `control_plane_api_keys` | None. A row whose key the control plane never saw already exists as a kind: the provisioned key (`provisioned_control_plane_api_key.py`), with `key_prefix` NULL. |
| A link is never confirmed twice | `control_plane_api_keys.key_digest` is unique, and rows are never deleted; the same link always gives the same digest | None |
| The ticket and the second half | Nowhere: both are computed from the control plane's signing secret and checked by computing them again | None |
| Which addresses the key works from | `control_plane_api_keys` | New nullable column `allowed_source_ranges TEXT[]`; NULL means any address. Never an empty array (check constraint). |
| Who confirmed, when, from where | The audit record `control-plane-api-key.create` | It gains `client_ip` (today it passes none) and the ranges and lifetime in its parameters. |
| That an action came through MCP | `control_plane_audit_log.trigger_kind`, a closed vocabulary | New value `mcp` beside `api`, `grpc`, `internal`. |

The new column is a column on the table that owns the concept, so it needs no
approval as a new table; it is named here so the approval of this proposal covers it.

## Interfaces

### The create route, extended

`POST /api/v1/control-plane/api-keys/create` gains four optional fields. A separate
"confirm" route would be a second way to create a key; the confirm page calls this
one.

```text
lifetime_hours: integer | null
    How many hours the key works, 1 to 168. Give lifetime_days or lifetime_hours,
    never both.
allowed_source_ranges: list[string] | null
    The network addresses the key works from: each entry one IPv4 or IPv6 address
    or a CIDR range, at most 8. A request with the key from any other address is
    refused. An address is stored as its range (/32, /128). null: the key works
    from any address.
agent_key_half_digest: string | null
    Make a two-part key whose first half the caller generated itself: the lowercase
    hex SHA-256 (64 characters) of that half's UTF-8 bytes. The control plane never
    learns that half; it answers the second half, and only both halves together,
    joined as "<first half>.<second half>", are the key. Needs agent_access_ticket.
    A lifetime must be given; one that ends later than 168 hours, or later than 24
    hours when allowed_source_ranges is null, is refused. Omitted: the control plane generates the whole
    key.
agent_access_ticket: string | null
    The ticket from the agent access instructions the same user fetched in the last
    15 minutes. Refused when it is another user's or older. One ticket serves
    every request made within its 15 minutes.
```

The response gains `key_second_half`, shown this one time, beside the existing `key`,
which is null for a two-part key. `store_secret_value` is refused
together with `agent_key_half_digest`: the control plane never has the whole key.

`lifetime_hours` and `allowed_source_ranges` work on their own. A person can give a
normal key an address limit from the existing create dialog, and a lifetime in hours
through the API.

Because the route is the existing one, the rule "every capability is possible
programmatically" holds: a caller with a key may make a two-part key, under the
rules that exist today (a key never makes a key with more scopes or a longer life
than its own). A key with an address limit adds one rule of the same kind: it never
makes a key with a wider address limit than its own. The confirmation of identity
(B8) is asked of a browser session; a caller with a key is bound by that last rule
instead.

### The instructions

`GET /api/v1/control-plane/api-keys/agent-access-instructions` answers the text
block as `text/markdown`, built from the address the request reached the control
plane on, the way the list route builds `mcp_endpoint_url`, with a fresh ticket for
the calling user. It needs the permission the list route needs. Calling it changes
nothing and stores nothing.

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
refusal is a rejected credential like an expired key (C6).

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

- **B1. Secret quality.** The text block gives the exact command that makes the
  first half, and the control plane refuses a digest that is not 64 lowercase hex
  characters. A poorly made first half is covered by the second half (B7).
- **B2. Privileged permissions** are never part of "everything I may do". They are
  ticked one by one, as in the create dialog today.
- **B3. No address limit only for a short time.** A two-part key without
  `allowed_source_ranges` is refused when it would work longer than 24 hours.
- **B4. A limit on failed keys** on `/mcp`, the API and git, per source address
  (`docs/architecture/authentication.md`, "Limit on failed keys"). With it, the second
  half of a key holds even when the first half leaks from the agent's machine.
- **B5. Issue #147 first.** The MCP endpoint must verify the key before it answers
  anything. Until then the agent's check after it got the code proves nothing: the
  endpoint lists its tools for any bearer value.

## Further calls made here

- **C1. Ranges.** An entry is one address or a CIDR range. `0.0.0.0/0` and `::/0`
  are refused with the hint to remove the limit instead, so "no limit" has one
  spelling and B3 cannot be bypassed.
- **C2. The key's name** comes from the link and can be changed on the page. The
  text block proposes `agent-<host name>`. The page shows it in an input field under
  the existing name rule (lowercase letters, digits, hyphens), so a link cannot put
  free text on the page. A taken name is refused with the existing rule's text.
- **C3. `/llms.txt` does not carry the instructions.** They hold a ticket bound to
  a user, so an agent that knows only the address cannot have them. `/llms.txt` says
  one sentence: ask your person to copy the instructions under Settings → MCP access.
- **C4. A two-part key always ends.** Its lifetime is at most 168 hours,
  through `lifetime_hours` or `lifetime_days` alike, and "never expires" is refused.
  A long-lived key is made by the control plane, as today.
- **C5. "Read only" leaves out the privileged read permissions**
  (`control-plane-api-keys:read`, `users:read`, `single-sign-on-settings:read`).
  They are ticked one by one, as B2 says for every privileged permission.
- **C6. The address refusal is a rejected credential.** The error trace policy
  already writes the audit record `request.refused` for a key that does not verify,
  and the alert rules for rejected credentials already count repeats. The address
  refusal takes that path; the record names the key and the source address. No new
  audit action.
- **C7. `trigger_kind = "mcp"` means the `/mcp` and `/mcp/flat` endpoints only.** The
  built-in DevOps agent's tool calls set the same in-process marker but never pass
  the endpoint, so the marker says which of the two it is; the DevOps agent's records
  stay as they are.
- **C8. The instructions carry the root certificate, and the agent changes nothing
  outside its own folder.** The live test showed that asking the person for the root
  CA file costs more than pasting a key. The root certificate is public, and the
  person copies the instructions from their signed-in page, so the text hands it
  over; the agent keeps it in `~/.config/onprem-ai/` and uses it only when the
  machine's own trusted certificates do not accept the control plane's. The agent
  never changes a certificate store, a certificate bundle, an environment variable or
  another program's setting. It calls the MCP endpoint directly and adds it to no MCP
  client, whatever certificate the control plane uses: the access is temporary, a
  client often needs a restart to read a new key, and with the control plane's own
  certificate authority it would need a trust setting of the machine changed.

## Decided

- **A1.** The digest link, not OAuth, for now.
- **A2.** Every user who may create their own keys confirms for themselves. Scopes
  are the same as for control plane API keys, default everything the user may do,
  reducible, with a "read only" choice.
- **A3.** The address limit is on by default, prefilled from the browser, editable
  to an address or a range, and removable.
- **A4.** 1 hour, 8 hours (default), 1 day, 3 days, 7 days.
- **B6. A ticket in the instructions,** bound to the user who copied them and to 15
  minutes. A link without a valid one is refused. An attacker who has no ticket of
  this user cannot even bring them to a confirm page that works.
- **B7. The second half comes from the control plane, after the confirmation,** and
  the person gives it to their own agent. It replaces a code the agent shows and the
  person compares or types: such a code is made by whoever started the request, so
  an attacker supplies it with the link. A person who confirms an attacker's link
  gives the attacker nothing; the attacker would need a second deception to obtain
  the code.
- **B8. Changing the address away from the person's own, or removing the limit,**
  asks for the existing confirmation of identity
  (`control_plane.auth.confirm_administrator_identity`: the password, or for a single
  sign-on account a sign-in within the last 10 minutes).

What an attack now needs, all of it: the instructions of this user within 15
minutes, the user's confirmation, the code from the user's page, and a place in the
user's network.

## Order of work

1. Issue #147 (the MCP endpoint verifies the key) and issue #148 (one way to read
   the caller's address; audit records carry it).
2. The column, the check in the key verifier, and `lifetime_hours` and
   `allowed_source_ranges` on the create route. Usable from the API and the existing create dialog.
3. `trigger_kind = "mcp"` and the audit page.
4. The "read only" choice on the scope picker.
5. The ticket, the two-part key, the instructions route, the text block and the
   confirm page.
6. The guide `docs/guides/automation/apis-and-cli.md` and `/llms.txt`.

## Left to the builder

- The exact wording of the text block, tested with a real agent on macOS, Linux and
  Git Bash on Windows, against a control plane with its own root CA.
- How the confirm page keeps the link across sign-in.
- Which of the control plane's existing signing secrets the ticket and the second
  half use, each with its own purpose label so one can never stand in for the other.
- A name for `confirm_administrator_identity` that fits its second use.
- The migration number and the SQLite variant of the array column, as `scopes` does
  it.

## The cold reads

Six excerpts, each read by a fresh agent with no access to the repository
(2026-12-22). The create route and the confirm page were read twice: once in their
first shape, and again, by new readers, after the ticket and the two-part key
changed them. The table shows the readings of the shapes proposed here.

| Excerpt | Reading | Verdict |
|---|---|---|
| The create route with `lifetime_hours`, `allowed_source_ranges`, `agent_key_half_digest`, `agent_access_ticket` and the answer's second half | Right: with the digest the caller keeps the first half, the server answers the second, and neither the first half alone nor the response alone opens anything. | Passes with gaps |
| `CREATE TABLE control_plane_api_keys` with `allowed_source_ranges TEXT[]` and its check constraint | Right: a list of ranges checked against the caller's address on each request; NULL is no limit; an empty array is refused on purpose. | Passes with gaps |
| The audit record with `trigger_kind` `api`, `mcp`, `grpc`, `internal` | Right: an agent's tool call is `mcp` with the key owner as the user and the key set; `api` does not include it; `client_ip` is the agent's machine. | Passes with gaps |
| The instructions route, the confirm page and its text after the click | Right: the route grants nothing; opening the page writes nothing; the click creates a key for the signed-in user. Asked what an attacker has after a user confirmed the attacker's link: only their own half; they still need the code only the user sees, and the user's address. | Passes with gaps |

The names the code uses were read once more when the build was done (2026-12-22): the
route `api-keys/agent-access-instructions/get` with `instructions_markdown` and
`agent_access_ticket_expires_at`, and the create answer's `key` and `key_second_half`.
Reading right: the route creates no key, and the second half alone opens nothing and
goes to whoever holds the first half. Verdict: passes with gaps; the reader asked
whether the ticket is stored and whether a new call ends an earlier ticket, and the
field's description now says.

Gaps and how each is closed:

- *Is a lifetime required for a two-part key, and is one beyond the bound refused or
  shortened?* The field now says: required, and refused.
- *Is the ticket single use?* No, and the field says so; a link is.
- *Can a dot appear inside a half?* No; "The two halves" says so.
- *A weak first half could be guessed by someone who holds the second half.* B1
  gives the command; B4 limits guessing against the control plane.
- *The ticket sits in a link, so in the browser's history.* It opens nothing alone
  and ends after 15 minutes, and it is in the fragment, so no server logs it.
- *What if the code is lost?* "How it works" says: revoke and start over.
- *Which address is compared behind a proxy; are bare addresses accepted; does
  `0.0.0.0/0` mean the same as NULL?* "The check" names the address, the field
  description says an address is stored as its range, and C1 refuses the catch-all.
- *Is the name free text from the link? Is "Allowed IPs" editable?* C2, and the page
  shows both as input fields; the end time is shown with its time zone.
- *`api` reads as "programmatic" but includes browser sessions.* That is the
  existing vocabulary and not changed here; the record's key field tells a script
  from a browser. Worth its own look when the audit page is touched (step 3).
