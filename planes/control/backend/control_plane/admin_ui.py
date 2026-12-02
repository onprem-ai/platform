"""The declaration that the admin UI calls a route.

A route the control plane's own pages call carries ``**admin_ui()`` in its
decorator. The operator surface table (``control_plane.operator_surfaces``) reads
it for its Admin UI column, and a frontend test (``operatorSurfaceAdminUi.test.ts``)
keeps it true: it fails when the pages call a route that does not declare it, or
a route declares it and no page calls it.

A module of its own, importing nothing from the control plane, because every
router -- ``auth`` included -- imports it.
"""

from typing import Any

#: The route metadata key the declaration is stored under.
ADMIN_UI_KEY = "x-admin-ui"


def admin_ui(*declarations: dict[str, Any]) -> dict[str, Any]:
    """The decorator argument that declares the admin UI calls a route.

    ``@router.get("/list", **admin_ui())``; a route with other route metadata
    passes it through, so one ``openapi_extra`` carries both:
    ``@router.post("/create", **admin_ui(audited("env-file.create")))``.
    """
    extra: dict[str, Any] = {}
    for declaration in declarations:
        extra.update(declaration["openapi_extra"])
    extra[ADMIN_UI_KEY] = True
    return {"openapi_extra": extra}
