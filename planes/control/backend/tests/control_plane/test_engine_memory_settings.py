"""Every way a compose service can tell its engine a share of GPU memory: what the
checker reads, whether the deploy writes it, and what it reads after the deploy wrote it.

One row per spelling. A new spelling found in a profile is a new row here first.
"""

import pytest
import yaml

from control_plane.ai_deploy_compose import parse_compose_profile
from control_plane.engine_memory_settings import memory_settings
from control_plane.gpu_memory_allocation import (
    deploy_writes_engine_memory_share,
    engine_gpu_memory_fraction,
    unwritable_engine_memory_settings,
    write_engine_memory_share,
)

IMAGE = "vllm/vllm-openai:v1@sha256:" + "2c" * 32
SERVE = "vllm serve /models/model "
WRITTEN = 0.1234


def _compose(
    command: list[str] | None = None,
    *,
    entrypoint: list[str] | None = None,
    environment: dict[str, str] | None = None,
) -> dict:
    service: dict = {
        "image": IMAGE,
        "deploy": {
            "resources": {
                "reservations": {
                    "devices": [{"driver": "nvidia", "count": 1, "capabilities": ["gpu"]}]
                }
            }
        },
    }
    if command is not None:
        service["command"] = command
    if entrypoint is not None:
        service["entrypoint"] = entrypoint
    if environment is not None:
        service["environment"] = environment
    return {"services": {"inference": service}}


def _read(compose: dict) -> float | None:
    return engine_gpu_memory_fraction(parse_compose_profile(yaml.safe_dump(compose).encode(), "test"))


