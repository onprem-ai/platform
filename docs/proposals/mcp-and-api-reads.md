# MCP and API: one core, shared writes, reads made for their reader

Status: accepted 2026-12-25, with R1 to R7. Q1 is open. Step 1 is built
(`control_plane/agent_reads.py`); every read still starts as shared.

## Why

The platform began as a UI with an API behind it. Then came the rule that everything
the UI does is possible through the API, and later the MCP endpoint, generated from the
API: every command route is an MCP operation, and calling the operation runs the route.

That keeps the two consistent, but their readers need different answers. A page takes a
long answer and filters and draws it. An agent pays for every character, and a long
answer hides the fact it needs. As the platform grows, so do the API's answers, and with
them the agents' costs.

Measured on a development stack with one inference node and one model (2026-12-24,
https://github.com/onprem-ai/platform/issues/192): seven read operations, called without
arguments, answer 86,000 to 200,000 characters. Four of them end at the endpoint's limit
of 200,000 (`_MAXIMUM_RESULT_CHARACTERS`).

We have worked around it with short rows, `jmespath` and shorter defaults.
https://github.com/onprem-ai/platform/pull/168 changed the API's answers to help agents:
each side now pays for the other's needs.

## The rules

- **R1. One core.** MCP, the API and Socket.IO call the same internal functions. Rules,
  validation and facts live there once. Two answers may differ in shape, never in facts.
- **R2. Writes are the same** for MCP and the API: one operation, one permission, one
  audit record. The API also serves the CLI and scripts, not only the UI.
- **R3. A read is shared when one answer suits both readers.** Otherwise the agent gets
  a read of its own. An agent's read answers a question ("why is this model slow?");
  it is not a page's answer with fields removed.
- **R4. Socket.IO serves the frontend only.** The live snapshots leave MCP once agents
  have reads that replace them.
- **R5. No API read enters MCP by itself.** Each read route declares one of four:
  shared with agents, replaced by a named agent read, agents only (R7), or not for agents,
  with the reason. A test fails for a route that declares none.
- **R6. An agent's default answer holds at most 10,000 characters**, held by a test with
  realistically heavy records. More comes on request. 66 read operations answer without
  arguments today; their median is 1,381 characters, so this concerns the outliers.
- **R7. An agent's read is a route marked "agents only".** MCP calls it like every other
  route, so sign-in, permission, input validation, error reports and the audit log apply
  without a second implementation in the MCP endpoint. The route is left out of the
  OpenAPI document, and its answer may change at any time: a script that calls it over
  HTTP relies on nothing we promise.

## What does not change

- An agent can still find out everything the UI shows. What changes is that this holds
  for the facts, no longer for each route.
- `describe_operation`, the skills, `jmespath` and the two tools per area stay.
- The frontend does not use MCP. It would tie pages to answers that we want to reword
  after every run with fresh agents, and the endpoint takes keys, not browser sessions.
- The UI gets small reads too: short rows first, one record when it is opened. That rule
  exists ("a list answers short rows, one record is its own read").

## Rules in CLAUDE.md

Changed together with this proposal:

| Rule before | Now |
|---|---|
| "Every route is an MCP tool" | A read may be shared, or made for agents ("One core, reads made for their reader") |
| "an API route is an MCP operation already" | A write route is one already |
| "Everything the UI shows stays readable over the API and MCP" | Every answer over the API; every fact also over MCP |
| Transport boundaries: Socket.IO is the frontend's transport | Its snapshots are not for MCP (R4) |

## Steps

1. **Declare.** Add the declaration of R5 and its test. Every read starts as "shared", so
   nothing changes for agents. The MCP catalog takes the routes marked "agents only",
   which the public OpenAPI document leaves out (R7).
2. **Replace the largest reads**, one at a time, in the order of issue 192. Each one:
   write operator tasks with checkable facts, build the agent read, run fresh agents on
   `main` and on the change, a small model included, and keep it only if they do at least
   as well with fewer characters.
3. **Retire the live snapshots from MCP.** The skill `check-state` sends agents to four of
   them today (inference nodes, inference services, model artifacts, API gateway traffic).
   Replace these first, change the skill, then remove `live_channels_read`.
4. **Free the API.** Where an API answer was shortened only for agents, decide again what
   the UI and scripts need.

## What it costs

- Some reads exist twice, and somebody designs the agent's version. R1 keeps the facts
  the same; a test compares both answers where they state the same fact.
- An agent that knows today's operation names finds some gone. A call to a replaced read
  is refused with the name of its replacement.

## Open question

- **Q1. Do writes really move to MCP?** It is our impression, not a measurement. The audit
  log records which changes came through MCP, so it can be checked per installation. It
  changes the priority of the steps, not the rules.

## Before it is built

The declaration of R5 and each new read pass the cold-read test. None has run yet.
