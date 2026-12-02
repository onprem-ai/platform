# Moving an inference node: the install command asks, the move keeps the cache, and a refused join never breaks the machine

Today the install command from **Servers, Add Inference Node** (`curl -fsSL
https://get.onprem.ai/node | sh -s -- ...`) meets a machine that already is an
inference node with one answer: a refusal, in one unformatted paragraph, that
names three different ways out and leaves the machine in a state the next run
refuses too. An operator moving their own node between their own control
planes — a machine-local plane to a hosted one, a test plane to a production
one — has no path that does not begin with erasing 213 GB of model weights the
new plane will ask for again. Three problems: the move that keeps the cache, a
refused join that leaves a database row that blocks every later install, and refusal
errors that pack several instructions into one unformatted paragraph. This proposal
designs the one flow that resolves all three.

## The design

### 1. The install command asks what to do

When `onprem-ai-node install` (what the UI's curl command runs) finds an
inference node on the machine — joined to a control plane, or holding the
leftover of a join that failed — it stops and asks, before anything changes,
with one line per option and one sentence of state first:

```text
This machine is already an inference node.

  inference node:  d8f835e3-4414-4f58-b9f1-c00512dcf463 (never connected)
  control plane:   192.168.0.63 (not the one in this command)

The command you ran joins this machine to platform-a4ec.onprem-technologies.onpremapp.ai.

What should it do?

  1. Hand this machine over completely: erase everything the node holds,
     then join it there as a new inference node
  2. Move this node there, keeping its cached model files and images
  3. Do nothing

Choose [1-3], Enter for 1:
```

The words are the operator's: "cached model files and images" (a cached file
set and the model container images, in the code's vocabulary), "hand this
machine over completely" (the organization-A-to-organization-B guarantee of
`docs/architecture/inference-node-operations-requirements.md` (O3), kept exactly as it
is), "do nothing". Enter takes option 1, the handover: it is what this command
does today, so the default keeps the promise the command always made, and a
single keypress never keeps data behind that the operator did not choose to
keep. Keeping the cached model files and images, option 2, is the deliberate
choice, and it asks for the machine's name, as the data removal does today. The
state block names the node and its control plane in the words the Servers page
use, "never connected" for a leftover, so the operator knows which machine they
are deciding about.

### 2. One command, and the machine's state decides what it is

The operator never chooses a verb. The command from **Servers, Add Inference
Node** is one command, and what it does follows from the machine:

- No inference node installed: it installs the software and joins. No
  question, no choice.
- An inference node installed (joined, or holding the leftover of a join that
  failed): the choice from the section above.

The wizard is for a person at a terminal; a provisioning script or an agent has
no terminal and must not be asked a question it cannot answer, so every choice
has a pre-answer flag:

| Choice | The pre-answer flags |
|---|---|
| 1, hand over completely | `--remove-data --reset-identity` (as today) |
| 2, keep the cached model files and images | `--keep-cached-file-sets --keep-model-images` |
| 3, do nothing | `--dry-run` (as today) |

The keep-flags are decided by the machine's state, not the operator's word: on
a machine with no inference node there is nothing to keep, and both flags are
simply vacuous, so a provisioning script passes them unconditionally and gets a
plain install. With none of the flags and no terminal, the command prints the
options with the flag for each and exits, the way it already handles "no
terminal and no root": the automation reads, adds one flag, and runs again.

### 3. The move: what stays and what goes

The move, option 2 (`onprem-ai-node connect --keep-cached-file-sets
--keep-model-images` on an installed node), keeps exactly what the new
control plane can use again and drops everything that belongs to the old
membership:

| Stays | Goes |
|---|---|
| Every cached file set (model weights, benchmarks), named by its `model_weights_cache_key` | The node's identity: its key and certificate |
| The model container images | The database: the desired state, the audit log, the history |
| The installed software, the service definitions, the service account, the configuration file | The error reports and the console logs |

This is safe by design: a cached file set is named by its
`model_weights_cache_key`, computed from the weight's source, the same on every
inference node, so the new control plane's deployments hit the cache instead of
downloading the same bytes again; an image the new plane never asks for is
removed by the normal cache rules. The move tells the old control plane the
node is leaving when it can be reached, and says so when it cannot, as the data
removal does today.

The wipe was never a boundary against the machine's administrator. Whoever can
run this command holds sudo on the machine, and with it can read every cached
file set and every container image on it, whatever any command does; keeping
the cache on a move exposes nothing the operator could not already take. The
erase stays the handover choice's default because policy asks an outgoing
machine to leave nothing behind, not because the erase protects anyone from the
machine's own administrator.

### 4. A refused join never breaks the machine

The join's own promise — "nothing was changed" — becomes true on every path:
when the control plane refuses the join token (expired, wrong plane, already
used), the identity enrollment and the database row it wrote roll back, and the
machine is exactly what it was before the command ran. The install never
enrolls a new node with the plane and then fails to keep the identity, and the
next command never refuses on a row a failed command left.

### 5. Refusals follow the operator message layout

Every refusal the flow can print follows the repository's operator message
layout (CLAUDE.md, error classification): one line saying what failed, then
`Cause:` in keywords, then `Fix:` with numbered steps, one exact command, path
or UI location each —

```text
The join was refused.
Cause: join token expired (valid for 15 minutes)
Fix: 1. Open Servers, Add Inference Node on the control plane you are joining.
     2. Run the command it shows, with its fresh token.
```

One `Fix:` names the one path that answers this refusal; the alternatives (the
manual cleanup for a machine without the software, the follow-up on the
Servers page) live one step away, in the command's `--help` and the guide's
section on moving a node, not in the error.

## The cold reads

A fresh reader, given only the wizard block above, read: "it found a node that
never finished joining, and I choose between wiping the machine for a handover,
taking it to the new control plane with its files, or walking away" — and saw
that Enter alone hands the machine over completely, which is the choice that
erases; the readings match the design; nothing in the block names an internal
component or leaves the reader guessing which choice erases data. Given only
`sudo onprem-ai-node connect --keep-cached-file-sets --keep-model-images
--control-plane-gateway-address HOST --control-plane-root-certificate-sha256
HEX --join-token TOKEN`, the reader said "it re-points my node at that control
plane and keeps the downloaded model files", and asked whether the old plane is
told — which the command's own output answers; the flag names carry the choice,
and on a machine with no node installed they read as keeping nothing, because
there is nothing to keep. Given the refusal block,
the reader said "my token was old, I need a fresh command" and no more — the
one instruction held.

## What changes where

- `onprem-ai-node install` and the bootstrap script: the state dispatch (a
  machine with a node installed takes the connect flow, never the
  install-existing join that manufactures the leftover), the choice prompt,
  the no-terminal flag list, the rollback on refused joins, the
  one-instruction refusal format.
- `onprem-ai-node connect`: the `--keep-cached-file-sets` and
  `--keep-model-images` pre-answers with the keep/drop table above.
- The guide (`inference-node-installation.md`, "Moving an inference node to
  another control plane") is rewritten to the new flow: the three choices, the
  flags, and the moved-weights note that remains true for a directory the
  operator relocated by hand.
- The Servers page's **Add Inference Node** command does not change: it stays
  the one curl line; the machine it lands on decides what to ask.
