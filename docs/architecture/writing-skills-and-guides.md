# Writing skills and guides

For the people who write the DevOps agent's skills and the user-facing guides (`docs/guides/`, `docs/concepts/`): what goes where, how each is structured, and the words both use. The terminology table at the end is the authority for every text an operator reads. What the agent is and how a run works: [the DevOps agent](devops-agent.md).

The DevOps agent, and any agent connected to the control plane's MCP endpoint, reads in three levels, and takes only the detail a task needs:

1. **The skill list**: every skill's name and one-paragraph description. The DevOps agent always has it; an agent on the MCP endpoint reads it with `agent_skills_read`, operation `list` (`GET /api/v1/agent-skills/list`).
2. **A skill**: short steps for one kind of task, read when a task matches its description (`agent_skills_read`, operation `get`).
3. **The guides and concepts** of the user-facing documentation: the full detail, read only for the step that needs it (`docs_read`, operation `content`).

A fact lives in one place. A skill says what to do and in which order, and points to the document that explains it. It never copies the document.

Documents explain; the control plane's commands answer. A skill or a guide never holds data: no list of metrics, models, inference nodes, settings or ids, no table of values that changes when the system changes. Such a list is out of date as soon as the system changes. Name the command that answers it instead, for example `time_series_read`, operation `list_names`, for the metric names.

## Writing a skill

A skill ships with the control plane, in `planes/control/backend/agent-skills/<name>/SKILL.md`, in the open Agent Skills format:

```markdown
---
name: triage-alert
description: >-
  What the skill does, and when to use it: the words an operator would use
  for this task, so the agent recognizes it.
---

## 1. First step

- What to do, with the control plane command that does it (`alerts_read`, operation `active`).
- Where the detail is: docs:concepts/gpu-alert-reference.md
```

- Write tersely, with high information density: an agent pays for every character. Drop articles and filler, use fragments; perfect English is not needed. Keep a full, short sentence for advice the agent must act on and for what it must not do. The reasons: [agent-first](../proposals/agent-first.md) ("Written for agents: terse and dense").
- Name the tool and the operation, never its arguments, types or values: they drift. The agent looks them up with `describe_operation` before its first call; the text delivered with every skill tells it to.
- `name` is the directory's name: lowercase letters, digits and single hyphens, at most 64 characters.
- `description` says what the skill does and when to use it, in at most 1024 characters. The agent chooses a skill by this text alone.
- The body is numbered steps, the decisions between them, and what to tell the operator at the end. Keep it short: a body longer than 12,000 characters is refused.
- Point to a document as `docs:<group>/<topic>/<file>.md`, for example `docs:guides/authentication/keycloak.md`; a document without a topic is `docs:<group>/<file>.md`. A pointer to a document that does not exist is refused.
- A skill holds only `SKILL.md`. It has no scripts: the agent acts only through the control plane's commands, with the operator's permissions.
- A command that changes something is named as a step the agent asks the operator to confirm first.

The control plane's tests read every skill, so a skill that breaks one of these rules never ships.

## Writing a guide

A guide holds the detail a skill points to. For a failure, use this structure:

1. **Symptoms**: what the operator or the agent sees.
2. **Diagnostic steps**: numbered, with the control plane command for each, and what to look for in its answer.
3. **Key log patterns**: a table of strings to search for and their meaning.
4. **Common root causes**: ranked by likelihood, each with how to confirm it and the fix.

Explain what an answer means, not only what to run. Give the control plane path first. Give a command on the machine itself only as the fallback for an inference node the control plane cannot reach.

A guide tells you what to do when something breaks. It is present guidance, not a record of a past incident.

## Terminology

Skills and guides are read by operators. Use one word per concept, and never leak an
internal component name. An operator has no idea what a lifecycle manager is.

| Write this | Not this |
|---|---|
| inference node | lifecycle manager, host agent, node service |
| control plane | backend, CP, the API |
| the node's connection to the control plane | management stream, gRPC stream |
| GPU, accelerator | compute device |
| download, image pull | transfer |
| downloaded model weights | model weight directory |
| restart the inference node | restart the service, restart the agent |
