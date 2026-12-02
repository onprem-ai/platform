# Vendored: Envoy external processing protos

The API gateway asks the llm-d router's endpoint picker which replica serves a request
(`planes/control/api-gateway/api_gateway/endpoint_picker.py`). The endpoint picker speaks
the [Endpoint Picker Protocol](https://github.com/kubernetes-sigs/gateway-api-inference-extension/tree/main/docs/proposals/004-endpoint-picker-protocol),
which is Envoy's external processing service, `envoy.service.ext_proc.v3.ExternalProcessor`.
The gateway is the proxy side of that protocol, so it needs the service's messages.

This directory holds `envoy/service/ext_proc/v3/external_processor.proto` and every file it
imports (the imports of the `google/protobuf` well-known types come with `protobuf`
itself), each one byte-identical to its upstream copy:

| Files | Upstream | Revision |
|---|---|---|
| `envoy/**` | https://github.com/envoyproxy/envoy, `api/` | tag `v1.36.2` (2025-10-17) |
| `udpa/**`, `xds/**` | https://github.com/cncf/xds | commit `2ac532fd44436293585084f8d94c6bdb17835af0`, the revision Envoy v1.36.2 pins |
| `validate/validate.proto` | https://github.com/bufbuild/protoc-gen-validate | tag `v1.0.4`, the revision Envoy v1.36.2 pins |

All three are Apache License 2.0; each file keeps its own header.

SHA-256 of each file:

```text
bc72a2deefc60cacdb0f49380e1c92028078e219b02993d6772e2854a8929b36  envoy/annotations/deprecation.proto
66a3ca309d0bafd522bab271cadb68c7aeaa66570e980e037a13f913a030d4b2  envoy/config/core/v3/address.proto
f347a6a36616ea6735ff031b546d10cc79aaae17da3a60e8174479c7f75ac53e  envoy/config/core/v3/backoff.proto
531b3c33b6f14fa76b16040df61975aa37bf07a34852d3dd12e80a159821e06f  envoy/config/core/v3/base.proto
860106c686cab11106159f462243ce4009cbc405f197df7df8ab423af71a82a7  envoy/config/core/v3/extension.proto
ef5c59234f0be07a23327d695afc65435ef5052941a63184795b0d300fccf1e6  envoy/config/core/v3/http_uri.proto
91333eab21e091b64e46f66ed7bb5b9b92c912c48c5113d46098dd31458fa3c2  envoy/config/core/v3/socket_option.proto
fc2a5eef5249d5bd86808eab50141b756b8921270f62ea08f12435393a829bd5  envoy/extensions/filters/http/ext_proc/v3/processing_mode.proto
b3925fc00d1dcb788d1c181fcd30ecc4792b23cd3012d3dbdc9315711ee3e44b  envoy/service/ext_proc/v3/external_processor.proto
d46c670810e539fabf6c8204d9a33dd135f092ef5896d6c37193999e38a3952c  envoy/type/v3/http_status.proto
b5b5ea7f6264f465ce4b398601e855b62395e3c83e4bb7e0d9d4ebae788210ca  envoy/type/v3/percent.proto
71cc18d6cbbccd0e3a027d3499bbdbe0a7e74cdf125565f36843736027cc8cc5  envoy/type/v3/semantic_version.proto
4fb5c329d0ac560e0c127b2f2d3368fb2038d093961202dba8700fd4f1308a86  udpa/annotations/migrate.proto
038771f31b67fc4d5be4b41eb08e5846bd4e972d3aa73674097706a8aac9e697  udpa/annotations/status.proto
d53f268b4a2b69a6067ff06a43486fb2a2a0d65a3405d3cf43e82192818e2d27  udpa/annotations/versioning.proto
68c9625ebe0668605a37670db1759ceb03864bc07c52eee919b049347cbc018c  validate/validate.proto
0145b2d9437ace6c1201453cd57d44c96e2e89894e502c2d869e8ee2b59b8c19  xds/annotations/v3/status.proto
912801a580c04553d75a0099d16206a668dd609277c860b6d05d86f8cbddc11c  xds/core/v3/context_params.proto
```

These protos are not part of this platform's contract: they live here rather than under
`contracts/proto`, so the compatibility check (`contracts/compatibility/check.sh`) judges
only our own messages, and nothing in them is ours to change. `contracts/gen/generate.sh
python` generates their Python bindings straight into the API gateway's tree
(`planes/control/api-gateway/{envoy,udpa,validate,xds}`), the one component that uses them,
and `--check` compares that copy with a fresh run like every other binding.

Never edit the files. To update them, replace the whole set with the closure of a newer
`external_processor.proto` at one Envoy tag and the `cncf/xds` and `protoc-gen-validate`
revisions that tag pins, change the table and the digests here, and regenerate.

The generated modules are top-level packages (`envoy`, `udpa`, `validate`, `xds`), the
import paths protoc writes for these files. The gateway installs no package of those
names (the `xds-protos` distribution would ship the same modules); if a dependency ever
brings one, protobuf refuses the duplicate symbols at import time, and the fix is to drop
this copy in favour of that package, not to rename around it.
