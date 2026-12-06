# Writing skills and guides

For the people who write the DevOps agent's skills and the user-facing guides (`docs/guides/`, `docs/concepts/`): what goes where, how each is structured, and the words both use. The terminology table at the end is the authority for every text an operator reads. What the agent is and how a run works: [the DevOps agent](devops-agent.md).

The DevOps agent, and any agent connected to the control plane's MCP endpoint, reads in three levels, and takes only the detail a task needs:

1. **The skill list**: every skill's name and one-paragraph description. The DevOps agent always has it; an agent on the MCP endpoint reads it with `agent_skills_read`, operation `list` (`GET /api/v1/agent-skills/list`).
2. **A skill**: short steps for one kind of task, read when a task matches its description (`agent_skills_read`, operation `get`).
3. **The guides and concepts** of the user-facing documentation: the full detail, read only for the step that needs it (`docs_read`, operation `content`).

## A guide and its skill

A guide and a skill describe the same work for two readers.

- **A guide is written primarily for people.** It says what the thing is, why it is done this way, and the background a person needs to decide.
- **A skill is written primarily for agents.** It says the order of the steps, the control plane command for each step, the decisions between them, and what to ask and tell the operator.

The rules for the two together:

- **They may overlap.** A step can stand in both. A skill still stays short and points to the guide for the detail.
- **They never contradict each other.** Where the skill and the guide differ, one of them is wrong: correct it.
- **A change to one is made to the other in the same pull request.** A review reads the two side by side.
- **A skill names its guides at the top**, before its first step, as `docs:` pointers.
- **Every skill is named by at least one guide**, and a guide that has a skill names it in the standard line below.
- **Agents read guides too.** An agent often arrives at a guide first, for example from a repository README or a link in a conversation, and never sees the skill list. So a guide gives the control plane command for each step, and names its skill near the top.

### The standard line

A guide that has a skill names it in one line near the top: directly below the guide's introduction, or as the guide's first line when it starts with a heading. Write one line for each skill of the guide:

```markdown
**Agent skill:** `optimize-model` (the steps for an agent, in order). Installed version: `agent_skills_read`, operation `get`, `name` `optimize-model` (`POST /api/v1/agent-skills/get`). Source: [agent-skills/optimize-model](https://github.com/onprem-ai/platform/tree/main/planes/control/backend/agent-skills/optimize-model).
```

The line holds both ways to the skill, because a reader is in one of two places:

- **On an installed control plane**: `agent_skills_read`, operation `get`, answers the version that matches the installed release.
- **In the repository**: the link opens the skill's folder, which holds its `SKILL.md`.

Link to the skill's folder with its full `https://github.com/` address, and not to the file `SKILL.md`. The Documentation page keeps a link only when its target is a published document, or when its address does not end in `.md`. It shows every other link whose address ends in `.md` as plain text, also a full `https://` address. A relative path out of `docs/` has the same result, and the documentation ships without the rest of the repository.

The control plane's tests read every skill and every guide: a skill that no guide names in this line fails, a skill that does not name those guides at its top fails, and a line that names a skill that does not exist fails.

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

- What to do, with the control plane command that does it (`alerts_read`, operation `rules`).
- Where the detail is: docs:concepts/gpu-alert-reference.md
```

- `name` is the directory's name: lowercase letters, digits and single hyphens, at most 64 characters.
- `description` says what the skill does and when to use it, in at most 1024 characters. The agent chooses a skill by this text alone.
- The body starts with the skill's guides, as `docs:` pointers, before the first step. Then come the numbered steps, the decisions between them, and what to ask and tell the operator. Keep it short: a body longer than 12,000 characters is refused.
- Point to a document as `docs:<group>/<topic>/<file>.md`, for example `docs:guides/authentication/keycloak.md`; a document without a topic is `docs:<group>/<file>.md`. A pointer to a document that does not exist is refused.
- A skill holds only `SKILL.md`. It has no scripts: the agent acts only through the control plane's commands, with the operator's permissions.
- A command that changes something is named as a step the agent asks the operator to confirm first.

The control plane's tests read every skill, so a skill that breaks one of these rules never ships.

## Writing a guide

A guide holds the detail a skill points to: what, why and the background. Two structures cover most guides.

### A procedure

For work a person or an agent does step by step (install, deploy, add a model, measure):

1. **Before you start**: the permissions and the access the work needs, what must be there first, and what to agree on with the operator.
2. **Numbered steps**, in the order they are done. Each step gives the page in the browser and the control plane command (`<area>_read` or `<area>_change` with its operation, and the HTTP route).
3. **How to check the result**: after a step that can fail, the command that shows that it worked, and what to look for in its answer.
4. **Finish**: what to clean up, what to write down, and what the operator decides.

### A failure

For something that breaks:

1. **Symptoms**: what the operator or the agent sees.
2. **Diagnostic steps**: numbered, with the control plane command for each, and what to look for in its answer.
3. **Key log patterns**: a table of strings to search for and their meaning.
4. **Common root causes**: ranked by likelihood, each with how to confirm it and the fix.

### Rules for every guide

- **Explain what an answer means, not only what to run.** Give the control plane path first. Give a command on the machine itself only as the fallback for an inference node the control plane cannot reach.
- **A procedure in a guide is a claim that it works.** Before the guide merges, a person or an agent does the procedure one time, exactly as written, on a production install, or a test follows it as written. The pull request says which of the two was done.
- **A guide describes a production install, never the development stack.** Addresses, paths, commands and names are those of an installed control plane and an installed inference node.
- **A guide stays inside the platform's scope.** It describes what a person or an agent does through the control plane's pages, API, MCP endpoint and command line. What the system administrator does on the machine (the operating system, kernel settings, drivers, disks) is named as the administrator's work. The guide does not describe it as a step of the platform.
- **A guide is present guidance, not a record of a past incident.** It says what to do when something breaks.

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
