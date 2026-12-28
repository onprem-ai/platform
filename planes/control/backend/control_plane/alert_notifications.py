"""Alert notifications: the Alertmanager configuration, built from what operators store.

What leaves the platform when an alert fires is Alertmanager's decision, made from its
configuration file (docs/architecture/metrics-and-observability.md). The control plane does not
model receivers or routes: the operator writes Alertmanager's own YAML. Three values
make the file, all of them edited on the Notifications page or through the API:

- ``control_plane_settings.alertmanager_config``: the operator's configuration, plain
  text, readable by every account with ``settings:read``. A secret is written there as a
  reference, ``${NAME}``. NULL means the shipped default, which sends nothing.
- ``control_plane_settings.alertmanager_templates``: the operator's notification
  templates (``{{ define }}`` blocks), plain text. NULL means Alertmanager's built-in
  templates only.
- the ``alertmanager_dotenv`` row of ``control_plane_secrets``: the values of the
  references, as dotenv text, encrypted under the configuration encryption key.

This module fills the references in, renders the final configuration (and the
templates file beside it), and checks both with ``amtool check-config`` from the same
Alertmanager release that runs them. The final file is derived, never stored: it is
rebuilt from the three values whenever it is written.

Bounded string work is synchronous; the encryption and ``amtool`` are offloaded.
"""

import asyncio
import hashlib
import logging
import os
import re
import tempfile
from pathlib import Path

import yaml
from pydantic import BaseModel, ConfigDict

from control_plane.config_encryption import (
    decrypt_under_config_encryption_key,
    encrypt_under_config_encryption_key,
)
from control_plane.env_file_syntax import EnvFileSyntaxError, env_file_variables

logger = logging.getLogger("uvicorn.error")

_STRICT = ConfigDict(extra="forbid", strict=True)

#: The ``control_plane_secrets`` row that holds the references' values.
ALERTMANAGER_DOTENV_SECRET_NAME = "alertmanager_dotenv"

#: Binds the dotenv's ciphertext to its purpose: a ciphertext of another secret copied
#: into this row fails authentication instead of decrypting.
_ALERTMANAGER_DOTENV_ASSOCIATED_DATA = b"onprem-ai:control-plane:alertmanager-dotenv:v1"

#: The shipped default: every alert to the blackhole receiver. Kept as a file in the
#: repository so the deployment and this module read one text; the backend image
#: carries it beside the code.
DEFAULT_ALERTMANAGER_CONFIG_PATH = Path(__file__).resolve().parent / "alertmanager_default.yaml"

#: The final configuration's file name, and the templates file beside it, in the
#: directory the Alertmanager container reads.
ALERTMANAGER_CONFIG_FILE_NAME = "alertmanager.yaml"
ALERTMANAGER_TEMPLATES_FILE_NAME = "templates.tmpl"

#: The largest configuration, templates text or dotenv the control plane stores, in
#: bytes of UTF-8. A configuration with dozens of receivers and routes is a few
#: kilobytes; this leaves room for a large organisation and refuses a pasted log file.
ALERT_NOTIFICATIONS_TEXT_MAXIMUM_BYTES = 256 * 1024

#: How long ``amtool`` may take to check a configuration. It parses two small files;
#: a check that takes longer is a defect, not a slow configuration.
AMTOOL_TIMEOUT_SECONDS = 20.0

#: The program that checks a configuration: Alertmanager's own, copied into the backend
#: image from the pinned Alertmanager image (Dockerfile), so the two cannot differ.
AMTOOL_PROGRAM = os.environ.get("AMTOOL_PROGRAM", "amtool")

#: A reference: ``${NAME}``, with the name characters a dotenv name may hold. ``$$``
#: writes a literal ``$`` and is never a reference.
_REFERENCE = re.compile(r"\$\$|\$\{([A-Za-z0-9_.\-\[\]]+)\}")


class AlertNotificationsInputError(ValueError):
    """Operator input the control plane will not store, with the reason in operator words.

    The message names what is wrong and where (a line, a reference, a field), never a
    secret value.
    """


class FilledAlertmanagerConfig(BaseModel):
    """The operator's configuration with every reference filled in, and what it used."""

    model_config = _STRICT

    final_alertmanager_config: str
    referenced_variable_names: list[str]
    unused_variable_names: list[str]


def sha256_of_text(text: str) -> str:
    """The SHA-256 of a text's UTF-8 bytes, 64 lowercase hex: what an update sends back
    as ``expected_..._sha256`` to say which value it started from."""
    return hashlib.sha256(text.encode("utf-8")).hexdigest()


