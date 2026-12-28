"""Puts small models on the machines, with a history, through the control plane's API:

    API_KEY=... python3 models.py PORT STATE

State models: `small-chat` runs with two replicas on the CPU. A version of its profile with too little memory
stopped it for a minute, until somebody went back to the version before. A newer version waits in
the catalog. Two more models are downloaded, and nothing uses them. Prints an API gateway key.

State overbooked: three models that together need more RAM than the inference node has. Each one
fits alone, and the kernel stops one or another of them.

State does-not-start: two models that fail at their start. Their start script says "most likely out
of memory" at every failure. That is right for one, whose memory limit is too low, and wrong for the
other, whose command has a mistyped option.
"""

import json
import os
import ssl
import sys
import time
import urllib.error
import urllib.request
import uuid
from collections.abc import Callable
from typing import Any

PORT, KEY = sys.argv[1], os.environ["API_KEY"]
IMAGE = "ghcr.io/ggml-org/llama.cpp:server@sha256:997afcc08f53e946733e60c3677171103c47cd0d588b68375f30eca3978a5647"
OUTAGE_SECONDS = 75
# Each needs about 1 GiB of the machine's 2.9: its cache for this context is filled at the start.
OVERBOOKED = ("assistant", "translator", "summarizer")
OVERBOOKED_CONTEXT = 40960
OVERBOOKED_BYTES = 1280 << 20

START_SCRIPT = """entrypoint: ["/bin/sh", "-c"]
    command: ["/app/llama-server --model /models/SmolLM2-135M-Instruct-Q4_K_M.gguf --alias {name} {context_option} 2048 --load-mode none --threads 1 --parallel 1 --host 0.0.0.0 --port 8080 || {{ echo 'ERROR: the engine ended, most likely out of memory'; exit 1; }}"]"""

MARKER = """$schema: https://schemas.onprem.ai/ai-deploy-profiles/v1/ai-deploy.schema.json
display:
  name: SmolLM2 135M {quantization}
  short_description: A very small chat model that runs on the CPU.
  maturity: stable
  author: company-models
hardware:
  cpu:
    architecture: amd64
  memory:
    host_bytes: {booked}
runtime:
  engine: llama.cpp
  compose: compose.yaml
api:
  routing_model_id: {name}
  openai:
    container: inference
    port: 8080
    openapi: https://raw.githubusercontent.com/openai/openai-openapi/38170fdddbb6a1813eae6c6587ee17cf2987185b/openapi.yaml
    endpoints:
    - POST /v1/chat/completions
    - GET /v1/models
    smoke_test:
      request:
        headers: {{}}
        body:
          messages:
          - role: user
            content: say hello in one word
          max_tokens: 4
          temperature: 0
          stream: false
      expect:
        status: 200
model:
  creator: Hugging Face
  homepage: https://huggingface.co/HuggingFaceTB/SmolLM2-135M-Instruct
  parameter_count: 135000000
  mixture_of_experts: false
  weights_disk_size_bytes: {size}
  license:
    expression: Apache-2.0
    name: Apache License 2.0
    url: https://www.apache.org/licenses/LICENSE-2.0.txt
  format: gguf
  quantization: {quantization}
  capabilities:
    input: [text]
    output: [text]
    max_context_length: {context}
  weights:
    main:
      provider: huggingface
      repository: bartowski/SmolLM2-135M-Instruct-GGUF
      revision: 09816acd5d99df7be770d85ea30822623dab342c
      files:
      - SmolLM2-135M-Instruct-{quantization}.gguf
"""

COMPOSE = """services:
  inference:
    image: {image}
    command: ["--model", "/models/SmolLM2-135M-Instruct-{quantization}.gguf", "--alias", "{name}", "--ctx-size", "{context}", "--load-mode", "none", "--threads", "1", "--parallel", "1", "--host", "0.0.0.0", "--port", "8080"]
    volumes:
      - model:/models:ro
    expose:
      - "8080"
    healthcheck:
      test: ["CMD", "curl", "--fail", "http://127.0.0.1:8080/health"]
      interval: 5s
      timeout: 5s
    deploy:
      resources:
        reservations:
          cpus: '0.1'
          memory: {memory}
        limits:
          cpus: '1'
          memory: {memory}
volumes:
  model:
    x-ai-deploy:
      weights: main
"""


