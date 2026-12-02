"""Control plane access for the agentic benchmarks: deploy, wait, undeploy, placement and card checks.

    python3 control_plane.py deploy SHORT GPU_INDEX[,GPU_INDEX...]  prints the inference_service_id
    python3 control_plane.py status                                   one line per replica on the control plane
    python3 control_plane.py wait SHORT [TIMEOUT_SECONDS]             waits for READY (exit 0) or a failure (exit 2, timeout 3)
    python3 control_plane.py undeploy SHORT|all    undeploys the model's replica; all: the replica of every model listed
        in models.json (matched by card path and catalog, so another catalog's copy of a card is not touched)
    python3 control_plane.py check-placement SHORT GPU_INDEX[,...]
        read only: are the GPUs held by no replica (any workstream's), and do the host RAM bookings of every running
        card plus this card's fit ACB_HOST_RAM_GIB? Exit 0 yes, 1 no, 2 the check failed (the reason is printed).
    python3 control_plane.py card-info SHORT       the card in its catalog now: revision, compose sha256, host RAM booking
    python3 control_plane.py save-compose SHORT OUT_FILE
        writes the card's compose.yaml, as its catalog holds it now, to OUT_FILE (overwrites it); run it at deploy time

SHORT is a key of ../models.json. Environment:
    ACB_CP_URL            control plane base URL (https://<address>:<port>)
    ACB_CP_KEY_FILE       file holding a control plane API key (read, never printed)
    ACB_INFERENCE_NODE_ID inference node the models are placed on
    ACB_GPU_UUIDS         the node's GPU uuids in index order, comma separated
    ACB_HOST_RAM_GIB      host RAM the cards may book together (check-placement)
    ACB_CP_CONNECT_ADDRESS optional: connect to this address instead of resolving the URL's host name
    ACB_STATE_DIR         where svc-SHORT.txt is written (default: the current directory)
A replica is ours when its deploy profile path and its catalog both match the model's entry.
"""
import hashlib
import json
import os
import re
import socket
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid

HERE = os.path.dirname(os.path.abspath(__file__))
MODELS = json.load(open(os.path.join(HERE, "..", "models.json")))


def env(name):
    value = os.environ.get(name)
    if not value:
        raise SystemExit("control_plane.py: set %s (see the docstring of control/control_plane.py)" % name)
    return value


CP_URL = env("ACB_CP_URL").rstrip("/")
KEY = open(env("ACB_CP_KEY_FILE")).read().strip()
STATE_DIR = os.environ.get("ACB_STATE_DIR", ".")

_connect = os.environ.get("ACB_CP_CONNECT_ADDRESS")
if _connect:
    _cp_host = urllib.parse.urlparse(CP_URL).hostname
    _getaddrinfo = socket.getaddrinfo

    def _resolve(host, *args, **kwargs):
        return _getaddrinfo(_connect if host == _cp_host else host, *args, **kwargs)

    socket.getaddrinfo = _resolve


def call(route, body=None, timeout=120, retries=6):
    """One API call. 409, 502, 503, 504 and connection errors are retried every 10 s; the last error is raised
    with the route, the status and the response body."""
    data = None if body is None else json.dumps(body).encode()
    for attempt in range(retries):
        req = urllib.request.Request(CP_URL + route, data, {"Content-Type": "application/json", "Authorization": "Bearer " + KEY})
        try:
            raw = urllib.request.urlopen(req, timeout=timeout).read()
            return json.loads(raw) if raw else {}
        except urllib.error.HTTPError as e:
            detail = e.read()[:600].decode(errors="replace")
            if e.code in (409, 502, 503, 504) and attempt < retries - 1:
                time.sleep(10)
                continue
            raise RuntimeError("HTTP %s %s: %s" % (e.code, route, detail)) from e
        except (urllib.error.URLError, TimeoutError, ConnectionError) as e:
            if attempt < retries - 1:
                time.sleep(10)
                continue
            raise RuntimeError("%s %s: %s" % (type(e).__name__, route, e)) from e


def catalog_id(name):
    """The catalog's id by its name; null in models.json is the catalog without a name (the official one)."""
    for c in call("/api/v1/model-catalog/catalogs/list")["model_catalogs"]:
        if c.get("name") == name:
            return c["model_catalog_id"], c["current_model_catalog_revision_id"]
    raise RuntimeError("no model catalog named %r on the control plane" % name)


def gpus():
    return env("ACB_GPU_UUIDS").split(",")


def services():
    return call("/api/v1/inference-services/list").get("inference_services", [])


def replica_of(short):
    m = MODELS[short]
    cid = catalog_id(m["catalog"])[0]
    for s in services():
        for r in s["replicas"]:
            if r.get("deploy_profile_path") == m["card"] and r.get("model_catalog_id") == cid:
                return s, r
    return None, None


def read_card_file(short, name):
    m = MODELS[short]
    cid = catalog_id(m["catalog"])[0]
    q = "model_catalog_id=%s&path=%s" % (cid, urllib.parse.quote(m["card"] + "/" + name, safe=""))
    return call("/api/v1/model-catalog/catalogs/files/read?" + q)["content"]