def read_default_alertmanager_config() -> str:
    """The shipped default configuration's text."""
    return DEFAULT_ALERTMANAGER_CONFIG_PATH.read_text(encoding="utf-8")


def refuse_oversized_text(field_name: str, text: str) -> None:
    """Refuse a text larger than the control plane stores, naming the field."""
    size = len(text.encode("utf-8"))
    if size > ALERT_NOTIFICATIONS_TEXT_MAXIMUM_BYTES:
        raise AlertNotificationsInputError(
            f"The {field_name} is {size} bytes; the control plane stores at most "
            f"{ALERT_NOTIFICATIONS_TEXT_MAXIMUM_BYTES} bytes. Remove what it does not need "
            "and save again."
        )


def referenced_variable_names(alertmanager_config: str) -> list[str]:
    """The ``${NAME}`` references the configuration uses, once each, in order."""
    names: dict[str, None] = {}
    for match in _REFERENCE.finditer(alertmanager_config):
        if match.group(1) is not None:
            names.setdefault(match.group(1), None)
    return list(names)


def parse_alertmanager_dotenv(alertmanager_dotenv: str) -> dict[str, str]:
    """The dotenv's names and values; refused with the line when a line cannot be read.

    The error never quotes the line: it may hold a value.
    """
    try:
        return env_file_variables(alertmanager_dotenv)
    except EnvFileSyntaxError as exc:
        raise AlertNotificationsInputError(
            f"The secrets could not be read at {exc}. Correct that line under "
            "Notifications → Edit secrets and save again."
        ) from exc


#: Receiver names that send nothing: Alertmanager's null and this platform's default.
_SILENT_RECEIVER_NAMES = frozenset({"", "null", "blackhole"})


def names_a_sending_receiver(alertmanager_config: str) -> bool:
    """Whether the configuration has a receiver that sends somewhere: one with any
    integration configured (``msteamsv2_configs``, ``email_configs``, ...), named other
    than the silent ones. A configuration that does not parse names none."""
    try:
        parsed = yaml.safe_load(_REFERENCE.sub("x", alertmanager_config))
    except yaml.YAMLError:
        return False
    receivers = parsed.get("receivers") if isinstance(parsed, dict) else None
    for receiver in receivers if isinstance(receivers, list) else []:
        if not isinstance(receiver, dict):
            continue
        if str(receiver.get("name", "")) in _SILENT_RECEIVER_NAMES:
            continue
        if any(key.endswith("_configs") and value for key, value in receiver.items()):
            return True
    return False


def check_alertmanager_config_shape(alertmanager_config: str) -> None:
    """Refuse a configuration that is not YAML, or that names its own templates files.

    The templates are edited as one text beside the configuration, and the control plane
    lists their file in the final configuration itself; a ``templates:`` key of the
    operator's would name paths that do not exist in the Alertmanager container.
    """
    try:
        parsed = yaml.safe_load(_REFERENCE.sub("x", alertmanager_config))
    except yaml.YAMLError as exc:
        raise AlertNotificationsInputError(
            f"The configuration is not valid YAML: {exc}. Correct it and save again."
        ) from exc
    if not isinstance(parsed, dict):
        raise AlertNotificationsInputError(
            "The configuration must be a YAML mapping with at least a route and receivers, "
            "as in the shipped default. Correct it and save again."
        )
    if "templates" in parsed:
        raise AlertNotificationsInputError(
            "The configuration has a templates key. Notification templates are edited under "
            "Notifications → Edit templates, and the control plane adds them to the "
            "configuration itself. Remove the templates key and save again."
        )


def _yaml_string(value: str) -> str:
    """A value as one YAML string, double-quoted, so no character in a secret can change
    the configuration's structure or end the line it is written on."""
    escaped = (
        value.replace("\\", "\\\\")
        .replace('"', '\\"')
        .replace("\n", "\\n")
        .replace("\r", "\\r")
        .replace("\t", "\\t")
    )
    return f'"{escaped}"'