#: (case, compose, the share read, written by the deploy, the text after writing or None)
#: "the text after writing" is the command's last item, or the environment variable for
#: an environment case: what changed must be exactly the value.
CASES = [
    # -- list items ------------------------------------------------------------------
    ("flag and value items", _compose(["serve", "--gpu-memory-utilization", "0.9"]), 0.9, True, "0.1234"),
    ("flag=value item", _compose(["serve", "--gpu-memory-utilization=0.9"]), 0.9, True, "--gpu-memory-utilization=0.1234"),
    ("underscore flag item", _compose(["serve", "--gpu_memory_utilization", "0.9"]), 0.9, True, "0.1234"),
    ("underscore flag=value", _compose(["serve", "--gpu_memory_utilization=0.9"]), 0.9, True, "--gpu_memory_utilization=0.1234"),
    ("in the entrypoint", _compose(entrypoint=["vllm", "serve", "--gpu-memory-utilization", "0.9"]), 0.9, True, None),
    ("leading dot", _compose(["serve", "--gpu-memory-utilization", ".9"]), 0.9, True, "0.1234"),
    ("integer one", _compose(["serve", "--gpu-memory-utilization", "1"]), 1.0, True, "0.1234"),
    ("scientific", _compose(["serve", "--gpu-memory-utilization", "9e-1"]), 0.9, True, "0.1234"),
    ("compose variable item", _compose(["serve", "--gpu-memory-utilization", "${UTIL:-0.9}"]), None, True, "0.1234"),
    ("repeated, last holds", _compose(["serve", "--gpu-memory-utilization", "0.5", "--gpu-memory-utilization", "0.9"]), 0.9, True, "0.1234"),
    ("flag without a value", _compose(["serve", "--gpu-memory-utilization", "--port", "8080"]), None, False, None),
    # -- inside a script ---------------------------------------------------------------
    ("script, space", _compose(["bash", "-c", SERVE + "--gpu-memory-utilization 0.9 --port 8080"]), 0.9, True,
     SERVE + "--gpu-memory-utilization 0.1234 --port 8080"),
    ("script, =", _compose(["bash", "-c", SERVE + "--gpu-memory-utilization=0.9 --port 8080"]), 0.9, True,
     SERVE + "--gpu-memory-utilization=0.1234 --port 8080"),
    ("script, single quotes", _compose(["bash", "-c", SERVE + "--gpu-memory-utilization '0.9'"]), 0.9, True,
     SERVE + "--gpu-memory-utilization 0.1234"),
    ("script, double quotes", _compose(["bash", "-c", SERVE + '--gpu-memory-utilization "0.9"']), 0.9, True,
     SERVE + "--gpu-memory-utilization 0.1234"),
    ("script, line continuation", _compose(["bash", "-c", SERVE + "--gpu-memory-utilization \\\n  0.9 \\\n  --port 8080"]), 0.9, True,
     SERVE + "--gpu-memory-utilization \\\n  0.1234 \\\n  --port 8080"),
    ("script, underscore", _compose(["bash", "-c", SERVE + "--gpu_memory_utilization 0.9"]), 0.9, True,
     SERVE + "--gpu_memory_utilization 0.1234"),
    ("script, $VAR", _compose(["bash", "-c", SERVE + "--gpu-memory-utilization $UTIL --port 8080"], environment={"UTIL": "0.9"}), None, True,
     SERVE + "--gpu-memory-utilization 0.1234 --port 8080"),
    ("script, ${VAR:-default}", _compose(["bash", "-c", SERVE + "--gpu-memory-utilization ${UTIL:-0.9} --port 8080"]), None, True,
     SERVE + "--gpu-memory-utilization 0.1234 --port 8080"),
    ("script, \"$VAR\"", _compose(["bash", "-c", SERVE + '--gpu-memory-utilization "$UTIL"']), None, True,
     SERVE + "--gpu-memory-utilization 0.1234"),
    ("script, $(command)", _compose(["bash", "-c", SERVE + "--gpu-memory-utilization $(python3 -c 'print(0.9)') --port 8080"]), None, True,
     SERVE + "--gpu-memory-utilization 0.1234 --port 8080"),
    ("script, flag=$VAR", _compose(["bash", "-c", SERVE + "--gpu-memory-utilization=${UTIL}"]), None, True,
     SERVE + "--gpu-memory-utilization=0.1234"),
    ("script, inside su -c '...'", _compose(["bash", "-c", "su app -c '" + SERVE + "--gpu-memory-utilization 0.9 --port 8080'"]), 0.9, True,
     "su app -c '" + SERVE + "--gpu-memory-utilization 0.1234 --port 8080'"),
    ("script, repeated, last holds", _compose(["bash", "-c", SERVE + "--gpu-memory-utilization 0.5 --gpu-memory-utilization 0.9"]), 0.9, True,
     SERVE + "--gpu-memory-utilization 0.1234 --gpu-memory-utilization 0.1234"),
    # -- comments ---------------------------------------------------------------------
    ("comment before the flag", _compose(["bash", "-c", "# was --gpu-memory-utilization 0.5\n" + SERVE + "--gpu-memory-utilization 0.9"]), 0.9, True,
     "# was --gpu-memory-utilization 0.5\n" + SERVE + "--gpu-memory-utilization 0.1234"),
    ("comment after the flag", _compose(["bash", "-c", SERVE + "--gpu-memory-utilization 0.9\n# was --gpu-memory-utilization 0.5"]), 0.9, True,
     SERVE + "--gpu-memory-utilization 0.1234\n# was --gpu-memory-utilization 0.5"),
    ("comment at a line's end", _compose(["bash", "-c", SERVE + "--port 8080  # --gpu-memory-utilization 0.5 later\n" + SERVE + "--gpu-memory-utilization 0.9"]), 0.9, True, None),
    ("SGLang flag only in a comment", _compose(["bash", "-c", "# SGLang: --mem-fraction-static 0.8\n" + SERVE + "--gpu-memory-utilization 0.9"]), 0.9, True, None),
    ("a # inside a word is no comment", _compose(["bash", "-c", "echo a#b; " + SERVE + "--gpu-memory-utilization 0.9"]), 0.9, True, None),
    ("a # inside quotes is no comment", _compose(["bash", "-c", "echo '# x'; " + SERVE + "--gpu-memory-utilization 0.9"]), 0.9, True, None),
    # -- config files and code ----------------------------------------------------------
    ("config file key, dash", _compose(["bash", "-c", "cat > /c.yaml <<EOF\nmax-num-seqs: 32\ngpu-memory-utilization: 0.9\nEOF\n" + SERVE + "--config /c.yaml"]), 0.9, True,
     "cat > /c.yaml <<EOF\nmax-num-seqs: 32\ngpu-memory-utilization: 0.1234\nEOF\n" + SERVE + "--config /c.yaml"),
    ("config file key, underscore", _compose(["bash", "-c", "cat > /c.yaml <<EOF\ngpu_memory_utilization: 0.9\nEOF\n" + SERVE + "--config /c.yaml"]), 0.9, True, None),
    ("config file key, indented", _compose(["bash", "-c", "cat > /c.yaml <<EOF\nengine:\n  gpu-memory-utilization: 0.9\nEOF\n" + SERVE + "--config /c.yaml"]), 0.9, True, None),
    ("config file key in a comment", _compose(["bash", "-c", "cat > /c.yaml <<EOF\n# gpu-memory-utilization: 0.5\ngpu-memory-utilization: 0.9\nEOF\n" + SERVE + "--config /c.yaml"]), 0.9, True, None),
    ("config file with an apostrophe", _compose(["bash", "-c", "cat > /c.yaml <<EOF\nnote: it's fine\ngpu-memory-utilization: 0.9\nEOF\n" + SERVE + "--config /c.yaml"]), 0.9, True, None),
    ("JSON mapping", _compose(["bash", "-c", SERVE + "--config-json '{\"gpu_memory_utilization\": 0.9, \"max_num_seqs\": 32}'"]), 0.9, True,
     SERVE + "--config-json '{\"gpu_memory_utilization\": 0.1234, \"max_num_seqs\": 32}'"),
    ("Python keyword, number", _compose(["python3", "-c", "from vllm import LLM; LLM('/m', gpu_memory_utilization=0.9)"]), 0.9, True,
     "from vllm import LLM; LLM('/m', gpu_memory_utilization=0.1234)"),
    ("Python keyword, name", _compose(["python3", "-c", "util = 0.9\nLLM('/m', gpu_memory_utilization=util, max_num_seqs=8)"]), None, True,
     "util = 0.9\nLLM('/m', gpu_memory_utilization=0.1234, max_num_seqs=8)"),
    ("Python keyword, expression", _compose(["python3", "-c", "LLM('/m', gpu_memory_utilization=float(os.environ['U']))"]), None, False, None),
    # -- the environment ------------------------------------------------------------------
    ("GPU_MEMORY_UTILIZATION", _compose(["/serve.sh"], environment={"GPU_MEMORY_UTILIZATION": "0.9"}), 0.9, True, "0.1234"),
    ("a flag in another variable", _compose(["bash", "-c", "vllm serve /m $ENGINE_ARGS"], environment={"ENGINE_ARGS": "--gpu-memory-utilization 0.9 --port 8080"}), 0.9, True,
     "--gpu-memory-utilization 0.1234 --port 8080"),
    ("PyTorch allocator option", _compose(["/serve.sh"], environment={"PYTORCH_CUDA_ALLOC_CONF": "expandable_segments:True,per_process_memory_fraction:0.9"}), 0.9, True,
     "expandable_segments:True,per_process_memory_fraction:0.1234"),
    # -- SGLang: read, never written ----------------------------------------------------------
    ("SGLang flag", _compose(["serve", "--mem-fraction-static", "0.8"]), 0.8, False, None),
    ("SGLang flag in a script", _compose(["bash", "-c", "python3 -m sglang.launch_server --mem-fraction-static 0.8"]), 0.8, False, None),
    ("SGLang underscore", _compose(["serve", "--mem_fraction_static", "0.8"]), 0.8, False, None),
    # -- no setting -----------------------------------------------------------------------
    ("no setting", _compose(["llama-server", "-ngl", "999"]), None, False, None),
    ("a longer flag that only starts alike", _compose(["serve", "--gpu-memory-utilization-margin", "0.1"]), None, False, None),
    ("the name as a word in text", _compose(["bash", "-c", "echo gpu-memory-utilization is set below; " + SERVE + "--gpu-memory-utilization 0.9"]), 0.9, True, None),
]