def card_info(short):
    """The card as it is in its catalog now: revision, compose sha256, host RAM booking in bytes (null if none)."""
    rev = catalog_id(MODELS[short]["catalog"])[1]
    compose = read_card_file(short, "compose.yaml")
    booking = re.search(r"host_bytes:\s*(\d+)", read_card_file(short, "ai-deploy.yaml"))
    return {"catalog_revision": rev, "compose_sha256": hashlib.sha256(compose.encode()).hexdigest(),
            "host_bytes": int(booking.group(1)) if booking else None}


def host_booked():
    """Host RAM bytes that every running replica's card books (ours and other workstreams')."""
    total = 0
    for s in services():
        for r in s["replicas"]:
            q = "model_catalog_id=%s&path=%s" % (r["model_catalog_id"], urllib.parse.quote(r["deploy_profile_path"] + "/ai-deploy.yaml", safe=""))
            booking = re.search(r"host_bytes:\s*(\d+)", call("/api/v1/model-catalog/catalogs/files/read?" + q)["content"])
            total += int(booking.group(1)) if booking else 0
    return total


def busy_gpus():
    out = set()
    for s in services():
        for r in s["replicas"]:
            for a in (r.get("gpu_allocations") or []) + (r.get("desired_gpu_allocations") or []):
                out.add(a["gpu_uuid"])
    return out


def deploy(short, gpu_index):
    m = MODELS[short]
    body = {"model_catalog_id": catalog_id(m["catalog"])[0], "deploy_profile_path": m["card"],
            "deploy_request_id": str(uuid.uuid4()), "dry_run": False,
            "replicas": [{"inference_node_id": env("ACB_INFERENCE_NODE_ID"), "gpu_uuids": [gpus()[i] for i in gpu_index]}]}
    r = call("/api/v1/inference-services/deploy", body)
    s = r.get("inference_service")
    if not s:
        raise RuntimeError("deploy of %s answered without an inference_service: %s" % (short, json.dumps(r)[:800]))
    with open(os.path.join(STATE_DIR, "svc-%s.txt" % short), "w") as f:
        f.write(s["inference_service_id"])
    return s["inference_service_id"]


def phase(short):
    _, r = replica_of(short)
    if not r:
        return "NOT_DEPLOYED", ""
    return r.get("phase", "").replace("INFERENCE_SERVICE_REPLICA_PHASE_", ""), (r.get("status_summary") or "")[:160]


def wait(short, timeout):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            p, summary = phase(short)
        except RuntimeError as e:  # the control plane did not answer: keep waiting, show why
            p, summary = "UNANSWERED", str(e)[:200]
        if p != last:
            print(time.strftime("%H:%M:%S"), short, p, summary, flush=True)
            last = p
        if p == "READY":
            return 0
        if p.startswith("FAILED") or p == "STOPPED":
            return 2
        time.sleep(20)
    return 3


def main():
    cmd, args = sys.argv[1], sys.argv[2:]
    if cmd == "deploy":
        print(deploy(args[0], [int(x) for x in args[1].split(",")]))
    elif cmd == "status":
        for s in services():
            for r in s["replicas"]:
                print(s["inference_service_id"][:8], r.get("deploy_profile_path", "").split("/")[-1],
                      r.get("phase", "").replace("INFERENCE_SERVICE_REPLICA_PHASE_", ""), (r.get("status_summary") or "")[:120])
    elif cmd == "wait":
        return wait(args[0], int(args[1]) if len(args) > 1 else 3600)
    elif cmd == "check-placement":
        want = {gpus()[int(i)] for i in args[1].split(",")}
        busy = busy_gpus() & want
        need = card_info(args[0])["host_bytes"] or 0
        booked = host_booked()
        limit = float(env("ACB_HOST_RAM_GIB")) * 2**30
        ok = not busy and booked + need <= limit
        print("gpus %s busy=%s | host RAM booked %.1f GiB + %.1f GiB = %.1f of %.1f GiB -> %s" % (
            args[1], bool(busy), booked / 2**30, need / 2**30, (booked + need) / 2**30, limit / 2**30, "OK" if ok else "WAIT"))
        return 0 if ok else 1
    elif cmd == "card-info":
        print(json.dumps(card_info(args[0])))
    elif cmd == "save-compose":
        with open(args[1], "w") as f:
            f.write(read_card_file(args[0], "compose.yaml"))
    elif cmd == "undeploy":
        for short in (list(MODELS) if args[0] == "all" else [args[0]]):
            s, _ = replica_of(short)
            if s:
                call("/api/v1/inference-services/undeploy", {"inference_service_id": s["inference_service_id"]})
                print("undeployed", short, s["inference_service_id"][:8])
    else:
        raise SystemExit("control_plane.py: unknown command %r (see the docstring)" % cmd)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except RuntimeError as e:  # the control plane refused or did not answer: exit 2 with the reason
        print("control_plane.py %s: %s" % (" ".join(sys.argv[1:3]), e), file=sys.stderr)
        sys.exit(2)
