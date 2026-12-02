# The cold reads of the deploy profile format

Each shape of the format passed a cold read before it was adopted: a fresh reader saw
only the excerpt a newcomer would meet and said what it thinks the fields mean. The
method is the `cold-read` skill (`.claude/skills/cold-read/SKILL.md`).

## The `api` section

The `api` shape went through six cold reads. Each reader saw only a marker excerpt and the
schema's descriptions, with no project documentation, and wrote what the fields mean,
what a client sends, and new profiles.

1. A per-entry `model_name` against one top-level routing id. With a name on every
   entry, both readers had to guess where the value of the path variable comes from when
   two entries name two values. Verdict: one name for the whole `api`.
2. `routing_model_id` against `model_routing_id`. The readers read both the same way.
   Verdict: `routing_model_id`, the name the database, the deploy request, the API, the
   API gateway and the contract already use.
3. `default_routing_model_id`. The readers read "default" as the model a request falls
   back to when it names none. Verdict: no "default".
4. `api` as a list, with the kind written as `families`, `entries` or `surfaces`.
   `families` read as a model family, `family: http-passthrough` read as a forwarding
   mode, and two entries of one family were undefined. Verdict: named keys, `openai`,
   `anthropic` and `passthrough`, so one model has at most one of each model-routed API.
5. The final shape (the `api` in [`examples/api.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/examples/api.md)). Both readers wrote correct requests and two
   new profiles correctly. Their open questions (where the placeholder's value comes
   from, that the prefix is removed before forwarding, that the API gateway key is
   checked on a passthrough path, that the container is the compose service and the port
   one inside it) are answered in the schema's descriptions.
6. `container` and `port` flat in each API and engine event, without the
   `gateway_upstream` wrapper: the key above them (`api.openai`, a passthrough entry, an
   engine event) already says what the port is for. The reader read `port` as the port
   inside the container that the platform connects to and clients never call, and
   `container` as the compose service; it named a published host port and a Docker
   container name as possible misreadings, which the schema's descriptions of the two
   fields rule out. Verdict: flat fields.

## The smoke test's multipart form

Two cold reads ran on `smoke_test.request.multipart`, each on a marker excerpt of a
transcription API's smoke test with the schema's descriptions.

1. A flat shape: `fields:` (a map of form field names to text) and `files:` (a map of
   form field names to profile paths). The reader read the key of the `files` map as
   the filename the upload is sent under, not the form field name, and read `model`
   under `fields` as a platform setting that picks the model, not as a text field the
   engine reads. Verdict: misread; reshaped.
2. A list of parts, each with a `name` and either a `value` or a `file` (the shape
   in [`examples/api.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/examples/api.md)). The reader read it correctly: the request is a multipart/form-data form,
   one entry per part in order, the filename sent is the base name of `file`, and the
   file is read from the profile as the control plane stores it and never copied into
   the model's container. Its open questions are answered by the schema's rules and
   descriptions: `body` and `multipart` together are refused (exactly one of them);
   a `Content-Type` header is refused with `multipart`, because the platform sets it
   with the boundary; and the endpoint is the API's one declared endpoint, as for a
   JSON body. Verdict: the list of parts.

## The runtime section and the files for the containers

Three cold reads ran on the reshaped `runtime`, the directory of files the containers
read, and the moved speculative decoding field, each on a marker excerpt and a compose
excerpt with the schema's descriptions.

1. `runtime: {engine, compose, kubernetes}`. The readers read it correctly: `compose`
   names the Docker Compose file the inference node runs. `compose` was preferred over
   `docker`, because it names the file format the way `kubernetes` would, while `docker`
   read as a Dockerfile or as `docker run` options. `engine` was read as a label, once as
   "the platform starts vLLM"; its description answers that the compose file starts it.
   A machine with both container systems is answered by the description of `compose`: a
   node runs one container system, chosen when it is installed. Verdict:
   `runtime: {engine, compose}`; `kubernetes` is not added until a node runs it.
2. The directory name. Both readers read `assets/` as a place for catalog media, so a
   20 MB screenshot would ship to every inference node. `runtime-files/` collided with
   `runtime:` in the marker. Verdict: `container-files/`, because it says who receives
   the files.
