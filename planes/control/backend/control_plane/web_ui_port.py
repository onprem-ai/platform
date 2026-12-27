"""Whether somebody reached the web UI on its current port.

After a change of ADMIN_HTTPS_PORT made in the web UI or through MCP, the port before stays
open until a signed-in browser reached the new one (``control_plane.network_settings_change``
tells onprem-ai-ctl, which closes it): a firewall may let nobody in on the new port.

This process remembers only when it last saw one. Another process of the machine that saw
one tells it as well, so nothing depends on which of them did.

A module of its own, importing nothing from the control plane, because ``auth`` imports it.
"""

from datetime import UTC, datetime

from starlette.requests import Request

#: The listener of the edge proxy that carries the web UI's current port; the port before a
#: change comes through another (planes/control/frontend/edge/nginx.conf).
_CURRENT_PORT_LISTENER = "3443"


class SignedInBrowser:
    """When a signed-in browser last asked something through the web UI's current port."""

    def __init__(self) -> None:
        self.seen_at: datetime | None = None

    def note(self, request: Request) -> None:
        """Called for every request that a browser session authenticated."""
        if request.headers.get("x-edge-listener-port") == _CURRENT_PORT_LISTENER:
            self.seen_at = datetime.now(UTC)


signed_in_browser = SignedInBrowser()