def fill_in_alertmanager_config(
    alertmanager_config: str, secret_variables: dict[str, str]
) -> FilledAlertmanagerConfig:
    """The configuration with every ``${NAME}`` replaced by its value as a quoted YAML
    string, and every ``$$`` by ``$``.

    A reference stands for a whole YAML value (``webhook_url: ${TEAMS_WEBHOOK_URL}``).
    Refused, naming each one, when a reference has no value in the secrets.
    """
    undefined = [
        name for name in referenced_variable_names(alertmanager_config)
        if name not in secret_variables
    ]
    if undefined:
        listed = ", ".join(f"${{{name}}}" for name in undefined)
        raise AlertNotificationsInputError(
            f"The configuration refers to {listed}, and the secrets do not define "
            f"{'it' if len(undefined) == 1 else 'them'}. Add "
            f"{'it' if len(undefined) == 1 else 'them'} under Notifications → Edit secrets, "
            "or remove the reference, and save again."
        )

    def replacement(match: re.Match[str]) -> str:
        if match.group(1) is None:
            return "$"
        return _yaml_string(secret_variables[match.group(1)])

    referenced = referenced_variable_names(alertmanager_config)
    return FilledAlertmanagerConfig(
        final_alertmanager_config=_REFERENCE.sub(replacement, alertmanager_config),
        referenced_variable_names=referenced,
        unused_variable_names=[name for name in secret_variables if name not in referenced],
    )


def render_final_alertmanager_config(
    filled_alertmanager_config: str,
    alertmanager_templates: str | None,
    templates_path: str,
) -> str:
    """The file Alertmanager reads: the filled-in configuration, and, when templates are
    stored, one more line listing their file. Appended as text, so the operator's YAML
    reaches Alertmanager as written (comments, order and quoting kept)."""
    if alertmanager_templates is None:
        return filled_alertmanager_config
    separator = "" if filled_alertmanager_config.endswith("\n") else "\n"
    return (
        f"{filled_alertmanager_config}{separator}"
        "# Added by the control plane: the templates edited under Notifications.\n"
        f"templates:\n  - {_yaml_string(templates_path)}\n"
    )


#: The keys of an ``http_config`` that choose its proxy: with one of them the operator
#: decided, and Alertmanager refuses ``proxy_from_environment`` beside another.
_PROXY_CHOICE_KEYS = frozenset({"proxy_url", "proxy_from_environment", "no_proxy", "proxy_connect_header"})


def _effective_keys(mapping: yaml.MappingNode) -> set[str]:
    """A mapping's keys, the ones a YAML merge (``<<``) brings in included."""
    keys: set[str] = set()
    for key, value in mapping.value:
        if key.tag == "tag:yaml.org,2002:merge":
            merged = value.value if isinstance(value, yaml.SequenceNode) else [value]
            for source in merged:
                if isinstance(source, yaml.MappingNode):
                    keys |= _effective_keys(source)
        else:
            keys.add(str(key.value))
    return keys


def send_notifications_through_the_outbound_proxy(final_alertmanager_config: str) -> str:
    """The configuration with ``proxy_from_environment: true`` wherever a request's proxy
    is decided: in ``global.http_config``, and in every receiver's own ``http_config``,
    which replaces the global one. Alertmanager reads HTTPS_PROXY and NO_PROXY only where
    the configuration says so; without a proxy the key changes nothing.

    Inserted into the text at the node's place, so the operator's YAML stays as written,
    and never into an ``http_config`` whose proxy the operator chose. A text that is not
    a YAML mapping is answered unchanged: Alertmanager refuses it and names the line.
    """
    try:
        root = yaml.compose(final_alertmanager_config, Loader=yaml.SafeLoader)
    except yaml.YAMLError:
        return final_alertmanager_config
    if not isinstance(root, yaml.MappingNode) or not root.value:
        return final_alertmanager_config
    #: Where each text goes, by position: an anchored node used twice is one place.
    insertions: dict[int, tuple[int, str]] = {}

    def add(value: yaml.Node, setting: str) -> None:
        """``setting`` as the first key of ``value``, a mapping or nothing."""
        if isinstance(value, yaml.MappingNode) and value.value:
            first = value.value[0][0].start_mark
            separator = ", " if value.flow_style else "\n" + " " * first.column
            insertions[first.index] = (first.index, setting + separator)
        elif isinstance(value, yaml.MappingNode):
            insertions[value.start_mark.index] = (value.end_mark.index, "{" + setting + "}")
        elif value.tag == "tag:yaml.org,2002:null":
            insertions[value.start_mark.index] = (value.end_mark.index, " {" + setting + "}")

    def visit(node: yaml.Node, seen: set[int]) -> None:
        if id(node) in seen:
            return
        seen.add(id(node))
        if isinstance(node, yaml.SequenceNode):
            for item in node.value:
                visit(item, seen)
        elif isinstance(node, yaml.MappingNode):
            for key, value in node.value:
                if key.value == "http_config":
                    if not isinstance(value, yaml.MappingNode) or not (
                        _effective_keys(value) & _PROXY_CHOICE_KEYS
                    ):
                        add(value, "proxy_from_environment: true")
                else:
                    visit(value, seen)

    visit(root, set())
    top_level = {str(key.value): value for key, value in root.value}
    global_section = top_level.get("global")
    if global_section is None:
        add(root, "global: {http_config: {proxy_from_environment: true}}")
    elif not isinstance(global_section, yaml.MappingNode) or "http_config" not in _effective_keys(global_section):
        add(global_section, "http_config: {proxy_from_environment: true}")
    changed = final_alertmanager_config
    for start, (end, text) in sorted(insertions.items(), reverse=True):
        changed = changed[:start] + text + changed[end:]
    return changed