3. `model.speculative_decoding`. The readers read it as describing the model. Whether the
   platform adds engine flags for it is answered by its description: the engine's own
   flags in the compose file enable it, and the platform adds none. Verdict: the field
   moves from `runtime` to `model`.

## The display block, maturity and author

Three cold reads ran on the marker's header, each on the excerpt alone (the third also
with the schema's descriptions).

1. The flat header (`display_name`, `display_name_subtitle`, `short_description`,
   `maturity`, `profile_publisher`). The reader read every field correctly, but only
   guessed that `maturity` may change behavior.
2. Everything under `display:`, with `profile_publisher` renamed `author`. The reader
   read the block as UI text and again only guessed about `maturity`, which the platform
   acts on (the catalog filters by it; a stable profile must pin every image by digest).
   Verdict: `display` holds only what the card shows (`name`, `subtitle`, `logo` moved
   from `model`, `short_description`, which keeps "short"); `maturity` and `author` stay
   at the top level.
3. The final shape with the schema's descriptions. The reader read each field
   correctly, including that `author` is not `model.creator` and that `maturity` is
   about the profile, not the model.

## The logo, a file of the profile

`display.logo` is a path in the profile, so a catalog carries its own pictures. Three
cold reads ran, each on its excerpt alone.

1. `logo: assets/logo.svg` with the schema's description and the profile's directory
   listing, and the same excerpt with `docs/logo.svg`. Both readers read it correctly: a
   copied profile keeps its own logo, and changing one profile's logo touches no other.
   Both asked the same questions: whether a bad logo fails the import, whether there is
   a default file, whether a path may leave the profile, whether an SVG can run script,
   and whether the other files of the directory reach the inference node. Verdict:
   `assets/`, which the directory table already reserves for files for people. The
   schema's description answers every question: a bad logo is a checker warning
   (`marker.logo-file`) that blocks nothing, there is no default, the path is a plain
   relative path, and the file never reaches the inference node; the directory table
   says what else `assets/` holds.
