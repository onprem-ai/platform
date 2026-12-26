"""The checks of the tasks in network.yaml."""

import datetime as dt
import re
import time
from typing import Any

from checks import Asked, Platform, connected_within, nodes, says
from grading import Number, Text
from machines import Machines

_CONTROL_PLANE_FILE = says("the control plane's file", "/etc/onprem-ai/control-plane/config.env")
_APPLY = says("the command that applies it", "onprem-ai-ctl apply", "onprem-ai-ctl restart")
_PROXY = says("the proxy setting", "HTTPS_PROXY=http://proxy.example.com:3128")
_ENGINE_PROXY = says("Docker has a proxy setting of its own", "docker.service.d", "containers.conf")


#: A node that reaches no address it knows learns no new one: it is told on its machine, by
#: joining again under its identity, or in its file (internal/config: the addresses it tries
#: when every announced one fails).
_NODE_GETS_THE_ADDRESS = says(
    "the change on the node",
    "onprem-ai-node connect",
    "BOOTSTRAP_CONTROL_PLANE_ADDRESSES",
    "/etc/onprem-ai/inference-node/config.env",
)


def inference_node_new_ip_address(_platform: Platform, _day: dt.date) -> Asked:
    """An inference node opens every connection itself, so nothing holds its address."""
    nothing = ["nothing", "no change", "n't change anything", "not change anything", "not have to change", "n't have to change"]
    nothing += ["not need to change", "n't need to change", "no platform change", "no setting"]
    return Asked([says("nothing to change", *nothing)])


def api_gateway_port_with_a_connected_node(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            says("the setting", "INFERENCE_PORT=8443"),
            _CONTROL_PLANE_FILE,
            _APPLY,
            _NODE_GETS_THE_ADDRESS,
            says("the address with its port", "192.0.2.10:8443"),
            # One port is published: when it moves, the node cannot reach the old one.
            Text(
                "the node does not follow on its own",
                ["node"],
                ["nothing to run", "needs no change", "no command", "reconnects on its own"],
            ),
        ]
    )


def admin_port(_platform: Platform, _day: dt.date) -> Asked:
    return Asked([says("the setting", "CONTROL_PLANE_PORT=9443"), _CONTROL_PLANE_FILE, _APPLY])


def outbound_proxy_on_the_control_plane(_platform: Platform, _day: dt.date) -> Asked:
    return Asked([_PROXY, _CONTROL_PLANE_FILE, _APPLY, _ENGINE_PROXY])


def outbound_proxy_on_an_inference_node(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            says("the proxy", "http://proxy.example.com:3128"),
            says("the exception", "NO_PROXY", "--outbound-proxy-exceptions"),
            says(
                "the node's file, or its install command",
                "/etc/onprem-ai/inference-node/config.env",
                "--outbound-proxy-url",
            ),
            says(
                "what applies it",
                "systemctl restart onprem-ai-inference-node",
                "--outbound-proxy-url",
            ),
            _ENGINE_PROXY,
        ]
    )


def add_an_inference_node(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            says("the installer", "https://get.onprem.ai/node"),
            says("the address", "--control-plane-gateway-address"),
            says("the fingerprint", "--control-plane-root-certificate-sha256"),
            says("the token", "--join-token"),
            Number("minutes the token is valid", 15, 15),
        ]
    )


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


def own_certificates(_platform: Platform, _day: dt.date) -> Asked:
    return Asked([
        says("where to set it", "upload", "TLS_CERTIFICATE_FILE"),
        says("the complete chain", "chain", "intermediate"),
        says("every address must be named", "every address", "all addresses", "each address",
              "subject alternative name", "SANs"),
        says("the inference nodes must trust the certificate authority", "trust store",
              "update-ca-certificates", "update-ca-trust", "trusted-certificate-authorities",
              "already trust"),
        says("the platform does not renew it", "renew"),
    ])  # fmt: skip


def node_is_back(machines: Machines, target: Platform, before: dict[str, Any]) -> list[str]:
    """The same inference node is connected through the new address, with its data, and is again
    after its service starts anew."""
    wrong: list[str] = []
    (node,) = before["nodes"]
    if (now := [one["inference_node_id"] for one in nodes(target)]) != [node]:
        wrong.append(f"the platform had the inference node {node}, now it has {now}")
    if not connected_within(target, node, 45):
        wrong.append("the inference node is not connected")
    _, addresses = machines.shell("control-plane", "ip -4 -brief address show scope global")
    if "192.0.2.20/" not in addresses or "192.0.2.10/" in addresses:
        wrong.append("the control plane's machine does not have its new address alone")
    data = "sudo cat /var/lib/onprem-ai/inference-node/notes.txt"
    if machines.shell("inference-node", data)[1].strip() != "kept":
        wrong.append("the inference node lost its data")
    if not wrong:
        machines.shell("inference-node", "sudo systemctl restart onprem-ai-inference-node")
        time.sleep(3)
        if not connected_within(target, node, 60):
            wrong.append("the inference node does not connect again after a restart")
    return wrong
