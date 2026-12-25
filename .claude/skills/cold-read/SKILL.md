---
name: cold-read
description: Test whether an interface's name and shape say what it does, by handing a fresh agent only the excerpt a newcomer would meet and comparing its reading with the real behavior. Use before proposing or finishing a change that adds or changes an interface (an API route, an MCP tool, a CLI command or flag, a database table or column, a Protobuf message or field, a configuration setting), or when asked for a cold read or a naming check.
---

# Cold read

Misreading what an interface does is the most common source of bugs. A cold
read checks the name and shape of an interface against what a newcomer
would think it does.

## 1. Cut the excerpts

One excerpt per interface, exactly as a newcomer would meet it:

- a CLI command: the command line and its `--help` output;
- an API route or MCP tool: the path or tool name with its request and
  response shape;
- a table or column: the `CREATE TABLE` definition;
- a Protobuf message or field: the message definition;
- a configuration setting: the setting's name, its example value and its
  description as the user sees it.

Nothing else: no project documentation, no conversation history, no
surrounding code, no hint of the intended meaning.

## 2. Read cold

Hand each excerpt to a fresh agent that shares none of your history: a new
subagent, never a fork or continuation of the current conversation. Where
no subagent is available, use a new session. A fresh agent may still be
able to open the project's files, so the prompt forbids it: a reader that
looked up the documentation or the source is no longer cold, and its
reading does not count. Start independent excerpts together. Prompt:

> Here is an excerpt from a system you have never seen:
>
> <excerpt>
>
> Do not open any file, search, run any command, or browse: answer from the
> excerpt and your general knowledge alone. Say where you are guessing.
> 1. What do you think this does?
> 2. What does it change: what is written, deleted, or sent somewhere, and
>    what is only checked or read? Is anything irreversible?
> 3. What could go wrong when you call or use it? What would you ask before
>    using it?

Two variations:

- **Tasks instead of descriptions.** For names, ask which one the reader
  would use for concrete jobs ("which would you run to install the server?
  to uninstall one machine?"). A wrong choice shows a misleading name more
  clearly than a description does.
- **Competing candidates.** To choose between names, give each candidate to
  its own reader, never both to one, and compare the readings.

### Choosing the name of an MCP operation

The name comes from the route's path, so choose it before the route is
built. Ask at least three models, a small one included, each several times:

1. **Open.** The tool, two or three of its operations and an operator's
   question, without any candidate: "which operation name would you expect,
   and which arguments?" The names readers give join the candidates; the
   arguments they expect are a check of the shape.
2. **In place.** The tool's real list of operation names with one candidate
   in it, shuffled, and a set of jobs: "which operation would you call
   first?" Half of the jobs belong to the candidate, half to its neighbours.
   One candidate per reader. Ask also what it answers without arguments.

Count per candidate: its own jobs that reached it, and its neighbours' jobs
it took away. The most right choices win; at a tie, the name more readers
gave in the open question. A job that misses under every candidate is not
the name's fault: a neighbour's name attracts it, so rename the neighbour
or say in the new operation's description that it covers the job.

## 3. Compare

You compare, not the reader: set each reading against what the interface
actually does, checked in the code or the design, not from memory. A
difference matters when it touches what is written, deleted, or sent
somewhere; what is only checked; or what is irreversible. Open questions
the reader asked are gaps even when the reading was right.

- Reading differs in what matters: the verdict is **fails**. Rename or
  reshape the interface, then read the new excerpt cold again (a fresh
  agent, never the one that read the old one). A comment or a document
  that explains the difference is not a fix.
- Reading is right but asks questions: **passes with gaps**. Close each gap
  in the interface itself (help text, field name, response field), then
  record how.
- Reading is right with no open question: **passes**.

Prefer variants of a familiar command over new verbs: a dry run is a flag on
the command it previews (`push --dry-run`), never a separate command whose
name does not say what it previews.

## 4. Record

Write the result into the proposal or the change description (wherever the
project's own instructions say), so a reviewer can see the test ran:

```markdown
## The cold reads

Each by a fresh agent shown only the excerpt.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `tool thing check ./dir` | A lint step; unsure whether it contacts a server | Fails. Replaced by `push --dry-run`. |
| `tool thing push ./dir --dry-run` | Correct; asked whether it adds or replaces | Passes with one gap, answered in the help text. |
```

Each failed excerpt keeps its row, followed by the row of the reshaped
version's reading.