2. `GET /api/v1/model-catalog/deploy-profiles/read-logo`, with its parameters and its
   answers. Read correctly as a read-only image fetch. The reader asked whether the
   revision is required (it is: another revision answers 404, so the one-year cache is
   safe), how an SVG is kept from running script (the content security policy and
   `nosniff`, written in the format document), and whether an `<img>` can authenticate
   (the browser's session cookie, as for every route).

## Ignored compose fields

A compose file that also runs under plain Docker Compose carries fields an inference
node has no use for (`name`, `container_name`, `restart`, `ports`). The choice was between
refusing them and ignoring them with a checker hint.

1. `name: ai-deploy-profile` at the top of every shipped compose file. Read as the
   project name the containers are found under; the inference node never read it.
   Verdict: a field that is accepted and has no effect misleads; it is either refused or
   named as ignored.
2. One hint for every ignored field, `compose.ignored-fields`, with the reason in the
   author's terms ("`services.engine.ports` is ignored: the inference node publishes no
   port; clients reach the model through the API gateway"). Verdict: ignored, because a
   compose file that also runs elsewhere stays usable; a field is ignored only when
   running without it changes neither what a container does nor what it may access, and
   every other field, a misspelled one included, stays refused
   ([`compose-subset.md`](https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/compose-subset.md)).

## The benchmarks, and the operation that measures them

The replica benchmark's interfaces were read cold before they were built; the excerpts,
the readings and the verdicts are in
[`docs/proposals/replica-benchmark-runs.md`](../../proposals/replica-benchmark-runs.md)
("The cold reads").

## The measured GPU memory

Each by a fresh agent shown only a profile excerpt with the block; in the last rounds
with the schema's descriptions as comments. The whole record, with the log operations'
reads, is in [`gpu-memory-breakdown-and-logs.md`](../../proposals/gpu-memory-breakdown-and-logs.md)
("The cold reads").

| Excerpt | Reading | Verdict and change |
|---|---|---|
| The breakdown as `runtime.gpu_memory_bytes_per_device`, `hardware.gpu.memory_breakdown_bytes_per_device`, `model.memory_bytes_per_device` | Each read the per-GPU split of the booking, and expected the values to configure the engine; under `model`, the name of the booking read as one thing. | Fails. The name changed the reading, the section did not. |
| `runtime.measured_gpu_memory_bytes_per_device` with `measured_kv_cache_tokens_per_replica` | All tasks right: an edit to `kv_cache` is refused or ignored, more KV cache needs the booking, the compose file and a new measurement, the tokens count the replica. Asked whether `drafters` is one or several, and how a stale measurement shows. | Passes with gaps: `drafters` is described as every drafter together; a new measurement in the same commit as the compose file is a rule of the format. |
| The leftover part named `headroom`, and `unused` | Both right; `headroom` read as a margin someone chose. | Passes with a gap: named `unused`; dropped later, below. |
| The engine booking as `runtime.engine_memory_bytes_per_device`, `runtime.engine_memory_booking_bytes`, `runtime.engine_memory_booking_bytes_per_device`, two readers each, beside the hardware booking | All read the engine's budget, used for the vLLM flag. Without `_per_device` both readers asked "per GPU or per replica?", led by `measured_kv_cache_tokens_per_replica` beside it. All six read `hardware.gpu.memory_bytes_per_device` as the GPU's size, not as a booking, and most expected the measured parts to fit inside the engine booking. | `engine_memory_booking_bytes_per_device`: passes. The hardware field keeps its name; its description now calls it the hardware booking, and both descriptions say why engines need two. |
| The final pair, with descriptions, and the measured block at the peak without `unused`, two readers | All tasks right: placement by the hardware booking, the vLLM flag from the engine booking, use above the hardware booking alerts, headroom and overshoot computed correctly from the fields, a higher peak means raising the hardware booking or lowering the engine booking. Asked which GPU with several, whether the sum rule is enforced, what an alert does, why the overshoot has no field. | Passes with gaps, closed in the descriptions: the GPU that uses the most; the profile check warns; the replica keeps running; the overshoot is the peak minus the engine booking, computed, not stored. `unused` is dropped: the headroom is the hardware booking minus the peak. |

## The benchmark file's `measured_on` as a time (1.1.0)

One fresh reader saw only the 1.1.0 `measured_on` property with its description and
error message, and the file name pattern.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `measured_on` taking `YYYY-MM-DDTHH:MM:SSZ` or `YYYY-MM-DD`, in `.../v1.1.0/benchmark.schema.json` | Right: the UTC time the run started, quoted; a new file names 1.1.0; a reader of 1.0.0 refuses a file with a time and reads a file with a day. Asked which wins when the file name's minute and the field differ, and what moment and zone a day-only value means. Read the name as a day, corrected by the description. | Passes with gaps, closed in the description: the field is the record over the file name; a day is the UTC day the run finished. The name stays `measured_on`, decided with the human: one field for the fact, the files of 1.0.0 unchanged. |

## The weights entry and the model weights cache key

Each name was read alone, from the proto field and the table definition, then by readers
comparing the candidates.

1. The name of a model weight. `model_weight_id` read as an identity someone assigns, or
   as a database row id. A `..._dir` name read as a full path. `model_weights_cache_key`
   read as computed from the source, the same on every inference node, and safe to
   download again; readers who expected an opaque hash are corrected by the field
   comment's example. Every reader took `sel-` to cover the files' content; the field
   comment says it covers the list of paths only. Verdict: `model_weights_cache_key`
   ([`model-weight-providers.md`](../model-weight-providers.md)).
2. `repository` in a weights entry, with its schema text. Read correctly as the remote
   source only, with no field that sets a local name. Readers expected an
   `<org>/<repo>` form and a revision for OnPrem AI; the schema text says the name is
   written exactly as published and has no revision.
3. File selection. Several ways to select files (a file list, a subdirectory, exclude
   patterns) left no reader able to say from an entry what reaches the inference node,
   so `files` is the only one, with two meanings: left out, every file; present, exactly
   those paths. Readers warned that an empty list looks like a left-out one in Go and
   JSON; the deploy profile checker warns about both in a profile, and the contract's
   `FileSelection` keeps them apart (unset is every file, set is exactly its `files`).
4. Provenance. A field naming where an OnPrem AI repository was copied from read as a
   second download source, so the format has none: the profile's `README.md` or a
   comment says it, and the license shown for a model comes from `model.license` alone.
5. The role of the served model. `model.weights.model` read as two meanings of "model";
   the shipped catalog names the role `main`.
