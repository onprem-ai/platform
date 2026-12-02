#!/usr/bin/env bash
# Render the part of the management contract that never breaks, one line per fact,
# from a buf image in JSON (`buf build -o image.json`). check.sh compares the result
# with never-breaking.txt, and any difference, additions included, fails the build.
#
# What never breaks (docs/architecture/inference-mesh-connectivity.md, Version
# compatibility) is what an older inference node needs to connect, report, and take
# its software update from a newer control plane:
#
#   - the hello messages: NodeHello and ControlHello, every field and reservation,
#     and the payload fields that carry them;
#   - the connection status reports: ConnectionStatus, ConnectionKind,
#     ConnectionPhase, and the NodeEvent field that carries them;
#   - the pin-only desired state: DesiredState's inference_node_id,
#     desired_state_revision, lifecycle_manager_release and
#     lifecycle_manager_release_only, the payload field that carries it, and
#     LifecycleManagerReleaseSpec;
#   - the software update notices: SoftwareUpdateNotice and its NodeEvent field;
#   - the Connect method of InferenceManagementService and its message types.
#
# A field of these messages whose type is another message pins the type's name, not
# that message: NodeHello.capabilities stays NodeCapabilities, while NodeCapabilities
# itself grows like any other message (an older reader skips what it does not know).
#
# Changing the list. The list is the promise that every inference node ever released
# can still update; a change to it, even an added field, needs a human's explicit
# approval in the conversation, because the change ships to nodes that cannot read it.
# Once approved: make the change in contracts/proto, run
#   .dev-runtime/toolchains/buf/<version>/buf build contracts/proto \
#     --config '{"version":"v1"}' -o /tmp/image.json
#   contracts/compatibility/never-breaking.sh /tmp/image.json \
#     > contracts/compatibility/never-breaking.txt
# and name the approval in the commit body.

set -Eeuo pipefail

image="${1:?usage: never-breaking.sh IMAGE_JSON}"

jq -r '
  def package_prefix: ".onprem_ai.platform.v1.";
  def short: if . == null then "" else sub("^\\.onprem_ai\\.platform\\.v1\\."; "") end;
  def field_line($message):
    "message \($message) field \(.number) \(.name) \(.label) \(.type)"
    + (if .typeName then " " + (.typeName | short) else "" end)
    + " json=\(.jsonName)"
    + (if .oneofIndex != null then " oneof=\(.oneofIndex)" else "" end);
  def reserved_lines($message):
    ((.reservedRange // [])[] | "message \($message) reserved \(.start)-\(.end - 1)"),
    ((.reservedName // [])[] | "message \($message) reserved name \(.)");
  def whole($message):
    .messageType[]? | select(.name == $message)
    | ((.field // [])[] | field_line($message)), reserved_lines($message);
  def some($message; $numbers):
    .messageType[]? | select(.name == $message)
    | (.field // [])[] | select(.number as $n | $numbers | index($n)) | field_line($message);
  def enumeration($name):
    .enumType[]? | select(.name == $name)
    | (.value[] | "enum \($name) value \(.number) \(.name)"),
      ((.reservedRange // [])[] | "enum \($name) reserved \(.start)-\(.end)"),
      ((.reservedName // [])[] | "enum \($name) reserved name \(.)");
  def method($service; $method):
    .service[]? | select(.name == $service) | .method[] | select(.name == $method)
    | "service \($service) method \($method) \(.inputType | short) -> \(.outputType | short)"
      + " client_streaming=\(.clientStreaming // false) server_streaming=\(.serverStreaming // false)";

  .file[] | select(.name == "onprem_ai/platform/v1/inference_management.proto")
  | "package \(.package)",
    method("InferenceManagementService"; "Connect"),
    some("InferenceNodeMessage"; [10, 13]),
    some("ControlPlaneMessage"; [10, 11]),
    whole("NodeHello"),
    whole("ControlHello"),
    some("NodeEvent"; [12, 15]),
    whole("ConnectionStatus"),
    enumeration("ConnectionKind"),
    enumeration("ConnectionPhase"),
    some("DesiredState"; [1, 2, 16, 17]),
    whole("LifecycleManagerReleaseSpec"),
    whole("SoftwareUpdateNotice")
' "$image"