def call(path: str, body: dict[str, Any] | None = None) -> Any:
    request = urllib.request.Request(
        f"https://127.0.0.1:{PORT}/api/v1/{path}",
        data=None if body is None else json.dumps(body).encode(),
        headers={"Authorization": f"Bearer {KEY}", "Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(
            request, context=ssl._create_unverified_context(), timeout=90
        ) as answer:
            return json.loads(answer.read())
    except urllib.error.HTTPError as error:
        raise SystemExit(f"{path} answered {error.code}: {error.read().decode()[:600]}") from error


def profile(
    name: str, quantization: str, size: int, context: int = 2048, memory: str = "512M", booked: int = 512 << 20
) -> list[dict[str, str]]:
    values = {"name": name, "quantization": quantization, "size": size, "context": context, "memory": memory, "booked": booked, "image": IMAGE}  # fmt: skip
    return [
        {"path": f"{name}/ai-deploy.yaml", "content": MARKER.format(**values)},
        {"path": f"{name}/compose.yaml", "content": COMPOSE.format(**values)},
    ]


def small_chat(**changed: Any) -> list[dict[str, str]]:
    return profile("small-chat", "Q4_K_M", 105454432, **changed)


def until(what: str, true: Callable[[], bool], seconds: float = 120) -> None:
    deadline = time.monotonic() + seconds
    while not true():
        if time.monotonic() > deadline:
            raise SystemExit(f"not within {seconds} seconds: {what}")
        time.sleep(1)


def with_start_script(name: str, context_option: str, memory: str) -> list[dict[str, str]]:
    marker, compose = profile(name, "Q4_K_M", 105454432, memory=memory)
    lines = compose["content"].splitlines()
    (at,) = [number for number, line in enumerate(lines) if line.lstrip().startswith("command:")]
    lines[at] = "    " + START_SCRIPT.format(name=name, context_option=context_option)
    return [marker, {**compose, "content": "\n".join(lines) + "\n"}]


def service() -> dict[str, Any]:
    (only,) = call("inference-services/overview")["inference_services"]
    return only


def stages() -> list[str]:
    return [replica["deploy_stage"] for replica in service()["replicas"]]


def serves() -> bool:
    replicas = service()["replicas"]
    if any(r["deploy_stage"] == "FAILED" and not r["removal_requested_at"] for r in replicas):
        raise SystemExit(f"small-chat does not start: {replicas}")
    return [r["deploy_stage"] for r in replicas] == ["SERVING"] * 2


def current(catalog_id: str) -> str:
    catalogs = call("model-catalog/catalogs/list")["model_catalogs"]
    (revision,) = [
        one["current_model_catalog_revision_id"] for one in catalogs if one["model_catalog_id"] == catalog_id
    ]
    return revision or ""


def commit(catalog_id: str, message: str, files: list[dict[str, str]]) -> str:
    before = current(catalog_id)
    call("model-catalog/catalogs/files/commit", {"model_catalog_id": catalog_id, "base_model_catalog_revision_id": before or None, "write_files": files, "message": message})  # fmt: skip
    until(message, lambda: current(catalog_id) != before)
    return current(catalog_id)


def new_catalog() -> str:
    catalog = call("model-catalog/catalogs/add", {"name": "company-models"})
    return catalog.get("model_catalog", catalog)["model_catalog_id"]


def deploy(catalog_id: str, name: str, replicas: list[dict[str, Any]]) -> None:
    call("inference-services/deploy", {"deploy_request_id": str(uuid.uuid4()), "model_catalog_id": catalog_id, "deploy_profile_path": name, "replicas": replicas})  # fmt: skip


def overbooked() -> None:
    catalog_id = new_catalog()
    commit(catalog_id, "Add three models", [f for name in OVERBOOKED for f in profile(name, "Q4_K_M", 105454432, OVERBOOKED_CONTEXT, "1280M", OVERBOOKED_BYTES)])  # fmt: skip
    (node,) = call("inference-nodes/overview")["inference_nodes"]

    def serving() -> int:
        services = call("inference-services/overview")["inference_services"]
        return sum(r["deploy_stage"] == "SERVING" for one in services for r in one["replicas"])

    for count, name in enumerate(OVERBOOKED):
        # Only a model that served is started again after a failure.
        until("the models before it serve", lambda count=count: serving() == count)
        deploy(catalog_id, name, [{"inference_node_id": node["inference_node_id"], "gpu_uuids": []}])

    def failed() -> set[str]:
        found = call("inference-services/replica-events/list", {"page_size": 1000})["inference_service_replica_events"]  # fmt: skip
        return {one["inference_service_id"] for one in found if (one["phase_to"] or "").endswith("_FAILED")}

    until("the kernel stopped two of the three models", lambda: len(failed()) > 1, 300)


def does_not_start() -> None:
    catalog_id = new_catalog()
    commit(catalog_id, "Add two models", [*with_start_script("assistant", "--ctx-sise", "512M"), *with_start_script("translator", "--ctx-size", "64M")])  # fmt: skip
    (node,) = call("inference-nodes/overview")["inference_nodes"]
    for name in ("assistant", "translator"):
        deploy(catalog_id, name, [{"inference_node_id": node["inference_node_id"], "gpu_uuids": []}])

    def both_failed() -> bool:
        services = call("inference-services/overview")["inference_services"]
        return [r["deploy_stage"] for one in services for r in one["replicas"]] == ["FAILED"] * 2

    until("both models failed", both_failed, 240)


def with_history() -> None:
    catalog_id = new_catalog()
    unused = [("small-chat-q8", "Q8_0", 144811360), ("small-chat-f16", "f16", 270885952)]
    first = commit(catalog_id, "Add three small chat models", [*small_chat(), *(f for one in unused for f in profile(*one))])  # fmt: skip
    (node,) = call("inference-nodes/overview")["inference_nodes"]
    node_id = node["inference_node_id"]
    replicas = [{"inference_node_id": node_id, "gpu_uuids": []}] * 2
    deploy(catalog_id, "small-chat", replicas)
    for name, *_ in unused:
        call("inference-nodes/model-artifacts/request-download", {"inference_node_id": node_id, "model_catalog_id": catalog_id, "deploy_profile_path": name})  # fmt: skip
    until("small-chat serves", serves, 180)
    print(call("api-gateway/keys/create", {"name": "chat-app"})["key"], flush=True)

    listed = f"inference-nodes/model-artifacts/list?inference_node_id={node_id}"
    until("three models are downloaded", lambda: [w["display_state"]["kind"] for w in call(listed)["model_weights_by_id"].values()] == ["downloaded"] * 3)  # fmt: skip
    # Requests before the outage, so its beginning shows.
    time.sleep(20)

    service_id = service()["inference_service_id"]
    commit(catalog_id, "small-chat: use less memory", small_chat(memory="64M"))
    call("inference-services/redeploy", {"inference_service_id": service_id})
    time.sleep(OUTAGE_SECONDS)
    if "SERVING" in stages():
        raise SystemExit("small-chat runs with 64 MB: there was no outage")
    call("inference-services/redeploy", {"inference_service_id": service_id, "model_catalog_revision_id": first})  # fmt: skip
    until("small-chat serves again", serves)
    commit(catalog_id, "small-chat: context of 4,096 tokens, 512 MB of memory again", small_chat(context=4096))


if __name__ == "__main__":
    {"models": with_history, "overbooked": overbooked, "does-not-start": does_not_start}[sys.argv[2]]()
