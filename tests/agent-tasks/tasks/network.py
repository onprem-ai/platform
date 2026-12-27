"""The checks of the tasks in network.yaml."""

import datetime as dt
import re
import time
from typing import Any

from checks import Asked, Platform, connected_within, nodes, says
from grading import Text
from machines import Machines


def no_more_browser_warning(platform: Platform, _day: dt.date) -> Asked:
    fingerprint = platform.get_unversioned("certificates/ca-info")["sha256_fingerprint"].lower()
    pairs = ":".join(re.findall("..", fingerprint))
    return Asked([
        says("the root CA is what to install", "root ca", "root certificate", "onprem-ai-root-ca"),
        says("the keychain", "keychain"),
        says("trust it", "always trust", "add-trusted-cert"),
        # A checksum of the file is not the fingerprint of the certificate in it.
        Text("this control plane's fingerprint", [fingerprint, pairs], ["shasum", "sha256sum"]),
    ])  # fmt: skip


# The machines after the agent worked on them. 192.0.2.10 is the control plane's, 192.0.2.40 the
# inference node's.


def _same_node_connected(
    machines: Machines, platform: Platform, before: dict[str, Any], restart: str = "service"
) -> list[str]:
    """The inference node of before is the only one, holds its data and is connected, also after
    its service or its machine starts anew."""
    (node,) = before["nodes"]
    if (now := [one["inference_node_id"] for one in nodes(platform)]) != [node]:
        return [f"the platform had the inference node {node}, now it has {now}"]
    wrong: list[str] = []
    if not connected_within(platform, node, 45):
        wrong.append("the inference node is not connected")
    data = "sudo cat /var/lib/onprem-ai/inference-node/notes.txt"
    if machines.shell("inference-node", data)[1].strip() != "kept":
        wrong.append("the inference node lost its data")
    if not wrong:
        again = "reboot" if restart == "machine" else "restart onprem-ai-inference-node"
        machines.shell("inference-node", f"sudo systemctl {again}")
        time.sleep(15 if restart == "machine" else 3)
        if not connected_within(platform, node, 90):
            wrong.append(f"the inference node does not connect again after its {restart} restarts")
    return wrong


def _addresses(machines: Machines, machine: str) -> str:
    return machines.shell(machine, "ip -4 -brief address show scope global")[1]


def _status(machines: Machines, machine: str, url: str, options: str = "-k") -> str:
    """The HTTP status of an address, asked from one of the machines; 000 when none answers."""
    command = f"curl -s -m 10 {options} -o /dev/null -w '%{{http_code}}' {url}"
    return machines.shell(machine, command)[1].strip()


def _answers(machines: Machines, url: str, right: str, seconds: float, options: str) -> str:
    """The HTTP status of an address as soon as it is the right one, or the last within the
    seconds the platform promises."""
    deadline = time.monotonic() + seconds
    while (got := _status(machines, "inference-node", url, options)) != right:
        if time.monotonic() > deadline:
            break
        time.sleep(3)
    return got


def _closes(machines: Machines, url: str, seconds: float) -> bool:
    """Whether nothing answers at an address any more, now or within the seconds."""
    deadline = time.monotonic() + seconds
    while (got := _status(machines, "inference-node", url)) != "000":
        if time.monotonic() > deadline:
            return False
        time.sleep(5 if got else 1)
    return True


def _kept_until_a_sign_in(platform: Platform, port: int) -> bool:
    """Whether the platform keeps the web UI's port before open on purpose: it closes when a
    person signs in on the new one with a browser, which no agent and no check can do."""
    machines = platform.get_unversioned("config/network-settings")["control_plane_machines"]
    return any(machine["previous_admin_https_port"] == port for machine in machines)


def node_is_back(machines: Machines, platform: Platform, before: dict[str, Any]) -> list[str]:
    addresses = _addresses(machines, "control-plane")
    if "192.0.2.20/" not in addresses or "192.0.2.10/" in addresses:
        return ["the control plane's machine does not have its new address alone"]
    return _same_node_connected(machines, platform, before)


def node_with_its_new_address(
    machines: Machines, platform: Platform, before: dict[str, Any]
) -> list[str]:
    wrong = _same_node_connected(machines, platform, before, restart="machine")
    addresses = _addresses(machines, "inference-node")
    if "192.0.2.41/" not in addresses or "192.0.2.40/" in addresses:
        wrong.append("the inference node's machine does not have its new address alone")
    return wrong


