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
| [01](runs/01/summary.md) | `2bfac2025` | 7 | 30 | 0 | 133,253 | The baseline. |
| [02](runs/02/summary.md) | `7d4a42b0b` | 7.5 | 32 | 0 | 139,257 | A loopback inference node address is warned about; `describe_operation` answers a one-line shape instead of a 19,000-character schema; no invented 1970 connection time; the guide counts refusals by reason. |
| [03](runs/03/summary.md) | `825c084a0` | 8 | 39 | 2 | 110,983 | `check-state` checks API gateway keys and reads nodes through their overview; `deploy-model` ends with how clients reach the model; the refusals section is listed in the guide's contents. |
| [04](runs/04/summary.md) | `566bbb2e1` | 7 | 35 | 1 | 134,521 | `query_range` takes ISO 8601 times; the installation guide lists the NVIDIA driver and Container Toolkit. This run started right after a deploy, and the agent spent calls on the restart alerts the deploy raised; later runs wait for the alerts to settle. |
| [05](runs/05/summary.md) | `18bed8a97` | 8 | 36 | 1 | 88,487 | The rejections read answers totals unless the grid is asked for (the "endpoint does not answer" task read 842 characters instead of about 30,000). It waited the full 45 minutes, and the restart-loop alert the deploy raised was still open when it started. |

MCP calls, refused calls and characters are the four tasks' sums (`measure.py`); the score is
the one the agent gave in its verdict. Single runs vary by about one point.

Each run names the commit the control plane ran. Those commits were made during the
session with provisional messages and reworded before the branch was pushed, which
changes a commit's hash but not its files: `run.json` keeps the hash as it was run
(`platform_commit_as_run`) beside the reworded commit and the tree hash
(`platform_tree`, the same before and after; `git rev-parse <commit>^{tree}`). The
development stack also carried two local changes that every run shared: updated Alpine
package pins in the control plane's Dockerfiles (issue #106) and the development secrets
made readable by the containers' users (pull request #110).
