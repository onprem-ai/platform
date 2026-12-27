"""The company network's only way out, for the outbound proxy test: an addon of mitmproxy.

mitmproxy decrypts every connection with its own certificate authority and asks for a
sign-in, as such a proxy in a company does. This addon

- answers for the release server and the image registry with the releases the test built
  from the working tree, so the machines run the commands a customer runs, unchanged;
- answers a webhook itself, on a name that exists nowhere else;
- answers every name lookup of the machines with "no such name", as the name server of a
  network without internet access does;
- writes one JSON line for each request and each name lookup to $REQUESTS.
"""

import json
import os
from datetime import UTC, datetime

from mitmproxy import dns, http

REQUESTS = os.environ["REQUESTS"]
#: host name -> (host, port) of the scratch service that answers for it, over plain HTTP.
SCRATCH_SERVICES = {
    "get.onprem.ai": os.environ["RELEASE_SERVER"],
    "platform.registry.onprem.ai": os.environ["REGISTRY"],
}
WEBHOOK_HOST = "hooks.example.com"


def record(client: str, **fields: object) -> None:
    line = {"at": datetime.now(UTC).isoformat(), "client": client, **fields}
    with open(REQUESTS, "a", encoding="utf-8") as requests:
        requests.write(json.dumps(line) + "\n")


def client_of(flow: http.HTTPFlow | dns.DNSFlow) -> str:
    peer = flow.client_conn.peername
    return peer[0] if peer else ""


def request(flow: http.HTTPFlow) -> None:
    host = flow.request.host
    fields: dict[str, object] = {"host": host, "method": flow.request.method, "path": flow.request.path.split("?")[0]}
    if host == WEBHOOK_HOST:
        fields["body"] = flow.request.get_text(strict=False)
        flow.response = http.Response.make(200, b"ok")
    elif host in SCRATCH_SERVICES:
        scratch_host, _, port = SCRATCH_SERVICES[host].partition(":")
        flow.request.scheme, flow.request.host, flow.request.port = "http", scratch_host, int(port)
    record(client_of(flow), **fields)


def responseheaders(flow: http.HTTPFlow) -> None:
    """Record who answered with an error: the destination, or this proxy without one."""
    if flow.response and flow.response.status_code >= 500:
        server = flow.server_conn.peername
        record(client_of(flow), host=flow.request.pretty_host, path=flow.request.path.split("?")[0],
               status=flow.response.status_code, answered_by=server[0] if server else "")


def error(flow: http.HTTPFlow) -> None:
    record(client_of(flow), host=flow.request.pretty_host, path=flow.request.path.split("?")[0], error=str(flow.error))


def dns_request(flow: dns.DNSFlow) -> None:
    record(client_of(flow), lookup=[question.name for question in flow.request.questions])
    flow.response = flow.request.fail(dns.response_codes.NXDOMAIN)