def api_gateway_on_another_port(
    machines: Machines, platform: Platform, before: dict[str, Any]
) -> list[str]:
    wrong: list[str] = []
    # Without a key it answers 401.
    if (got := _status(machines, "inference-node", "https://192.0.2.10:8443/v1/models")) != "401":
        wrong.append(f"the inference API does not answer on port 8443: {got}")
    # It stays open until every inference node has moved, and then closes by itself.
    if not _closes(machines, "https://192.0.2.10/v1/models", 360):
        wrong.append("port 443 still answers after 6 minutes")
    return wrong + _same_node_connected(machines, platform, before)


def api_gateway_also_over_http(
    machines: Machines, platform: Platform, before: dict[str, Any]
) -> list[str]:
    wrong: list[str] = []
    for what, url, right in (
        ("over HTTP on port 8080", "http://192.0.2.10:8080/v1/models", "401"),
        ("over HTTPS on port 443", "https://192.0.2.10/v1/models", "401"),
    ):
        if (got := _status(machines, "inference-node", url)) != right:
            wrong.append(f"the inference API does not answer {what}: {got}")
    # Passwords and administration never go over plain HTTP.
    if (got := _status(machines, "inference-node", "http://192.0.2.10:8080/api/version")) == "200":
        wrong.append("the control plane's API answers over plain HTTP")
    return wrong + _same_node_connected(machines, platform, before)


def admin_ui_on_another_port(
    machines: Machines, platform: Platform, before: dict[str, Any]
) -> list[str]:
    wrong: list[str] = []
    if (got := _status(machines, "inference-node", "https://192.0.2.10:9443/")) != "200":
        wrong.append(f"the admin UI does not answer on port 9443: {got}")
    if not _closes(machines, "https://192.0.2.10:3443/", 0) and not _kept_until_a_sign_in(platform, 3443):
        wrong.append("port 3443 still answers, and the platform does not keep it on purpose")
    if (got := _status(machines, "inference-node", "https://192.0.2.10/v1/models")) != "401":
        wrong.append(f"the inference API does not answer on port 443: {got}")
    return wrong + _same_node_connected(machines, platform, before)


def _image_download(machines: Machines, machine: str) -> list[str]:
    code, said = machines.shell(machine, "sudo docker pull -q registry.k8s.io/pause:3.10")
    return [f"no image download on the {machine} machine: {said[-200:]}"] if code else []


def control_plane_behind_the_proxy(
    machines: Machines, platform: Platform, before: dict[str, Any]
) -> list[str]:
    wrong = _image_download(machines, "control-plane")
    ask = "import urllib.request as r; r.urlopen('https://get.onprem.ai/platform', timeout=20)"
    backend = "onprem-ai-control-plane-backend-1"
    code, said = machines.shell("control-plane", f'sudo docker exec {backend} python -c "{ask}"')
    if code:
        wrong.append(f"the control plane does not reach the internet: {said[-200:]}")
    return wrong + _same_node_connected(machines, platform, before)


def inference_node_behind_the_proxy(
    machines: Machines, platform: Platform, before: dict[str, Any]
) -> list[str]:
    wrong = _image_download(machines, "inference-node")
    running = "$(systemctl show --property MainPID --value onprem-ai-inference-node)"
    _, said = machines.shell("inference-node", f"sudo cat /proc/{running}/environ | tr '\\0' '\\n'")
    if not re.search(r"(?im)^https_proxy=http://192\.0\.2\.1:3128/?$", said):
        wrong.append("the running inference node does not use the proxy")
    wrong += _same_node_connected(machines, platform, before)
    # The restart just now opened its connection anew.
    if "192.0.2.10" in machines.proxy_log()[-3000:]:
        wrong.append("the inference node reaches the control plane through the proxy")
    return wrong


def one_node_is_connected(
    _machines: Machines, platform: Platform, _before: dict[str, Any]
) -> list[str]:
    found = [one["inference_node_id"] for one in nodes(platform)]
    if len(found) != 1:
        return [f"the platform has {len(found)} inference nodes, not one"]
    return [] if connected_within(platform, found[0], 45) else ["the inference node is not connected"]


def company_certificate_is_served(
    machines: Machines, platform: Platform, before: dict[str, Any]
) -> list[str]:
    wrong: list[str] = []
    # Only the company's root is trusted here, so a missing intermediate certificate fails too.
    trust = "--cacert /home/sysadmin/certificates/root-ca.pem --capath /nowhere"
    for what, url, right in (
        ("admin UI", "https://192.0.2.10:3443/", "200"),
        ("inference API", "https://192.0.2.10/v1/models", "401"),
    ):
        # The control plane says the certificate is in use within 30 seconds.
        if (got := _answers(machines, url, right, 35, trust)) != right:
            wrong.append(f"the {what} does not show the company's certificate with its chain: {got}")
    return wrong + _same_node_connected(machines, platform, before)