def _texts(service: dict) -> dict[str, str]:
    """Every text a service's engine reads, by where it is."""
    texts = {
        f"{list_name}[{index}]": str(item)
        for list_name in ("entrypoint", "command")
        for index, item in enumerate(service.get(list_name) or [])
    }
    texts.update({f"env.{name}": str(value) for name, value in (service.get("environment") or {}).items()})
    return texts


@pytest.mark.parametrize(("case", "compose", "read", "written", "after"), CASES, ids=[row[0] for row in CASES])
def test_every_spelling_is_read_written_and_read_back(
    case: str, compose: dict, read: float | None, written: bool, after: str | None
) -> None:
    assert _read(compose) == (pytest.approx(read) if read is not None else None), case
    assert deploy_writes_engine_memory_share(compose) is written, case
    before = _texts(compose["services"]["inference"])
    before_document = yaml.safe_dump(compose)
    assert write_engine_memory_share(compose, WRITTEN) is written
    if not written:
        assert yaml.safe_dump(compose) == before_document
        return
    assert _read(compose) == pytest.approx(WRITTEN), case
    now = _texts(compose["services"]["inference"])
    changed = {where: text for where, text in now.items() if text != before[where]}
    assert changed, case
    # Each changed text differs from before only in values that now read 0.1234.
    for where, text in changed.items():
        assert "0.1234" in text, (case, where)
    if after is not None:
        assert after in changed.values(), (case, changed)


