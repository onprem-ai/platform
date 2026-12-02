# Contracts

Contracts between the control plane and inference plane:

- `proto/onprem_ai/platform/v1/inference_management.proto`: outbound gRPC management stream.
- `management.md`: handshake, desired-state, snapshot, error report, ordering, and recovery semantics.
- `proto/onprem_ai/platform/v1/bytestream.proto`: vendored Google ByteStream API, the inference node file transfer (`file-transfer.md`, provenance in `proto/onprem_ai/platform/v1/BYTESTREAM_VENDORED.md`).
- `proto/onprem_ai/platform/v1/inference_api_tunnel.proto`: outbound gRPC reverse tunnel for inference traffic.
- `openapi/`: public OpenAI- and Anthropic-compatible HTTP routes.
- `deployment-plans/compose-subset-conformance.yaml`: the AI Deploy Compose subset as cases both the control plane's plan validator and the inference node's plan translator must accept or refuse alike.
- `metrics.md`: authoritative inference-node metrics and local `vmagent` lifecycle contract.
- `inference-node-transport.md`: how every connection between an inference node and the control plane is carried (WebSocket on the inference port, inner TLS 1.3 with the node certificate); `transport/go` is the implementation both planes run.

Management, file transfer, inference, and historical metrics use separate connections. The historical metrics path uses lifecycle-manager-owned `vmagent` on each inference node to push to VictoriaMetrics; the control plane does not scrape inference nodes. The observability division of work — the inference node produces signals; the control plane judges, records, and notifies — is defined in [`docs/architecture/metrics-and-observability.md`](../docs/architecture/metrics-and-observability.md).

## Generation

`gen/generate.sh {go|python} [--check]` regenerates the bindings under `gen/` from the canonical proto sources with pinned tools: Go 1.27.1, protoc 36.1, protoc-gen-go v1.36.12, protoc-gen-go-grpc v1.6.2, and Python via the script's own pinned `grpcio-tools`. `--check` regenerates into a temporary directory and compares every committed copy — the shared trees and the wheel-packaging components' Python copies — failing with the names of any stale files; CI runs it for both languages so a half-done regeneration cannot land. The Go bindings are their own module (`gen/go`); the vendored ByteStream proto is generated into `gen/go/google/bytestream` rather than taking an external module dependency, mirroring the Python bindings' keep-it-in-our-namespace decision.
