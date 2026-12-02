"""Every vLLM chat profile in the deploy profile fixtures states prefix caching, on or off.

Prefix caching decides whether a repeated system prompt, a conversation's earlier turns
or an agent's instructions are read again on every request, and whether the API
gateway's prefix-aware routing can help a model at all. vLLM's default for it has
changed between versions (hybrid models -- linear attention or Mamba layers mixed with
full attention -- were left without it before vLLM 0.31), and a profile that leaves it
to the default silently changes behaviour when its engine image changes. That is how
Qwen3.8 27B ran without it (#183).

So a profile whose engine is vLLM and whose API answers chat or completions requests
says which it wants, in its compose command: ``--enable-prefix-caching`` or
``--no-enable-prefix-caching``. An image whose own launcher passes the flag (the
profile's command names the launcher, not vLLM) says so in a ``# prefix-caching: on``
or ``# prefix-caching: off`` comment naming where it is set. Pooling models (embeddings,
``--runner pooling``) are not chat models and are left to vLLM, which decides by their
pooling type.

SGLang (radix cache on unless ``--disable-radix-cache``) and llama.cpp (prompt cache per
slot, on by default) have no positive flag to state, and are not checked here.
"""

from __future__ import annotations

import re
from pathlib import Path

import pytest
import yaml
from tests.control_plane.catalog_test_support import DEPLOY_PROFILE_FIXTURES

CATALOG_DIRECTORY = DEPLOY_PROFILE_FIXTURES

CHAT_ENDPOINTS = ("/v1/chat/completions", "/v1/completions", "/v1/messages")
STATED = re.compile(r"--(?:no-)?enable-prefix-caching\b")
STATED_BY_LAUNCHER = re.compile(r"#\s*prefix-caching:\s*(?:on|off)\b")


def _vllm_chat_profiles() -> list[Path]:
    profiles = []
    for marker in sorted(CATALOG_DIRECTORY.glob("*/*/ai-deploy.yaml")):
        document = yaml.safe_load(marker.read_text(encoding="utf-8"))
        runtime = document.get("runtime") or {}
        if runtime.get("engine") != "vllm":
            continue
        apis = document.get("api") or {}
        endpoints = [
            endpoint
            for api in (apis.get("openai"), apis.get("anthropic"), *(apis.get("passthrough") or []))
            if api is not None
            for endpoint in api.get("endpoints") or []
        ]
        if not any(endpoint.endswith(path) for endpoint in endpoints for path in CHAT_ENDPOINTS):
            continue
        compose = marker.parent / runtime.get("file", "compose.yaml")
        if "--runner pooling" in compose.read_text(encoding="utf-8"):
            continue
        profiles.append(marker.parent)
    return profiles


def test_there_are_vllm_chat_profiles_to_guard() -> None:
    assert len(_vllm_chat_profiles()) >= 20


@pytest.mark.parametrize(
    "profile",
    _vllm_chat_profiles(),
    ids=lambda path: f"{path.parent.name}/{path.name}",
)
def test_every_vllm_chat_profile_states_prefix_caching(profile: Path) -> None:
    document = yaml.safe_load((profile / "ai-deploy.yaml").read_text(encoding="utf-8"))
    compose = (profile / (document["runtime"].get("file", "compose.yaml"))).read_text(
        encoding="utf-8"
    )
    assert STATED.search(compose) or STATED_BY_LAUNCHER.search(compose), (
        f"{profile.parent.name}/{profile.name} leaves prefix caching to vLLM's default, "
        "which differs between vLLM versions and model architectures. Add "
        "--enable-prefix-caching to the engine command (or --no-enable-prefix-caching "
        "with a comment saying why); for an image whose launcher sets it, a "
        "'# prefix-caching: on' comment naming where."
    )


def test_a_profile_states_prefix_caching_only_once() -> None:
    """Both flags in one command would leave the answer to argument order."""
    for profile in _vllm_chat_profiles():
        compose = (profile / "compose.yaml").read_text(encoding="utf-8")
        assert len(STATED.findall(compose)) <= 1, f"{profile.name} states it twice"
