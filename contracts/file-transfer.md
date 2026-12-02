# Inference node file transfer

Files move between an inference node and the control plane over Google's ByteStream API,
vendored byte-identical as `proto/onprem_ai/platform/v1/bytestream.proto` (see
`proto/onprem_ai/platform/v1/BYTESTREAM_VENDORED.md` for provenance). The management stream
carries only the request and the completion (`FileTransferRequest`, `FileTransferCompleted`
in `inference_management.proto`); the bytes take their own gRPC streams.

## Roles

- The control-plane backend hosts the `google.bytestream.ByteStream` server on the same
  endpoint as `InferenceManagementService`. It is a separate logical connection: bulk bytes
  never delay desired state or telemetry. The inference node reaches it the way it
  reaches the management stream: TLS 1.3 to the control-plane machine's inference port,
  with its inference node certificate; the edge proxy terminates TLS, routes the path
  `/google.bytestream.ByteStream/` to the control-plane backend instance, and forwards the
  verified certificate in the `x-inference-node-certificate` metadata. Every call is
  authenticated by that certificate, and a node reads and writes only its own transfers.
- The inference node is always the gRPC client, so the outbound-only rule of the
  architecture holds. It uploads with `Write`, downloads with `Read`, and resumes an
  interrupted upload from the `committed_size` returned by `QueryWriteStatus`.

## Resource names

Paths, owned by the control plane:

- `inference-nodes/<inference_node_id>/error-reports/<error_report_id>/package.zip`: an
  error report package written on that node (direction node to control plane).
- `inference-nodes/<inference_node_id>/deployment-plans/<deployment_plan_digest>/<relative_path>`:
  one file of a deployment plan desired on that node (direction control plane to node),
  `<relative_path>` as listed in the replica's `DeploymentPlanReference`.
- `inference-nodes/<inference_node_id>/console-log-archives/<console_log_stream_id>/console.log`:
  the full log file of one finished console log stream written on that node -- the
  redacted lines, ANSI stripped, uploaded as they are (direction node to control plane;
  see `management.md`, "Console log streams").

A new kind of file is a new path; the contract does not change.

## Flow of one transfer

1. The control plane sends `FileTransferRequest` with a fresh `file_transfer_id`, the
   `direction`, the `resource_name` and a `deadline`; for `CONTROL_PLANE_TO_INFERENCE_NODE`
   also the file's `expected_size_bytes` and `expected_sha256`.
2. For `INFERENCE_NODE_TO_CONTROL_PLANE` the node opens `Write` and streams the file in
   chunks of 256 KiB to 1 MiB, `finish_write` on the last one. After a dropped connection
   it calls `QueryWriteStatus` and continues from `committed_size`. For
   `CONTROL_PLANE_TO_INFERENCE_NODE` it opens `Read`, `read_offset` at the bytes it
   already holds.
3. The node sends `FileTransferCompleted` with `byte_size` and the hex `sha256` of the
   whole file, or with `error` when it could not complete: unknown resource, evicted
   package, unsupported direction. The receiving side verifies the digest: the control
   plane verifies it for an upload; for a download the node compares size and digest
   against `expected_size_bytes` and `expected_sha256` and keeps nothing that differs.
4. A transfer that has not completed by `deadline` is failed by the control plane and the
   operator is told why.

## Authorization

The open transfer is the capability. The control plane accepts a `Write` or a
`QueryWriteStatus` only when all four hold: the `resource_name` parses; a transfer for it
is open on the control-plane backend instance that receives the call, so its
`file_transfer_id` was minted there by `retrieve-package`; that transfer's `deadline` has
not passed; and the inference node the resource names holds a connection to the control
plane on that same backend instance. Anything else is refused with a complete reason --
`INVALID_ARGUMENT` for a name that is not a resource name, `NOT_FOUND` for a resource no
transfer is open for, `DEADLINE_EXCEEDED` past the deadline, `PERMISSION_DENIED` for a
node that is not connected there. A transfer therefore belongs to one backend instance:
the one holding the node's connection, which is also the one the node dials for the bytes
and the one the completion reaches.

A `Read` of a deployment plan file is authorized the same way: the backend instance
holding the node's connection sent the `FileTransferRequest` for that file after the
node's snapshot showed it lacks the plan, and the transfer's deadline has not passed.
Past the deadline the transfer is gone, so a late `Read` gets `NOT_FOUND`. A `read_offset`
past the file's size is `OUT_OF_RANGE`, a negative `read_limit` `INVALID_ARGUMENT`, a
stored copy shorter than the plan's index says `DATA_LOSS`, and a store that cannot be
read `UNAVAILABLE`, each with its reason. A delivered file's transfer stays open until its
deadline, so the node can re-read it; a failed one is closed and requested again with the
node's next snapshot. These transfers are held in memory only: after a backend instance
restarts, the node reconnects, reports the plans it holds, and is asked for the rest.

Beyond the four checks, every call is authenticated by the inference node certificate
the edge proxy forwards: a call without it is refused with
`INFERENCE_NODE_CERTIFICATE_MISSING`, a certificate this control plane did not issue, or
of a removed node, is refused as on the management stream, and the transfer's node must
be the certificate's (or the registration an operator confirmed it to be). The `sha256`
in `FileTransferCompleted` is then the check that the bytes are the ones the node hashed.

## Bounds

Several transfers may run concurrently, each its own stream, and one inference node runs
at most 2 at a time. The inference node writes 256 KiB chunks, the smaller end of the
range above. The control plane writes received bytes off its event loop and refuses a
transfer that exceeds 200 MiB -- the size cap on an error report package. It serves a
`Read` in chunks of 256 KiB from object storage. A transfer's `deadline` is 10 minutes
after it was minted; past it the control plane fails an upload, returns the error report
package to the inference node's keeping and shows the operator why, and requests a
deployment plan file again with the node's next snapshot.
