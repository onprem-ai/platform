# Operator-messages audit — lifecycle manager

**Summary: the classification of every operator-visible message the
lifecycle manager emits, across internal/modelweights, modelimages,
reconciliation, engines, containers, downloadqueue, inferenceapitunnel,
and errorreports; 2 error-report recorder seams (modelweights, modelimages)
with tests; error codes are contract vocabulary throughout.** The full
classification table is this file; the control-flow observations are at
the end.

Directive: every error an operator can see is either **EXPECTED** (an operator
action or a wait resolves it; the message names the operation in operator
terms, the reason in operator terms, and the next step) or **UNEXPECTED** (a
defect; the complete technical reason stays, and the path generates an error
report). Nothing in between; the error **codes are contract vocabulary and
stay stable** — only human text carries the classification.

Scope: every message that reaches an operator as a resource result
(`DesiredStateResult`), a replica failure reason (`ReplicaError.Message`),
a transfer status line, a probe detail, or an error report. Node-log-only
lines are excluded (they are developer/debug output, not the operator
surface).

Legend: E = EXPECTED, U = UNEXPECTED, — = the message is quoted in the path
cell and already carries its classification's required content. Codes,
identifiers, and complete failure detail are kept in every message.

## internal/modelweights

| path | E/U | current message |
|---|---|---|
| reconciler.go `DownloadQueueNotOpenedMessage` | **U** (defect) | "Model downloads could not be started on this node: its model download machinery did not start, although the control plane's model storage configuration is already complete. This is a defect in the node's software, not an operator error — no setting fixes it. An error report has been generated; contact support with the error report id if it repeats. The node retries automatically when the control plane sends a new configuration" — now actually generates the error report it names (recorder seam, below) |
| reconciler.go `NoModelStoragePolicyYetMessage` | **E** (wait: the downloader opens on the first revision that carries a complete policy) | "Model downloads have not started yet: this node is waiting for the control plane to send its configuration, which brings the model storage settings that downloads need. Downloads start automatically once it arrives — no action is needed. If nothing starts, check that the node is connected to the control plane" |
| reconciler.go `SigningPolicyIncompleteMessage` | **E** (operator action: set the catalog's signer identity on the control plane) | "Model downloads are on hold: signature verification is turned on for the model catalog these weights come from, but no signer identity is set for it. Set the signer identity under Configuration → Catalogs → Signing policy, or turn verification off there for development only. Downloads start automatically once it is set" |
| reconciler.go "Could not reconcile model weight %q: %s" (3 sites: track-row, enqueue, second upsert) | **E** (retryable; next revision retries) | "Could not reconcile model weight %q: %s; the node retries automatically when the control plane sends a new configuration" |
| reconciler.go duplicate-id ("model_weights_cache_key %q appears %d times…") | E (control-plane fix) | — (contract-field diagnostics) |
| reconciler.go queue-open failure (`applyStoragePolicy`, via `queueFactory`) | **U** (defect — the configuration is complete but the download machinery could not be opened) | "Model downloads could not be started on this node: <the seam's complete reason, redacted>. The node retries automatically when the control plane sends a new configuration" — the standing defect reaches the error-report recorder once per model weight (the same episode as `DownloadQueueNotOpenedMessage`), so the operator gets the report id |
| domain.go spec validation family (ValidateSafePathComponent / ValidateSafeRelativePath / SpecFromProtobuf) | E (control-plane fix) | — (quote the control plane's own configuration fields) |
| observe.go "Unknown download job state %q" | U (defensive defect) | — gap noted: produces no error report today; unreachable with the current job states (follow-up) |
| observe.go storage inventory "Could not inspect %s: %s" | E (disk/mount reason given) | — |
| manager.go / pull_job.go / downloader.go transfer-engine messages ("Download of <weights> from <source> failed.\nCause: …", or the failure's own message when it carries a complete one in the message layout (`OperatorMessage`: the Hugging Face access refusals below), a chunk refusal "storage returned HTTP <status>: <the server's detail>") | E (network/storage; automatic retries; a retry streak and the terminal failure produce an error report via the seam) | — (the cause in the message; the source, the HTTP response, the progress, the proxy and the disk space ride the report as evidence keys) |
| opaimodels client.go provider messages ("storage returned HTTP %d for model metadata %q in %q…", "the control plane returned invalid model storage access for %q in %q: …", "model metadata file %q in %q is too large…", "invalid model-relative path", …) | E (provider/storage reasons with the complete detail and the bounded response body; retryable failures classified so the engine backs off) | — (license keys and signed URLs redacted before any message leaves the package) |
| opaimodels sigstore.go "model signature verification failed: …" | E (verification failure with the verifier's complete reason; the download fails terminally with it) | — |
| huggingface client.go refusals (`classifyStatus`, `accessRefusal`): 401/403 from the hub, no Hugging Face access token in the desired state | **E** (operator action: accept the repository's terms on huggingface.co, store an access token on the control plane, retry) | Message layout, shown as the download's own message (`OperatorMessage`), at most 1000 characters: "Hugging Face refused <file or repository at commit>." / "Cause: HTTP <status> (<the hub's detail, at most 160 characters>)" / "The repository is gated or private, or its name is wrong. This inference node has no Hugging Face access token from the control plane." / "Fix: 1. On huggingface.co, sign in and accept the repository's terms. For a private repository, use an account that has access. 2. On huggingface.co, create an access token for that account. 3. On the control plane, enter the token under Configuration → Providers → Hugging Face → Access token. 4. Retry the download under Downloads." |
| huggingface client.go refusals (`classifyStatus`, `accessRefusal`): 401/403 from the hub to a request that carried the access token | **E** (operator action: accept the terms with the token's account or get access, or replace the token, retry) | Same layout: "Cause: HTTP <status> (<the hub's detail>)" / "The access token from the control plane was sent. The token is wrong or expired, or its account has not accepted the terms of this gated repository, or has no access to this private repository." / "Fix: 1. On huggingface.co, sign in with the token's account and accept the repository's terms. For a private repository, ask its owner for access. 2. If the token is wrong or expired: create a new one on huggingface.co and enter it on the control plane under Configuration → Providers → Hugging Face → Access token. 3. Retry the download under Downloads." (never the token: the one the request carried is removed from the hub's answer, in the message and in the evidence) |
| huggingface client.go `maskedFileListRefusal`: the hub answers the file list of a gated repository with HTTP 200 and every LFS id masked by asterisks, because the request has no access to the repository | **E** (operator action: accept the terms with the account, store a token or let a fine-grained token read gated repositories, retry) | "Hugging Face gives no access to the gated repository <repository>." / "Cause: Hugging Face listed the files without their checksums, as it does for a gated repository without access." / without a token: "This inference node has no Hugging Face access token from the control plane." and the steps to accept the terms, create a token and enter it under Configuration → Providers → Hugging Face → Access token / with a token: "The access token from the control plane was sent. Its account has not accepted the terms of this repository, or the token may not read gated repositories." and the steps to accept the terms with the token's account and to allow a fine-grained token read access to public gated repositories / "Retry the download under Downloads." (never the token) |
| huggingface client.go refusals (`classifyStatus`, `accessRefusal`): 401/403 from a location on another host that the hub redirected to (the access token is never sent there) | **E** (operator action: retry; the terminal failure's error report goes to support if it repeats) | Same layout: "Cause: HTTP <status> (<detail>)" / "The file's storage location on <host> refused the request. Hugging Face named that location; the Hugging Face access token is never sent to it." / "Fix: 1. Retry the download under Downloads. 2. If it is refused again, send the download's error report to support." |
| huggingface client.go `currentAccessToken`: the access token from the control plane cannot be a header value (a space, a line break, a character outside printable ASCII) | **E** (operator action: enter the token again) | Same layout: "Hugging Face was not asked for <file or file list>." / "Cause: The Hugging Face access token from the control plane holds a space, a line break or another character that no access token has, so it cannot be sent." / "Fix: 1. On the control plane, enter the token again under Configuration → Providers → Hugging Face → Access token. 2. Retry the download under Downloads." (never the token) |
| huggingface client.go refusals (`classifyStatus`): unknown repository, commit or file (404) | **E** (operator action: correct the deploy profile) | "Hugging Face has no <file or repository at commit>: HTTP 404 (<the hub's detail>). Check the repository, the pinned commit and the file names in the deploy profile" |
| huggingface client.go refusals (`classifyStatus`): 408, 429, 5xx | **E** (wait: automatic retries with backoff) | "Hugging Face is temporarily refusing <file or repository>: HTTP <status> (<detail>); the download retries on its own" |
| huggingface client.go redirect of the file list or of a file that is not a rename it follows (another host, another commit, a second redirect after a rename) | **E** (operator action: correct the deploy profile) | "Hugging Face answered <file or file list> with a redirect this node does not follow (<cause>); it follows only a rename to the same commit on the same host. The location names the repository <new>: its owner may have renamed or moved <old>. Next step: change the repository in the deploy profile to <new> if it holds the pinned commit, push the catalog, remove this download under Downloads, and request it again" (never the location itself) |
| huggingface client.go snapshot and access messages (selection names no file, blob id mismatch, git file over 16 MiB, invalid redirect, commit mismatch) | E (each names the file, the repository and the cause) | — (complete-detail style) |
| pull_job.go / snapshot_update.go existing destination that differs from the snapshot (another snapshot, damaged or placed files) | none | not a failure: the pull updates the directory, reusing every verified file; files that did not match are recorded in the download's history as "Repaired model weights: <n> file(s) on this inference node did not match their checksums and were downloaded again: <files>" |
| snapshot_update.go engine process holds the swap | **E** (wait: automatic retry) | "the new snapshot of <dir> is downloaded and verified, but an engine running directly on this inference node uses the current files; the node switches to the new snapshot on its own once that engine stops, and the current files serve until then" |
| space_check.go disk shortage | **E** (operator action or wait: free space; automatic retry) | "the disk of the cached file set directory <dir> has <free> free, and the download needs <missing> more (<to download> to download). Free that much there, for example by removing model weights this inference node no longer needs in the control plane; the download continues on its own once the space is there" |
| pull_job.go staged file that changed after it was chosen | **E** (automatic retry) | "the file <path> the node already held did not match its checksum when it was checked again (SHA-256 <a>, expected <b>); the node downloads it again" |
| observe.go update transfer wording (`describeUpdate`) | **E** | status "Updating to a new snapshot: <bytes> still to download or reuse. Running replicas keep the current files; replicas started after the update use the new ones."; a failed or waiting update prefixes its error with "The update of the model weights to a new snapshot stopped; the current files are unchanged and still in use." |

## internal/modelimages

| path | E/U | current message |
|---|---|---|
| reconciler.go pull failure | **E** (registry/network; operator checks access; automatic retry) | "Could not download the container image %q: %s. Check this node's access to the image registry (network, registry credentials, rate limits); the node retries the download when the control plane sends a new configuration" |
| reconciler.go image missing after a successful pull | **U** (defect) | "The container image download reported success, but the image %q is not present in the node's container image store afterwards — a defect in the node's software, not an operator error. An error report has been generated; contact support with the error report id if it repeats. The node retries the download when the control plane sends a new configuration (Docker holds no image %q although its pull stream completed without an error)" — now generates the report it names (seam, below) |
| reconciler.go digest mismatch after a pull | **U**-leaning integrity failure (wrong digest in the control plane OR a tampered image) | "The container image this node ended up holding does not match the exact version (digest) the control plane specified for %q: %s. Either the model image's digest is wrong in the control plane's settings — check it there — or the image in the registry is not what it claims to be; an error report has been generated, so contact support with the error report id if the digest is correct on your side" |
| reconciler.go digest mismatch of an already-present image | **U**-leaning (as above) | same wording, "already holds" instead of "ended up holding" |
| domain.go spec validation family (ValidateImageReference / ValidateImageDigest / SpecFromValues) | E (control-plane fix) | — (contract-field diagnostics) |
| reconciler.go "could not observe the model image %q pull: %w" (revision abort) | U (programming error) | — |

## internal/reconciliation

| path | E/U | current message |
|---|---|---|
| observation.go `DEPENDENCIES_BLOCKED` default status line | **E** (the phase says the wait is stuck, not working; every unready dependency's complete reason — with its fix — rides the wait's status line and the artifacts' own resource results) | "Model downloads are on hold" (a fallback only: the wait reports its own line, with each dependency's complete reason, on every poll) |
| dependencies.go `phaseDependenciesBlocked` phase move (transition.go) | **E** (entered while every unready dependency is FAILED, left the moment one is not; each dependency's own result carries the action) | — (the phase vocabulary, not a message) |
| probes.go `PortNotPublishedCode` | **U** (executor bug — "an executor bug the node cannot probe past"; verified it reaches the recorder seam on both the transition and the observation path, then `failReplica` → `recordErrorReport`, wired at cmd/onprem-ai-node/error_report_wiring.go) | same text + "This is a defect in the node's own container setup, not a slow start and not a configuration problem on your side; no operator action can fix it. An error report was generated for this failure; contact support with the error report id if it repeats" |
| domain.go vLLM/SGLang direct-process refusal (`EngineNotSupportedCode`) | E (deployment decision) | "…That engine is a Linux datacenter engine and belongs in a model container on an inference node with GPU containers; this inference node — which has no GPU containers, typically a macOS machine — starts engines as plain node processes and offers %v. Deploy this service to an inference node that runs model containers, or choose one of the engines this node offers" |
| domain.go unknown direct-process engine | E | "…this node starts engines as plain node processes and offers %v. Choose one of those engines, or deploy this service to an inference node that runs model containers" |
| transition.go drain-policy-nil defensive branch | U (defect: domain validation refuses this spec shape first) | same + ". The node's spec validation refuses such a replica, so reaching this point is a defect in the node, not a configuration problem; an error report was generated — contact support with the error report id if it repeats" (reaches `failReplica` → recorder) |
| transition.go boundedCall fallback | E (limit semantics; was bare) | "Inference service replica %q stayed in %s for %.0fs, at its %.0fs limit, so the phase is treated as expired. The previous replica, if any, stayed stopped and nothing was rolled back" |
| replicas.go restart adoption | E (engine died across a node software restart; next revision re-launches) | "the engine process %d did not survive the restart of the inference node's software: %s" ("lifecycle manager" is engineering vocabulary) |
| phase_time_limits.go main limit message | E (wait expired; numbers + safe state) | —  |
| gpu_allocation.go GPU resolution/duplicate/missing | E (next steps already named) | —  |
| drain.go GPU-in-use / drain timeout / sample failure | E | —  |
| probes.go health-check timeouts, engine-exited, probe details | E | — (the package's own equivalents) |
| domain.go spec-validation family (ids required, GPU_MODE_MIG, egress, secrets, mounts, ports, markers, depends_on, model weight directory shape, duplicates) | E (control-plane fix) | — (contract vocabulary) |
| dependencies.go model-weight/image-not-desired | E (control-plane fix) | —  |
| transition.go panic path, no-container-in-runtime, persistence failures, no-hardware-sample wiring defects | U (defects; reach `failReplica` → recorder) | — (complete detail kept) |
| container_adapter.go / direct_process_adapter.go executor messages (pull, launch, stop, defensive invariants) | E for pull/launch/stop (reason + retry); U for defensive invariants | — |

## internal/engines (surfaced as replica failure reasons via transition.go)

| path | E/U | current message |
|---|---|---|
| provider.go vLLM/SGLang refusal reason | E (deployment decision) | "…belongs in a model container on an inference node with GPU containers; this node starts engines as plain node processes, for hosts without GPU containers, chiefly macOS" |
| provider.go "inference engine %s cannot run as a direct process on this inference node: %s" | E | "inference engine %s cannot be started as a plain node process on this inference node: %s" |
| provider.go "unsupported inference engine %q; the direct-process engines registered on this node are %v" | E | "unsupported inference engine %q; the engines this node can start as plain node processes are %v. Choose one of those engines, or deploy this service to an inference node that runs model containers" |

## internal/downloadqueue (surfaces wrapped in modelweights' "Could not reconcile model weight …")

| path | E/U | current message |
|---|---|---|
| store.go open/create/pragma/perm/read errors | E (disk/permission reason given; next revision retries) | same shape with "the model downloads database" (the on-disk `.downloads.sqlite`) instead of "the download queue" |
| store.go "an active download already targets this destination: %s" | E | — (already operator language) |
| store.go "incompatible downloader database; delete it and restart: %w" | E (operator action named) | — |

## internal/containers

All `ExecutorError` messages reach `failReplica` → the wired recorder seam, so
both EXPECTED and UNEXPECTED replica failures generate an error report and
carry its id. The Docker-probe and verification messages surface through node
status/`doctor` diagnostics, not replica failures.

| path | E/U | current message |
|---|---|---|
| materialization.go (wraps into executor.go → docker-call-failed) | **E** (wait for the image; retries with next deployment) | "no verified copy of model image %q is recorded on this node yet; wait for the model image to finish downloading — the replica starts again with the next deployment" ("pinned image reference" is forbidden internal vocabulary) |
| executor.go | E | "…could not prepare to start its containers: %s" (drops Go-invented "container plan" jargon) |
| executor.go | E | "…could not list this replica's leftover networks before starting: %s" |
| executor.go (during start) | **U** (defect: Docker answered a malformed inspect) | "Docker returned a malformed inspect response for container %q during start: the State field is missing or is not an object" (complete technical reason restored) |
| executor.go (inspect path) | U (defect) | "Docker returned a malformed inspect response for container %q: the State field is missing or is not an object" |
| probe.go | E | "…so no GPU reaches a container" (canonical vocabulary: GPU, not accelerator) |
| probe.go | E | "…cannot pass host GPUs through; install Docker Engine" |
| probe.go | n/a (skip detail) | "node reports no GPUs" |
| probe.go | E (deploy on an NVIDIA/AMD node) | "the node reports GPUs from vendor(s) %s, which cannot be passed through to containers (NVIDIA and AMD GPUs are supported); deploy this service to a node with NVIDIA or AMD GPUs" |
| gpu.go (surfaces via adapter → docker-call-failed) | E (deploy on an NVIDIA/AMD node) | "GPUs from vendor(s) %v cannot be passed through to containers (NVIDIA and AMD GPUs are supported); deploy this service to a node with NVIDIA or AMD GPUs" |
| engine.go | E (install/start Docker or set the socket path) | "no Docker Engine API socket was found on this inference node; install or start Docker, or set DOCKER_API_SOCKET_PATH to its socket" |
| probe.go docker-probe-failed | U (defect; node degrades to direct-process and reports it) | — |
| probe.go Docker daemon/socket/version/proxy checks | E (start Docker / authorize the service account / upgrade Engine / fix socket setting — each message names its remedy or tried-list) | — |
| verification.go diagnostics family | E (embedded logs/registry detail; re-run) | — |
| executor.go create/start/stop/remove/inspect/logs/port-read messages | E (Docker's own reason carried whole; retries) | — |
| engine.go malformed JSON / missing Id / encode failures | U (defects; raw response kept) | — |
| socket.go trace fragments, "this node connects to unix sockets only" | E (trace names the fix) | — |
| client.go "Docker API %s %s returned HTTP %d: %s" | E/U per underlying status; complete detail kept | — |

Follow-ups flagged (control flow, untouched per the directive): the
probe-result-carrying NodeHello case is wired (`BuildNodeCapabilities` +
the `SetNodeCapabilities` seam). Two items this list once carried are
resolved: the executor's classification is preserved everywhere (pinned by
TestAClassifiedExecutorFailureKeepsItsOwnCodeAndContext), and the
`pinned_image_reference` context key is renamed to `image_reference` — the
spelling the model-images contexts already use — because the error report
page renders context keys verbatim to operators, and "pinned reference" is
engineering vocabulary the operator-surface rules ban.

## internal/managementstream, internal/inferenceapitunnel, internal/errorreports

`internal/errorreports` is clean: every operator-visible string (package
state reasons, PARTIAL reasons, file descriptions, collection notes, the
unclean-shutdown messages) is already operator-appropriate. Writer/launcher failures are UNEXPECTED and logged with
complete redacted detail — the safety net's own breakage is never swallowed.
`internal/managementstream/progress.go` ferries other packages' messages and
adds none of its own.

| path | E/U | current message |
|---|---|---|
| inferenceapitunnel/stream.go | E | "could not send the opening message of the inference API tunnel to the API gateway: %w" ("tunnel hello" is protocol jargon) |
| stream.go | E | "the API gateway closed the connection before completing the inference API tunnel handshake: %w" |
| stream.go | E | "the API gateway's first message was not the welcome the inference API tunnel handshake requires" |
| stream.go | E | "the inference API tunnel connection ended: %w" ("stream" is engineering vocabulary) |
| stream.go | E | "Request body exceeds the %d-byte inference API tunnel limit" (canonical naming) |
| errorreports/writer.go (file description on the control-plane detail page) | n/a (description) | "Full stack trace of the failing goroutine, redacted" (Go frames carry no locals; a description must not advertise contents the file cannot contain) |
| stream.go unknown-request errors, not-routable, route-ack-missing | U (protocol defects) / E (transient, retryable) | —  |
| tunnel.go "The control plane disabled the API gateway connection" | E | — |
| errorreports: triggers/launcher/collect/eviction/start_marker/rings families | U (defects; complete redacted detail; PARTIAL reasons reach the operator) / E (eviction cap reason, Docker-unreachable evidence note) | — |

Resolved in `internal/managementstream/client.go` since the flags were
written (each item names its fix):
- `stale-desired-state-revision` is EXPECTED
  (a benign race: the control plane sent an older revision; no node
  action).
- progress.go's observation-failure path logs redacted detail and records
  the unexpected-exception error report with one-report-per-streak
  coalescing.
- The tunnel run loop's connection-status FAILED detail is wired and
  `codeConnectionFailed` is used (inferenceapitunnel/run.go); a served
  connection's end also resets the reconnect backoff.

## Recorder seams added

`internal/modelweights/reconciler.go`:

```go
func (r *Reconciler) SetErrorReportRecorder(recorder func(code, message string, retryable bool, context map[string]string) string)
```

Fires (1) on a terminal `failed` download job, once per job id — a job that
leaves `failed` and fails again is a new terminal failure — with context
`model_weight_directory`, `provider`, `destination`; and (2) once
per model weight for the downloader-did-not-start defect (coalesced until
`SetQueue` attaches a downloader). Called outside the reconciler mutex.

`internal/modelimages/reconciler.go`:

```go
func (r *Reconciler) SetErrorReportRecorder(recorder func(code, message string, retryable bool, context map[string]string) string)
```

Fires on a terminal pull failure (pull error, image missing after a
successful pull, digest mismatch), once per image and revision episode —
coalesced until the pull succeeds or a NEWER revision retries it — with
context `model_image_id`, `image_reference`, `expected_digest`. Called outside
the reconciler mutex.

Both follow the landed replica seam
(`internal/reconciliation/transition.go` `SetErrorReportRecorder`).

## The composition root's two wiring points (cmd/onprem-ai-node)

In `cmd/onprem-ai-node/error_report_wiring.go`, next to `bindReplicaErrorReports`:

```go
modelWeightReconciler.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
	involved := map[string]string{
		"model_weight_directory": errorContext["model_weight_directory"],
		"provider":               errorContext["provider"],
	}
	return errorreports.RecordReconciliationFailure(ctx, errorreports.ReconciliationFailure{
		Domain:            errorreports.DomainModelWeights,
		Operation:         "reconcile model weight download",
		Error:             errorreports.ErrorDetail{Code: code, Message: message, Retryable: retryable, Context: errorContext},
		InvolvedObjectIDs: involved,
	})
})

modelImageReconciler.SetErrorReportRecorder(func(code, message string, retryable bool, errorContext map[string]string) string {
	involved := map[string]string{
		"model_image_id":   errorContext["model_image_id"],
		"image_reference": errorContext["image_reference"],
	}
	return errorreports.RecordReconciliationFailure(ctx, errorreports.ReconciliationFailure{
		Domain:            errorreports.DomainModelImages,
		Operation:         "reconcile model image pull",
		Error:             errorreports.ErrorDetail{Code: code, Message: message, Retryable: retryable, Context: errorContext},
		InvolvedObjectIDs: involved,
	})
})
```

## Control-flow observations

Resolved since they were first reported:
- `failTransitionError` preserves a classified executor error's own code
  and context; only a failure nobody classified keeps the reconciler's
  code.
- `VerifyDockerContainers` has production callers (`onprem-ai-node doctor
  --verify-containers` and the node's startup path).
- The tunnel run loop / connection-status FAILED detail is wired
  (`codeConnectionFailed` used).

Still open (tracked on the reconciliation ticket):
- Restart-adoption failures bypass `failReplica`, so they carry no error
  report id.
- Sibling-spec parse errors pass through bare, without the replica id and
  revision.
- `observe.go`'s "Unknown download job state" produces no error report.