def redact_secret_values(text: str, secret_variables: dict[str, str]) -> str:
    """The text with every secret value replaced by the name it is stored under.

    For ``amtool``'s answer, which may quote a line of the final configuration. The
    longest values go first, so a value that contains another is replaced whole. Empty
    and one-character values are left alone: replacing them would mangle the text and
    hide nothing.
    """
    for name, value in sorted(secret_variables.items(), key=lambda item: -len(item[1])):
        if len(value) > 1:
            text = text.replace(value, f"${{{name}}}")
    return text


def encrypt_alertmanager_dotenv(alertmanager_dotenv: str) -> str:
    """The stored value of the secrets row."""
    return encrypt_under_config_encryption_key(
        alertmanager_dotenv.encode("utf-8"), _ALERTMANAGER_DOTENV_ASSOCIATED_DATA
    )


def decrypt_alertmanager_dotenv(encrypted_value: str) -> str:
    """The dotenv back from its stored value; raises with the complete reason."""
    return decrypt_under_config_encryption_key(
        encrypted_value, _ALERTMANAGER_DOTENV_ASSOCIATED_DATA
    ).decode("utf-8")


class AmtoolRefusal(BaseModel):
    """``amtool check-config`` refused the configuration: its reason, secrets redacted."""

    model_config = _STRICT

    reason: str


class AmtoolUnavailableError(RuntimeError):
    """``amtool`` could not run or did not finish: a defect of this control plane, not
    the operator's configuration."""


def _write_check_files(
    directory: Path, final_alertmanager_config: str, alertmanager_templates: str | None
) -> Path:
    config_path = directory / ALERTMANAGER_CONFIG_FILE_NAME
    config_path.write_text(final_alertmanager_config, encoding="utf-8")
    if alertmanager_templates is not None:
        (directory / ALERTMANAGER_TEMPLATES_FILE_NAME).write_text(
            alertmanager_templates, encoding="utf-8"
        )
    return config_path


async def check_with_amtool(
    filled_alertmanager_config: str,
    alertmanager_templates: str | None,
    secret_variables: dict[str, str],
) -> AmtoolRefusal | None:
    """Check the final configuration and templates with ``amtool check-config``.

    Writes both to a private temporary directory (mode 0700, removed afterwards), with
    the templates line pointing at the copy there, and runs amtool on them. None when
    amtool accepts them; the refusal with amtool's reason otherwise, every secret value
    replaced by its name. Raises ``AmtoolUnavailableError`` when amtool cannot run or
    does not finish in time.
    """
    with tempfile.TemporaryDirectory(prefix="alertmanager-check-") as directory_name:
        directory = Path(directory_name)
        final_alertmanager_config = render_final_alertmanager_config(
            filled_alertmanager_config,
            alertmanager_templates,
            str(directory / ALERTMANAGER_TEMPLATES_FILE_NAME),
        )
        config_path = await asyncio.to_thread(
            _write_check_files, directory, final_alertmanager_config, alertmanager_templates
        )
        try:
            process = await asyncio.create_subprocess_exec(
                AMTOOL_PROGRAM,
                "check-config",
                str(config_path),
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.STDOUT,
            )
        except OSError as exc:
            raise AmtoolUnavailableError(
                f"Could not start {AMTOOL_PROGRAM} to check the Alertmanager configuration "
                f"({type(exc).__name__}): {exc}"
            ) from exc
        try:
            output, _ = await asyncio.wait_for(
                process.communicate(), timeout=AMTOOL_TIMEOUT_SECONDS
            )
        except TimeoutError as exc:
            process.kill()
            await process.wait()
            raise AmtoolUnavailableError(
                f"{AMTOOL_PROGRAM} check-config did not finish within "
                f"{AMTOOL_TIMEOUT_SECONDS:.0f} seconds"
            ) from exc
    answer = output.decode("utf-8", errors="replace")
    answer = answer.replace(directory_name + "/", "")
    if process.returncode == 0:
        return None
    return AmtoolRefusal(reason=redact_secret_values(_amtool_reason(answer), secret_variables))