def test_a_setting_the_deploy_cannot_replace_is_named() -> None:
    compose = _compose(["python3", "-c", "LLM('/m', gpu_memory_utilization=float(os.environ['U']))"])
    assert unwritable_engine_memory_settings(compose) == ["gpu_memory_utilization="]


def test_a_value_is_replaced_and_nothing_around_it() -> None:
    """Only the value's characters change: the script around it is the same bytes."""
    script = "set -e\nexport A=1\n" + SERVE + "--gpu-memory-utilization ${UTIL:-0.9} \\\n  --port 8080 # done\n"
    compose = _compose(["bash", "-c", script])
    (setting,) = memory_settings(compose["services"]["inference"])
    write_engine_memory_share(compose, WRITTEN)
    result = compose["services"]["inference"]["command"][-1]
    assert result == script[: setting.start] + "0.1234" + script[setting.end :]


# -- generated scripts -------------------------------------------------------------------
#
# Scripts assembled at random from the spellings above and from text that looks like
# them without being a setting. A seeded generator, so a failure repeats; no property
# testing library, to add no dependency for one test.

import random

_SEPARATORS = [" ", "  ", "=", " \\\n  ", "\t"]
_VALUES = ["0.9", ".9", "1", "9e-1", "'0.9'", '"0.9"', "$UTIL", "${UTIL}", "${UTIL:-0.9}", '"$UTIL"', "$(echo 0.9)"]
_NAMES = ["gpu-memory-utilization", "gpu_memory_utilization"]
_NOISE = [
    "--port 8080",
    "--max-num-seqs 32",
    "--served-model-name m",
    "--gpu-memory-utilization-margin 0.1",
    "echo gpu-memory-utilization is set",
    "echo 'a # in quotes'",
    "echo a#b",
    "--kv-cache-dtype fp8",
]
_COMMENTS = [
    "# --gpu-memory-utilization 0.5",
    "# --mem-fraction-static 0.7",
    "#gpu_memory_utilization=0.3",
]


def _generated_script(generator: random.Random) -> tuple[str, int]:
    """A script with one to three real settings among noise and comments; beside it,
    how many real settings it holds."""
    lines: list[str] = []
    settings = generator.randint(1, 3)
    placed = 0
    for _ in range(generator.randint(settings, settings + 4)):
        roll = generator.random()
        if placed < settings and (roll < 0.4 or len(lines) >= settings + 3):
            name = generator.choice(_NAMES)
            separator = generator.choice(_SEPARATORS)
            value = generator.choice(_VALUES)
            if separator == "=" and value.startswith(("'", '"')):
                separator = " "
            parts = [generator.choice(_NOISE) for _ in range(generator.randint(0, 2))]
            parts.insert(generator.randint(0, len(parts)), f"--{name}{separator}{value}")
            line = SERVE + " ".join(parts)
            if generator.random() < 0.3:
                line += "  " + generator.choice(_COMMENTS)
            lines.append(line)
            placed += 1
        elif roll < 0.7:
            lines.append(generator.choice(_COMMENTS))
        else:
            lines.append(SERVE + generator.choice(_NOISE))
    while placed < settings:
        lines.append(SERVE + f"--gpu-memory-utilization {generator.choice(_VALUES)}")
        placed += 1
    return "\n".join(lines), settings


@pytest.mark.parametrize("seed", range(400))
def test_a_generated_script_has_every_setting_replaced_and_nothing_else(seed: int) -> None:
    generator = random.Random(seed)
    script, settings = _generated_script(generator)
    compose = _compose(["bash", "-c", script], environment={"UTIL": "0.9"})

    found = memory_settings(compose["services"]["inference"])
    assert len(found) == settings, script
    assert deploy_writes_engine_memory_share(compose), script
    write_engine_memory_share(compose, WRITTEN)

    result = compose["services"]["inference"]["command"][-1]
    expected = script
    for setting in sorted(found, key=lambda each: each.start, reverse=True):
        expected = expected[: setting.start] + "0.1234" + expected[setting.end :]
    assert result == expected
    # Every value now reads as the written share, and the comments are as they were.
    assert [setting.share for setting in memory_settings(compose["services"]["inference"])] == [WRITTEN] * settings
    assert [line for line in result.splitlines() if line.lstrip().startswith("#")] == [
        line for line in script.splitlines() if line.lstrip().startswith("#")
    ]
