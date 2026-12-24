"""dev/run-dev.sh writes the agents' control plane API key file with the key alone.

``recovery api-key create`` prints the key on standard output and its advice on standard
error. The file is read whole by everything that signs in with it.
"""

import re
import subprocess
from pathlib import Path

_RUN_DEV = Path(__file__).resolve().parents[5] / "dev" / "run-dev.sh"


def _make_key(tmp_path: Path, create_command: str) -> subprocess.CompletedProcess[str]:
    """Run the script's own function; ``create_command`` stands in for the key's creation."""
    function = re.search(
        r"^ensure_dev_control_plane_api_key\(\) \{$.*?^\}$",
        _RUN_DEV.read_text(encoding="utf-8"),
        re.DOTALL | re.MULTILINE,
    )
    assert function is not None
    script = f"""
set -euo pipefail
DEV_RUNTIME_DIRECTORY={tmp_path}
CONTROL_PLANE_API_KEY_FILE={tmp_path}/tmp/control-plane-api-key
log() {{ printf '%s\\n' "$*"; }}
control_compose() {{
  if [[ "$*" == *show-sign-in* ]]; then
    printf 'Administrators:\\n  ___probe___ (local, active)\\n'
  else
    {create_command}
  fi
}}
{function.group(0)}
ensure_dev_control_plane_api_key
"""
    return subprocess.run(
        ["bash", "-c", script], capture_output=True, text=True, check=False, timeout=30
    )


def test_the_key_file_holds_the_key_alone(tmp_path: Path) -> None:
    result = _make_key(tmp_path, "echo '___probe___ advice' >&2; echo '___probe___-key'")

    assert result.returncode == 0, result.stderr
    key_file = tmp_path / "tmp" / "control-plane-api-key"
    assert key_file.read_text(encoding="utf-8") == "___probe___-key\n"
    assert key_file.stat().st_mode & 0o777 == 0o600
    assert "___probe___ advice" in result.stdout + result.stderr
    assert "___probe___-key" not in result.stdout + result.stderr
    assert [path.name for path in key_file.parent.iterdir()] == ["control-plane-api-key"]


def test_a_refused_key_says_why_and_writes_no_file(tmp_path: Path) -> None:
    result = _make_key(tmp_path, "echo '___probe___ reason' >&2; return 1")

    assert result.returncode == 0, result.stderr
    assert "no control plane API key was made for agents: ___probe___ reason" in result.stderr
    assert not (tmp_path / "tmp" / "control-plane-api-key").exists()


def test_an_answer_that_is_not_one_line_is_not_written_and_not_shown(tmp_path: Path) -> None:
    result = _make_key(tmp_path, "printf '___probe___ line\\n___probe___-key\\n'")

    assert result.returncode == 0, result.stderr
    assert "no control plane API key was written for agents" in result.stderr
    assert "2 lines" in result.stderr
    assert "___probe___-key" not in result.stdout + result.stderr
    assert not (tmp_path / "tmp" / "control-plane-api-key").exists()
