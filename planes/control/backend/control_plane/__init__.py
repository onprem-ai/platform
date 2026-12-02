"""The control plane's backend package.

This ``__init__`` runs before any module of the package, in every entry point:
uvicorn imports ``control_plane.main``, and ``python -m control_plane.recovery``
and the migrations import the package before their own module. Its first act is
the process-wide ssl trust backstop, so no module of the control plane can build
an ``ssl.SSLContext`` ahead of it.
"""

import truststore

# Issue #350: a backstop for the libraries that build their own SSL context
# (requests, urllib3, aiohttp, botocore, authlib, openai) and so ignore
# SSL_CERT_FILE, trusting certifi's bundle or their own default instead: behind
# a TLS-inspecting proxy they refuse connections whose certificate authority the
# operator placed where the control plane's own settings read it. Injecting
# truststore makes every ssl.SSLContext this process creates verify against
# OpenSSL's default paths, the paths SSL_CERT_FILE sets. It runs before any
# other import so no context exists ahead of the injection.
truststore.inject_into_ssl()
