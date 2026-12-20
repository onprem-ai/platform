---
name: measure-gpu-memory
description: >-
  Measure the GPU memory a model really holds and set its two bookings: check the
  profile, make sure it states an engine booking, load it, benchmark it, read its peak
  memory and the engine's start-up log, work out the parts (weights, drafters, CUDA
  graphs, overhead, KV cache and its tokens), compare the peak with the hardware
  booking, and write runtime.engine_memory_booking_bytes_per_device and
  runtime.measured_gpu_memory_bytes_per_device. Use when the operator asks where a
  model's GPU memory goes, whether its booking is right, what its KV cache holds, or
  when the profile check hints that the measurement or the engine booking is missing,
  or warns about the engine's memory.
metadata:
  task: a model's GPU memory and bookings
  operations: inference_services.propose_gpu_memory_edit inference_services.replicas_benchmark_start
---

What each part means, the two bookings, where the engines print the numbers and how to
work them out is in docs:guides/models-and-deployments/measuring-gpu-memory.md; the benchmark's workloads and
figures are in docs:guides/models-and-deployments/measuring-model-performance.md. Read both before you start.
Before you call an operation the first time, read its arguments with
`describe_operation`.

## 1. Check the profile, and agree on the plan

- Check the profile first (`model_catalog_read`, operation `deploy_profiles_check`) and
  read every finding about memory: they say what is missing or wrong before you
  measure. The checker is your feedback all along: check again after every change you
  write, and before you report.
- Find the profile and its catalog (`model_catalog_read`, operation `catalogs_files_read`):
  its `ai-deploy.yaml` (the hardware booking in `hardware.gpu.memory_bytes_per_device`,
  the engine booking in `runtime.engine_memory_booking_bytes_per_device`, the engine in
  `runtime.engine`) and its latest journal entries.
- **The engine booking decides what the engine is told.** For vLLM and PyTorch engines
  the deploy writes the engine's memory share (`--gpu-memory-utilization`,
  `per_process_memory_fraction`) from the engine booking and the GPU's memory; the value
  in `compose.yaml` is replaced. Keep that setting in `compose.yaml`, set to the value
  the hint `engine.gpu-memory-share-written` names when it appears: never remove it. The
  deploy replaces only a setting that is there; without one the engine has no limit (the
  warning `engine.gpu-memory-limit`). A profile **without** an engine booking tells the engine
  the whole hardware booking: the engine's overshoot under load then goes above the
  hardware booking. So before you measure, the profile needs an engine booking below the
  hardware booking. When it has none, propose one: the amount the engine ran with so far
  (the `Desired GPU memory utilization is (…, … GiB)` line of an earlier deployment log,
  or the journal's figure), and keep the hardware booking. Write it, with `$schema` at
  the version that defines it, into the draft or copy you measure, so the measurement is
  of the profile as it will run. SGLang's `--mem-fraction-static` is used as written:
  there the engine booking is checked against it (`replica.engine-gpu-memory`).
- The measurement needs a replica of exactly this profile that no client uses while it
  is benchmarked. Propose a test service to the operator: the draft or copy, its own
  model name (so the API gateway sends it no client's request), its GPUs (the product
  and count `hardware.gpu` names), and what must move to free them. Wait for the
  confirmation. Never change the production service without it, and never publish.

## 2. Load and benchmark

- Deploy the test service (`inference_services_change`, operation `deploy`) and wait
  until its replica is ready, with a pause between checks; note the loading time.
- Choose the load, and say which in the plan:
  - **Memory only**, when only the bookings change (an engine booking set, a hardware
    booking checked): only the max-decode workload (the guide's "The procedure" names
    its version). Many long answers at once drive the peak; the other workloads add
    nothing to it. Stop the run (`inference_services_change`, operation
    `replicas_benchmark_cancel`) once its level has reached concurrency 32 or the
    profile's highest (`--max-num-seqs`, `--max-running-requests`), whichever is lower,
    and the peak has not grown for 2 minutes after that; at the latest after 15
    minutes. The engine keeps memory it took, so the peak does not fall back.
  - **Benchmark and memory**, when the model card's figures change too (the compose
    file changed, or the operator asks for a benchmark): every workload, and let it end
    on its own; it takes minutes to an hour.
- Start it (`inference_services_change`, operation `replicas_benchmark_start`), and say
  that the replica serves no client while it is measured: the test service has none.
  Read the run (`inference_services_read`, operation `replicas_benchmark_get`) while it
  runs: its finished levels say which concurrency it has reached.
- Read the peak in one call (`time_series_read`, operation `query`) with the guide's
  peak query ("The procedure"), over a window that covers the run. It sums the
  replica's processes on one GPU at one time (two containers on a GPU are two
  processes); never add up each process's own highest value. Only when it answers no
  series, sample instead: `inference_services_read`, operation `get`, every half minute
  while the run lasts, the GPU memory each of its GPU allocations uses, and keep the
  highest value.
