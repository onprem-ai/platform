"""Run the API gateway: ``python -m api_gateway``.

The HTTP server's own limits are written here, not left to uvicorn's defaults, for the
same reason every other limit on the request path is written down (``request_timing``):

- **Graceful shutdown.** Stopping the gateway -- a deploy, a restart -- stops accepting
  new requests and lets the ones in flight finish for up to ``SHUTDOWN_GRACE_SECONDS``
  before cancelling them. uvicorn's default waits without limit, and the previous
  gateway-side grace of 5 seconds cut every generation longer than that in half.
- **Keep-alive between requests.** An idle client connection is kept for 75 seconds,
  above the 60-second idle limit common load balancers use, so a load balancer never
  reuses a connection the gateway is just closing.
- **Open files.** Each request holds about two: the client's connection and the one that
  carries it to the inference node. Docker commonly starts a process with a limit of 1024,
  which about 500 requests at a time use up; the hard limit is far above it, and a process
  may raise its own limit up to that.

Whatever supervises the process must allow the same grace before it kills it: the
compose file's ``stop_grace_period`` is set to match.
"""

from __future__ import annotations

import argparse
import resource

import uvicorn

from api_gateway.request_timing import SHUTDOWN_GRACE_SECONDS

#: How long an idle keep-alive connection stays open between two requests.
KEEP_ALIVE_SECONDS = 75


def raise_open_file_limit() -> None:
    """Allow this process, and the ones it starts, as many open files as the system lets it."""
    _soft_limit, hard_limit = resource.getrlimit(resource.RLIMIT_NOFILE)
    resource.setrlimit(resource.RLIMIT_NOFILE, (hard_limit, hard_limit))


def main() -> None:
    parser = argparse.ArgumentParser(prog="python -m api_gateway")
    parser.add_argument("--host", default="0.0.0.0")
    parser.add_argument("--port", type=int, default=8450)
    parser.add_argument(
        "--reload",
        action="store_true",
        help="restart on source changes (development only)",
    )
    arguments = parser.parse_args()
    raise_open_file_limit()
    uvicorn.run(
        "api_gateway.main:app",
        host=arguments.host,
        port=arguments.port,
        reload=arguments.reload,
        timeout_graceful_shutdown=int(SHUTDOWN_GRACE_SECONDS),
        timeout_keep_alive=KEEP_ALIVE_SECONDS,
    )


if __name__ == "__main__":
    main()
