"""A ``ThreadingHTTPServer`` that speaks TLS, for test servers in this process.

Importing the control plane package injects truststore into the ssl module (issue
#350's backstop, ``control_plane/__init__.py``), so every ``ssl.SSLContext`` this
process builds -- a test server's among them -- is truststore's class. Its
``wrap_socket`` verifies the peer of the socket it wraps, and a listening socket
has no peer, so the usual recipe of wrapping the listening socket cannot run
here. The server wraps each accepted connection instead: the same handshake per
connection the standard recipe performs, on a context the injection leaves
working.
"""

import http.server
import ssl


class TLSThreadingHTTPServer(http.server.ThreadingHTTPServer):
    """``http.server.ThreadingHTTPServer`` over TLS: pass the handler and the
    built ``ssl.SSLContext``, and every accepted connection is wrapped
    server-side with it."""

    def __init__(
        self,
        address: tuple[str, int],
        handler: type[http.server.BaseHTTPRequestHandler],
        tls_context: ssl.SSLContext,
    ) -> None:
        super().__init__(address, handler)
        self.tls_context = tls_context

    def get_request(self) -> tuple[ssl.SSLSocket, tuple[str, int]]:
        connection, client_address = self.socket.accept()
        return self.tls_context.wrap_socket(connection, server_side=True), client_address
