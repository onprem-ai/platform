"""The API gateway's own PostgreSQL role: it can read the columns the gateway reads and
nothing else.

The API gateway serves the internet-facing inference API, so it does not get the
database owner's credentials: with those, a compromised gateway could create join
tokens, clear a certificate's revocation or switch a removed inference node back on.
It reads the control plane's PostgreSQL once a second and writes nothing there, so its
role holds ``SELECT`` on exactly the columns of ``API_GATEWAY_DATABASE_GRANTS``, and
nothing else.

The init step (``control_plane.initialize``) applies the grants on every run, after the
migrations, in one transaction: it creates the role when it is missing, sets its
password from the secret file the orchestrator provides, revokes everything the role
holds, and grants the map again. The map is the one place the gateway's database
access is written down: a change that makes the gateway read another table or column
adds it here, and the next start or update grants it. A test compares the map with the
queries in the gateway's source, so the two cannot drift apart.
"""

import sqlalchemy as sa
from sqlalchemy.ext.asyncio import AsyncConnection

from control_plane.config import read_required_secret, settings

#: The role the API gateway connects as. PostgreSQL roles belong to the whole server,
#: so the name says whose it is.
API_GATEWAY_DATABASE_ROLE = "onprem_ai_api_gateway"

#: Every column the API gateway reads, by table. The gateway writes nothing.
#: - ``api_gateway_keys``: the API gateway key table it authenticates requests with.
#: - ``issued_certificates``: which inference node certificates are valid (the edge
#:   proxy verifies the chain and forwards the certificate; the gateway checks it here).
#: - ``inference_nodes``: which inference nodes are removed.
#: - ``inference_node_hardware_identity``: the confirmed identity adoptions.
#: - ``desired_inference_service_replicas`` and ``desired_inference_services``: the routes
#:   an inference node may announce (a replica with ``removal_requested_at`` set may
#:   announce none).
#: - ``control_plane_settings``: the administrator's retry setting for requests a replica
#:   never took (``api_gateway_retries_*``), and nothing else of the settings row.
API_GATEWAY_DATABASE_GRANTS: dict[str, tuple[str, ...]] = {
    "api_gateway_keys": ("api_gateway_key_id", "name", "key_digest", "revoked_at"),
    "issued_certificates": (
        "inference_node_id",
        "sha256_fingerprint",
        "revoked_at",
        "certificate_kind",
        "not_valid_after",
    ),
    "inference_nodes": ("inference_node_id", "administrative_state"),
    "inference_node_hardware_identity": (
        "inference_node_id",
        "candidate_inference_node_ids",
        "resolution",
    ),
    "desired_inference_service_replicas": (
        "inference_service_replica_id",
        "inference_node_id",
        "inference_service_id",
        "removal_requested_at",
    ),
    "desired_inference_services": ("inference_service_id", "routing_model_id"),
    "control_plane_settings": (
        "api_gateway_retries_enabled",
        "api_gateway_retry_max_attempts",
        "api_gateway_retry_backoff_milliseconds",
    ),
}


def _quoted(identifier: str) -> str:
    """An identifier from the map above, double-quoted. The map is code, never input."""
    return '"' + identifier.replace('"', '""') + '"'


async def apply_api_gateway_database_role(
    connection: AsyncConnection, password: str
) -> None:
    """Create the role when missing, set its password, and make its privileges exactly
    the map: everything else revoked. Joins the caller's transaction; PostgreSQL only.

    The password is put into the statement by PostgreSQL's own ``format('%L')``, never
    by string formatting here, so no character in it can change the statement.
    """
    role = _quoted(API_GATEWAY_DATABASE_ROLE)
    exists = await connection.scalar(
        sa.text("SELECT 1 FROM pg_roles WHERE rolname = :role"),
        {"role": API_GATEWAY_DATABASE_ROLE},
    )
    verb = "ALTER" if exists else "CREATE"
    statement = await connection.scalar(
        sa.text(
            f"SELECT format('{verb} ROLE %I WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE "
            "NOINHERIT NOREPLICATION NOBYPASSRLS PASSWORD %L', CAST(:role AS text), "
            "CAST(:password AS text))"
        ),
        {"role": API_GATEWAY_DATABASE_ROLE, "password": password},
    )
    await connection.execute(sa.text(str(statement)))
    database = await connection.scalar(sa.text("SELECT current_database()"))
    # Exactly the map: what an earlier release granted and this one no longer needs
    # goes. Revoking a table's privileges revokes its column privileges as well.
    await connection.execute(sa.text(f"REVOKE ALL ON ALL TABLES IN SCHEMA public FROM {role}"))
    await connection.execute(sa.text(f"REVOKE ALL ON ALL SEQUENCES IN SCHEMA public FROM {role}"))
    await connection.execute(sa.text(f"GRANT CONNECT ON DATABASE {_quoted(str(database))} TO {role}"))
    await connection.execute(sa.text(f"GRANT USAGE ON SCHEMA public TO {role}"))
    for table, columns in API_GATEWAY_DATABASE_GRANTS.items():
        column_list = ", ".join(_quoted(column) for column in columns)
        await connection.execute(
            sa.text(f"GRANT SELECT ({column_list}) ON TABLE {_quoted(table)} TO {role}")
        )


def api_gateway_database_password() -> str:
    """The API gateway role's password, from the secret file the orchestrator provides
    (``API_GATEWAY_DATABASE_PASSWORD_FILE``). The init step reads it; it never makes one."""
    return read_required_secret(settings.api_gateway_database_password_file)