def _amtool_reason(answer: str) -> str:
    """amtool's answer reduced to its failures: each ``FAILED:`` reason with the indented
    lines that continue it (``line 7: field bogus not found``), without the ``Checking``
    preamble, the ``Found:`` summary and the closing ``amtool: error`` line."""
    failures: list[list[str]] = []
    continuing = False
    for line in answer.splitlines():
        stripped = line.strip()
        if "FAILED:" in stripped:
            failures.append([stripped.split("FAILED:", 1)[1].strip()])
            continuing = True
        elif continuing and line.startswith(" ") and stripped and not stripped.startswith("- "):
            failures[-1].append(stripped)
        else:
            continuing = False
    return "; ".join(" ".join(parts) for parts in failures) if failures else answer.strip()


#: The labels a test notification carries when the caller names none.
DEFAULT_TEST_NOTIFICATION_LABELS = {"alertname": "NotificationTest", "severity": "warning"}

#: A label name Alertmanager accepts (Prometheus' label name rule).
_LABEL_NAME = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")


def checked_test_notification_labels(labels: dict[str, str] | None) -> dict[str, str]:
    """The labels a test notification carries: the caller's, with ``alertname`` added
    when it names none; refused naming the label when a name is not a label name."""
    chosen = dict(DEFAULT_TEST_NOTIFICATION_LABELS if labels is None else labels)
    for name in chosen:
        if not _LABEL_NAME.match(name):
            raise AlertNotificationsInputError(
                f"{name!r} is not a label name: a label name starts with a letter or '_' and "
                "holds letters, digits and '_'. Correct it and send again."
            )
    chosen.setdefault("alertname", DEFAULT_TEST_NOTIFICATION_LABELS["alertname"])
    return chosen


async def routed_receiver_names(
    filled_alertmanager_config: str, labels: dict[str, str]
) -> list[str]:
    """The receivers the configuration routes an alert with these labels to, in routing
    order, as ``amtool config routes test`` answers. Raises ``AmtoolUnavailableError``
    when amtool cannot run or refuses (the configuration was checked before it was
    stored, so a refusal here is a defect)."""
    with tempfile.TemporaryDirectory(prefix="alertmanager-routes-") as directory_name:
        config_path = Path(directory_name) / ALERTMANAGER_CONFIG_FILE_NAME
        await asyncio.to_thread(config_path.write_text, filled_alertmanager_config, "utf-8")
        # Quoted and escaped as the label matcher parser reads a value, so a value with a
        # space, a comma or an equals sign stays one value.
        arguments = [
            f'{name}="{value.replace(chr(92), chr(92) * 2).replace(chr(34), chr(92) + chr(34))}"'
            for name, value in labels.items()
        ]
        try:
            process = await asyncio.create_subprocess_exec(
                AMTOOL_PROGRAM,
                "config",
                "routes",
                "test",
                f"--config.file={config_path}",
                *arguments,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.PIPE,
            )
        except OSError as exc:
            raise AmtoolUnavailableError(
                f"Could not start {AMTOOL_PROGRAM} to test the routing ({type(exc).__name__}): "
                f"{exc}"
            ) from exc
        try:
            output, error_output = await asyncio.wait_for(
                process.communicate(), timeout=AMTOOL_TIMEOUT_SECONDS
            )
        except TimeoutError as exc:
            process.kill()
            await process.wait()
            raise AmtoolUnavailableError(
                f"{AMTOOL_PROGRAM} config routes test did not finish within "
                f"{AMTOOL_TIMEOUT_SECONDS:.0f} seconds"
            ) from exc
    if process.returncode != 0:
        raise AmtoolUnavailableError(
            f"{AMTOOL_PROGRAM} config routes test failed with exit status {process.returncode}: "
            f"{error_output.decode('utf-8', errors='replace').strip()[:1000]}"
        )
    # The receivers are the last line; amtool may print parser notices before it.
    lines = output.decode("utf-8", errors="replace").strip().splitlines()
    answer = lines[-1].strip() if lines else ""
    return [name for name in answer.split(",") if name]
