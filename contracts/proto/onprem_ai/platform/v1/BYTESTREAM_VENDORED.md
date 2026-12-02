# Vendored: google/bytestream/bytestream.proto

`bytestream.proto` in this directory is a byte-identical copy of
`google/bytestream/bytestream.proto` from https://github.com/googleapis/googleapis
(Apache License 2.0, header retained in the file), sha256
`961b833f35f4bdc51df4bca017cffdba299893e89762bf8041465560106dd3d6`.

It is the contract of the inference node file transfer (design:
`docs/architecture/error-reports.md`, "Inference node file transfer"): the inference node is always
the gRPC client and uses `Write` to upload a resource to the control plane, `Read` to
download one, and `QueryWriteStatus` to resume an interrupted upload from the committed
offset. The control-plane backend hosts the `google.bytestream.ByteStream` server on the
same TLS endpoint as the management service, as a separate logical connection.

The file lives here rather than under `google/bytestream/` so the generated Python module
is `onprem_ai.platform.v1.bytestream_pb2` inside our existing package and never shadows the
installed `google.protobuf` namespace package. The proto `package google.bytestream;`
statement is untouched, so full names on the wire are the upstream ones.

Never edit the file. To update it, replace it with a newer upstream copy and change the
digest here.

The generated module registers the `google.bytestream.*` symbols in the default descriptor
pool under the file name `onprem_ai/platform/v1/bytestream.proto`. If a dependency ever
ships upstream's own `google/bytestream/bytestream.proto` (for example a future gRPC or
Google Cloud client library), protobuf raises a duplicate-symbol `TypeError` at import time
because both files declare the same `google.bytestream` messages and service. The fix at
that point is to drop this vendored copy in favour of that package, not to rename around it.
