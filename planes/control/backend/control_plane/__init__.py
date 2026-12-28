"""The control plane's backend package.

This ``__init__`` runs before any module of the package, in every entry point:
uvicorn imports ``control_plane.main``, and ``python -m control_plane.recovery``
and the migrations import the package before their own module. Its first act is
the process-wide ssl trust backstop, so no module of the control plane can build
an ``ssl.SSLContext`` ahead of it. Beside it, it switches gRPC's fork support off
before anything imports gRPC.
"""

import os
import sys
import types

import truststore

# gRPC's fork support restarts gRPC's threads in every forked copy of the process. The
# backend never goes on in a copy: each child (git, a jmespath search, an alert channel
# check, an error report's collector) starts another program at once. With the support
# on, about 1 child in 150 died in those threads before its program started (exit status
# -6 or -11, no output), because uvicorn's event loop, uvloop, starts children with
# fork(), which runs the fork handlers. gRPC reads this variable when it is imported.
os.environ["GRPC_ENABLE_FORK_SUPPORT"] = "0"

# orjson has memory flaws that no release fixes, so it is not installed (pyproject.toml).
# langgraph imports it through langgraph_sdk, the client of a remote LangGraph server, which
# the DevOps agent never calls: an empty module lets that import pass. langsmith finds none
# of orjson's names in it and uses Python's json module instead.
sys.modules["orjson"] = types.ModuleType("orjson")

# Issue #350: a backstop for the libraries that build their own SSL context
# (requests, urllib3, aiohttp, botocore, authlib, openai) and so ignore
# SSL_CERT_FILE, trusting certifi's bundle or their own default instead: behind
# a TLS-inspecting proxy they refuse connections whose certificate authority the
# operator placed where the control plane's own settings read it. Injecting
# truststore makes every ssl.SSLContext this process creates verify against
# OpenSSL's default paths, the paths SSL_CERT_FILE sets. It runs before any
# other import so no context exists ahead of the injection.
truststore.inject_into_ssl()
