"""The declaration that a route asks for a second permission for some requests.

``require_permission`` declares the one permission every request to a route needs. A
route that checks a second one in its body, for what some requests carry, declares it
here, combined with ``admin_ui`` when a page calls it: ``**admin_ui(conditional_permission(...))``. The MCP
endpoint reads it, so an agent learns before the call what the call will need.

A module of its own, importing nothing from the control plane but the permission
names, like ``short_rows``.
"""

from typing import Any

from control_plane.permissions import Permission

#: The route metadata key the declaration is stored under.
CONDITIONAL_PERMISSION_KEY = "x-conditional-permission"


def conditional_permission(permission: Permission, needed_for: str) -> dict[str, Any]:
    """The route metadata that declares a second permission; ``needed_for`` completes
    "needed for ..." in the caller's words."""
    return {
        "openapi_extra": {
            CONDITIONAL_PERMISSION_KEY: {
                "permission": permission.value,
                "needed_for": needed_for,
            }
        }
    }