- From the same run, read every container's CPU and host memory with the queries of
  docs:guides/models-and-deployments/measuring-cpu-and-host-memory.md (`time_series_read`,
  operation `query`): the median and highest cores, the throttled share, the peak host
  memory, memory limit hits and out-of-memory kills, once for the start-up window and once
  for the benchmark's window (an offset for a window that ended earlier). Then open the
  guide's table "From the measurement to the profile" and set each reservation, limit and
  `hardware.memory.host_bytes` from its row; never leave a value as it was guessed, copied
  or set from memory. Write each value in the journal with the row it came from.
- A run that failed answers why; fix the cause and run it again. After a full run, keep
  the benchmark file and the path the run answers for it: they are written down with the
  measurement. A memory-only run that you stopped writes no benchmark file;
  write in the journal how it ended (the highest level reached, how long the peak held).

## 3. Find the numbers

- The replica's deployment log: `logs_read`, operation `list`, for the replica. Read it
  with `logs_read`, operation `read`, which filters like grep: start with the words the
  guide lists for the engine, ignoring case, with a few lines of context. When a word
  finds nothing, try another; engines change their wording. Read a long log in parts,
  never whole.
- For a drafter the engine counts inside the weights, the drafter's weight files: the
  profile's `model.weights` entry for it.

## 4. Compare and work out the block

- Every part in bytes, the parts that do not apply left out, the runtime overhead the
  peak minus the other parts, as the guide says. The parts add up to the peak.
- The engine's budget from the log (`Desired GPU memory utilization is (…, … GiB)`)
  must be the engine booking, within a hundredth of the GPU. When it is not, the
  measurement is of another amount: find why (the check names it) before you go on.
- Peak at or below the hardware booking: write the block.
- Peak above it: the hardware booking is too small. Propose raising it above the peak
  with a margin, with the numbers, and write the block with the raised booking.
- The engine's budget from the log above the hardware booking: stop and report it. The
  engine is told more than the replica may hold.

## 5. Write it

- A catalog that follows an upstream takes no changes: duplicate the profile into a
  catalog without an upstream first (`model_catalog_change`, operation
  `catalogs_files_duplicate_deploy_profile`), or create a draft
  (`model_catalog_change`, operation `catalogs_drafts_create`).
- Write `runtime.engine_memory_booking_bytes_per_device` (when you set it in step 1),
  `runtime.measured_gpu_memory_bytes_per_device` and
  `runtime.measured_kv_cache_tokens_per_replica` into `ai-deploy.yaml`, with `$schema`
  set to the format version that defines them (the guide names it), and a journal
  entry, named as the guide says: the replica, the engine version, the loading
  time, the benchmark's answer, each log line used, the peak, the headroom and the
  overshoot. Set the model name back.
- Set each container's CPU and memory reservations and limits in `compose.yaml` and `hardware.memory.host_bytes` in `ai-deploy.yaml` from the CPU and host
  memory you read, by the guide's rules ("From the measurement to the profile"), and write
  the table, the windows and the values set into the journal entry ("The journal"). A CPU
  limit above the CPU count of the smallest machine the GPU product runs on fails the
  deploy there: say so when the measurement needs it.
- After a full run, write the benchmark file the run answers, as it is, at the path the
  run answers for it under the profile, with the one line added that names the journal
  entry (docs:guides/models-and-deployments/measuring-model-performance.md says how). It
  is the benchmark the measurement was taken under; the model card reads its figures.
  Never choose a name of your own and never replace another run's file. Only when a file
  of that exact name is already there (two runs started in the same minute) add a short
  id of your own before the extension.
- Bring the README's rows and sections that state memory and speed ("This profile",
  "Does it fit", "Speed") up to the new figures, in the form of
  [Writing profile texts](https://github.com/onprem-ai/deployment-catalog/blob/main/docs/writing-profile-texts.md#the-readme).
- Commit the profile file, the journal entry, the README and the benchmark file together, in one
  commit (`model_catalog_change`, operation `catalogs_files_commit`, on the catalog
  revision that `model_catalog_read`, operation `catalogs_files_list` answered; a
  conflict means the catalog moved: read it again and redo the commit on top).
- Check the profile again (`model_catalog_read`, operation `deploy_profiles_check`).
  The memory rules must pass: no warning from `runtime.measured-gpu-memory-sum`,
  `runtime.engine-memory-booking`, `replica.engine-gpu-memory`,
  `engine.gpu-memory-share-computed`, `engine.kv-cache-size-fixed` or
  `engine.gpu-memory-limit`, and no hint `engine.gpu-memory-share-written` (when it
  appears, set the setting in `compose.yaml` to the value it names). A finding left:
  propose the fix to the operator, or report why it stays. A change the operator has
  not confirmed is not committed.
- Undeploy the test service (`inference_services_change`, operation `undeploy`;
  confirm first: it is destructive), and give back what you moved for it.
- Report to the operator: the parts in GiB, the peak against both bookings, the KV
  cache tokens, and the draft to publish or the pull request to open. Publishing is the
  operator's decision.
