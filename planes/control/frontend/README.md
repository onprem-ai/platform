# Frontend

Vue user interface for the control plane.

Run it through `planes/control/compose.yaml`. The dev server proxies `/api/`, `/ws/`
and `/socket.io/` to the control plane; command-oriented endpoints live under
`/api/v1/...` and therefore use the existing `/api/` proxy.

## Checks

Run them through `dev/gates.sh` from the repository root, which puts the Node `.nvmrc`
pins on the path: `frontend-lint` (ESLint), `frontend-vtsc` (vue-tsc against its
baseline) and `frontend-vitest`. The production build is
`npx vite build --outDir /tmp/onprem-frontend-dist` (`dist/` is not writable).

Tests are Vitest with @vue/test-utils and happy-dom, and live next to the code as
`<name>.test.ts`. A dialog built on the `components/ui` primitives teleports its
content to `document.body`, so a test mounts with `attachTo: document.body` and reads
`document.body`, not `wrapper.html()`. No test reaches the network: a request no mock
answers fails the test that sent it (`src/testing/noNetwork.ts`).

## UI components

The primitives under `src/components/ui` are generated source, owned by this
repository once generated and edited like any other file. They come from
[shadcn-vue](https://www.shadcn-vue.com), configured by `components.json`. The
generator is not a dependency: it is a tool run once per component, so it is not
installed with the rest and its own dependencies never sit in `node_modules`. Add a
component with a pinned version of it, at least 7 days old (`SECURITY.md`):

```sh
npx shadcn-vue@2.8.2 add <component>
```

Then read the generated files and the dependencies it added to `package.json`, like
any other change.

## Manual acceptance: deploying a model

There is no browser end-to-end runner, so the deploy path is walked by hand against a
running stack with one connected container inference node that has at least one GPU.
Rebuild the frontend image first if the test dependencies changed
(`docker compose -f planes/control/compose.yaml build frontend`).

1. **Deploy.** On `/models`, click Deploy on a catalog entry. The dialog lists the
   inference nodes; a node that is not connected, or that runs models as host
   processes, cannot be chosen and says why in its tooltip. Choose the connected
   container node, tick one or more GPUs -- each shows its capacity, what is already
   allocated to other replicas, and what is measured in use -- leave the VRAM field
   empty, and click Deploy. The dialog closes and a toast confirms it.
2. **Watch it start.** On `/servers`, the node's card shows the model under "Deployed
   models". Its phase moves through *Preparing* (with the
   node's own byte counts underneath), *Starting containers*, *Loading model*,
   *Starting inference engine*, *Running*. When it is running the card shows
   `127.0.0.1:<port>` and the GPUs with allocated and used VRAM. The `/models` card
   footer says *Deployed on 1 inference node*.
   A wait where every unready weight or image has failed says *Blocked* instead —
   an amber pill, no spinner, the complete reason underneath (the model storage's
   signing settings not configured, an unsupported source, a failed download
   waiting on Retry) — and returns to *Preparing* by
   itself the moment a dependency moves again.
3. **Replace a model on the same GPU.** Deploy a second catalog entry onto the same
   GPU. The first keeps saying *Running* while the second says *Downloading model
   weights and image*; only once the weights and image are there does the second move
   to *Stopping previous replica*, then *Freeing GPU memory*, then *Starting
   containers*, and the first disappears.
4. **Undeploy.** Click Undeploy on a replica and confirm. The replica leaves the card
   and the `/models` footer stops saying it is deployed. The model weights stay: the
   "Model Weights" section of the same card still lists them.
5. **A failure keeps its reason.** Cause one (deploy with a VRAM allocation far below
   what the model needs, or stop the container from the node's shell). The replica
   shows *Failed* with the complete sanitized message, selectable, and a Retry button.
   Click Retry: the card says *Retrying…* while the previous reason is still shown,
   and the label clears as soon as the node reports again.
6. **Restart the inference node.** With a replica running, restart the inference node
   (or its service). The card briefly shows the node's connection to the control
   plane as lost, then the replica returns to *Running* without anything being
   deployed again.
7. **A refusal is readable.** Deploy a catalog entry onto a GPU that cannot fit it:
   pick a GPU whose reported free memory is already below the entry's smallest memory
   profile (or that another replica already holds), leave the VRAM field empty, and
   click Deploy. The picker itself does not block this GPU -- it only refuses a GPU the
   node reported with no memory capacity at all -- so the request reaches the control
   plane, which answers 409 naming the GPU, its capacity, what already holds it and by
   how much the request overshoots. The dialog shows that sentence in full and stays
   open so it can be read and copied.

## Manual acceptance: error reports

Requires work package 2 (control plane) on main.

Run against the compose stack with one connected inference node, logged in as an admin.

1. **A failure names itself.** Cause any unexpected failure, for example by stopping the
   database container for a moment and clicking Deploy. A toast appears and stays: the
   title names the operation, the body carries the error code and the complete reason,
   and there are two buttons, Copy and Open error report. Copy puts the code, the reason
   and the error report id on the clipboard. Nothing says "Request failed with status
   code 500", and the same failure is not toasted twice. Pages that toast their own
   failures elsewhere may still show a second toast for a 500; the deploy and download
   dialogs do not.
2. **Open error report.** Click it. `/error-reports/<id>` opens with the header (the id
   with its own Copy button, the time, the plane, the area, the operation, the user and
   the client IP), the complete message, the exception class and the source line, the
   involved objects, and the stack trace with a Copy button.
3. **The package fills in by itself.** Reload the detail page immediately after the
   failure: the package may say *Collecting*. Without touching anything it turns into
   *Ready* within a few seconds and the file list appears, each file with what is in it
   and how big it is.
4. **Download the package.** Click Download package. The browser saves
   `error-report-<id>.zip`; opening it shows `manifest.json`, `stack_trace.txt`,
   `log_tail.txt` and the rest, and `manifest.json` names the same error report id.
5. **Copy summary.** Click Copy summary and paste into a text editor. The Markdown
   carries the header, the complete message, the context, the involved objects, the
   package file list and the stack frames -- enough for a developer with no other access.
6. **The list.** Open Error reports from the navigation menu, directly under Alerts.
   The failure is the newest row, with its time, the plane, the area, the operation, the
   error code and the first line of the reason, and the page says when the control plane
   last sent the list. Cause the same failure twice more within a minute: the row does
   not multiply, it gains `×3` and its time moves. Now cause it twice more, more than a
   minute apart each time, with no other failure in between: the consecutive rows still
   read as one — the newest row gains `×5` and a chevron. Click the chevron: the older
   rows appear beneath it, each opening its own report; click it again to fold them
   back. A different row between two of the occurrences keeps them apart, and so does
   any difference in where, area, operation or error code.
7. **Filters.** Tick "Crashes only": failures the platform described with their own code
   disappear, the unexpected ones stay. Choose an inference node: only that node's
   reports stay. Choose Control plane under Where: node reports disappear. Click
   Show older: rows older than the ones on screen are appended, and when there are none
   the button says so.
8. **A node report, retrieved.** Stop a deployed replica's container from the node's
   shell so the replica ends up failed. Within seconds a row appears with Inference node
   and that node's name, and its detail page shows the package on the inference node with
   **Retrieve from node** enabled. Click it: the package state becomes "Retrieving from
   node", and within seconds "Ready (retrieved)" with Download package beside it. The
   downloaded zip holds `manifest.json` and the node's own files. Now stop the node and
   click Retrieve from node on an older node report: the card says, in full, that the
   inference node is not connected to this control plane, and the state stays "Ready".
9. **Settings.** On Configuration, the "Error reports" section shows four empty fields
   with `<data directory>/error-reports` and `2` as placeholders, and each cap field has
   `GiB` beside it. Type a folder and a cap, save, reload the page: both come back. Empty
   them, save, reload: they are empty again and the placeholders are back. Type `2.5` as
   a cap and save: the card says the cap must be a whole positive number of GiB and sends
   nothing.
10. **Data directories.** On Configuration, the "Data directories" section shows one
    block per inference node with its data directory. A node that has not connected since
    this release shipped reads "Not reported yet by this inference node". Nothing in the
    section is editable. "How to change data directories" opens the Data directories
    guide under Documentation.
