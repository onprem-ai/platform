"""The host of a LAN base URL set by hand stays a name of the edge's certificates.

A machine's addresses are settings of its config file now, and the config file holds one
address of the API. An installation that had a public base URL and a LAN base URL set by
hand (``control_plane_settings.api_gateway_lan_base_url``) keeps the first as API_ADDRESS.
Its clients in the LAN still use the second, so its host becomes one of
``additional_certificate_names``: without it, the certificate the control plane makes would
not name it any more, and those clients would refuse the connection.

An administrator sees it under the certificates and can remove it there.

Revision ID: 0142_lan_url_certificate_name
Revises: 0141_machine_addresses_reported
"""

from __future__ import annotations

import ipaddress
import json
from urllib.parse import urlsplit

import sqlalchemy as sa
from alembic import op

revision = "0142_lan_url_certificate_name"
down_revision = "0141_machine_addresses_reported"
branch_labels = None
depends_on = None


def _host_of(url: str | None) -> str | None:
    """The host as ``additional_certificate_names`` spells it; None when there is none."""
    try:
        host = urlsplit(url or "").hostname
    except ValueError:
        return None
    if not host:
        return None
    try:
        return ipaddress.ip_address(host).compressed
    except ValueError:
        return host.lower().removesuffix(".")


def upgrade() -> None:
    connection = op.get_bind()
    is_postgresql = connection.dialect.name == "postgresql"
    # Locked: the release that still serves can change the names meanwhile.
    row = connection.execute(
        sa.text(
            "SELECT api_gateway_public_base_url, api_gateway_lan_base_url, "
            "additional_certificate_names FROM control_plane_settings "
            "WHERE api_gateway_lan_base_url_mode = 'manual'"
            + (" FOR UPDATE" if is_postgresql else "")
        )
    ).first()
    if row is None:
        return
    public_url, lan_url, stored = row
    names = json.loads(stored) if isinstance(stored, str) else list(stored or [])
    host = _host_of(lan_url)
    # Without a public base URL, the LAN base URL's host becomes API_ADDRESS.
    if host is None or not public_url or host in {_host_of(public_url), "localhost", "127.0.0.1"}:
        return
    # Also past the most names a person can set: a certificate without this one would
    # refuse clients that work today.
    if host in names:
        return
    connection.execute(
        sa.text(
            "UPDATE control_plane_settings SET additional_certificate_names = :names"
        ).bindparams(sa.bindparam("names", type_=sa.ARRAY(sa.Text()) if is_postgresql else sa.JSON())),
        {"names": [*names, host]},
    )


def downgrade() -> None:
    """The name stays: the earlier release has the same setting."""
