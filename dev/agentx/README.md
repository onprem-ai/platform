# Agent experience runs

A frontier model, working as an operator's agent through the control plane's MCP endpoint
and nothing else, does four operator tasks and then judges the endpoint in its own words.
Every run is published here whole: the command, the tasks, the question, every request
and answer, the measurements and the verdict, the critical ones included. A run is never
replaced or left out. The goal and the rules are issue
[#112](https://github.com/onprem-ai/platform/issues/112).

This is one model's verdict under this protocol. It is not an endorsement by the model's
vendor.

## The protocol

- **The agent.** `claude-opus-5-5`, run by Claude Code 2.1.346 (`run.sh` refuses another
  version) as an ordinary MCP client, in an empty folder, under an operating system user
  whose Claude Code was installed fresh for this: no plugins, hooks, memory, CLAUDE.md or
  skills of its own. `--setting-sources ""`, `--strict-mcp-config` and `--tools ""` leave
  it the endpoint's tools only: no shell, no files, no web. The first event of each
  transcript (`"subtype":"init"`) lists what it had: `tools` holds only
  `mcp__platform__*`, `mcp_servers` only `platform`, `skills` and `slash_commands` are
  empty.
- **The platform.** The development stack (`./dev/run-dev.sh`) at the commit the run
  names, on a cloud VM with 4 vCPUs, 8 GB RAM and no GPU: one inference node, no model
  deployed. The run starts once no alert other than the expected Watchdog is firing or
  pending (at most 45 minutes after a deploy), so that the deploy's own restart is not
  what the agent investigates.
- **The tasks.** `tasks/*.md`, in order, in one session, as an operator would ask them.
  None names a tool, an operation or a skill. Nobody answers the agent's questions: a
  change it proposes stays a proposal.
- **The verdict.** `verdict.md`, asked once after the last task in the same session. It
  asks for a score, what helped, what cost or misled, and whether the agent would
  recommend the endpoint. It never asks for praise.
- **The measurements.** `measure.py` reads them from the transcripts, not from the agent:
  MCP calls, calls the endpoint refused, characters it answered, the change operations
  called with their arguments, tokens, time.

The tasks and the question change only in a reviewed commit, and a change starts a new
series. Improvements go into the endpoint (its texts, answers, skills and operations),
never into the tasks or the question.

## Repeating a run

On a machine with the development stack running, as a user of its own:

```sh
curl -fsSL https://claude.ai/install.sh | bash -s 2.1.346   # then log in once: claude
dev/agentx/run.sh \
  --api-key-file <a file holding a control plane API key> \
  --ca-file <the control plane's root certificate> \
  --platform-commit "$(git rev-parse --short HEAD)" \
  --out <a new folder>
```

The development stack writes its API key to `.dev-runtime/tmp/control-plane-api-key` and
its root certificate to `.dev-runtime/tmp/control-plane-root.pem`; copy both to the
user's own files. The key reaches the agent's MCP client through the environment, so
`mcp-config.json` in the run's folder holds no secret.

## The runs

Each folder holds `summary.md` (the measurements, every answer and the verdict),
`measurements.json`, `run.json`, `initialize.json` (the endpoint's own answer to
`initialize`), the tasks and the question as asked, and the transcripts
(`*.jsonl.gz`, Claude Code's stream-json).

| Run | Platform commit | Score | MCP calls | Refused | Characters answered | What changed before it |
|---|---|---|---|---|---|---|
