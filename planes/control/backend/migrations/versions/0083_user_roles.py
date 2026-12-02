"""Roles replace the administrator flag; accounts are people or service accounts.

``user_roles``: one row per role an account holds (``control_plane.permissions.Role``).
Every person gets the role its administrator flag stood for: ``administrator`` for the
flag set, ``operator`` (exactly what an account without it could do) otherwise. The
system account, which owns the control plane's own API gateway keys and never acts,
gets ``viewer``, the role that changes nothing.

``users.account_kind``: ``person`` or ``service-account``, from ``is_system``. A service
account has no password and no single sign-on identity (a check constraint holds it).

``users.is_admin`` and ``users.is_system`` are dropped.

``control_plane_settings.oidc_admin_group`` is renamed ``oidc_administrator_group``, and
``oidc_operator_group`` and ``oidc_viewer_group`` are added, empty.

Revision ID: 0083_user_roles
Revises: 0082_node_update_required
Create Date: 2026-10-12
"""

import sqlalchemy as sa
from alembic import op

revision = "0083_user_roles"
down_revision = "0082_node_update_required"
branch_labels = None
depends_on = None

_ROLES = "('administrator', 'operator', 'viewer', 'error-report-submitter')"
_GROUP_COLUMNS_ADDED = ("oidc_operator_group", "oidc_viewer_group")


def upgrade() -> None:
    op.create_table(
        "user_roles",
        sa.Column("user_id", sa.Uuid(), sa.ForeignKey("users.user_id"), primary_key=True),
        sa.Column("role", sa.String(32), primary_key=True),
        sa.CheckConstraint(f"role IN {_ROLES}", name="ck_user_roles_role"),
    )
    op.add_column(
        "users",
        sa.Column("account_kind", sa.String(32), nullable=False, server_default="person"),
    )
    op.execute("UPDATE users SET account_kind = 'service-account' WHERE is_system")
    op.execute(
        "INSERT INTO user_roles (user_id, role) "
        "SELECT user_id, CASE "
        "WHEN is_system THEN 'viewer' "
        "WHEN is_admin THEN 'administrator' "
        "ELSE 'operator' END FROM users"
    )
    op.create_check_constraint(
        "ck_users_account_kind", "users", "account_kind IN ('person', 'service-account')"
    )
    op.create_check_constraint(
        "ck_users_service_account_never_signs_in",
        "users",
        "account_kind = 'person' OR (password_hash IS NULL AND oidc_issuer IS NULL)",
    )
    op.drop_column("users", "is_admin")
    op.drop_column("users", "is_system")

    # The single sign-on group columns each refuse an empty string, by a constraint
    # named after the column: the renamed one is renamed with it.
    op.drop_constraint(
        "ck_control_plane_settings_oidc_admin_group_not_empty",
        "control_plane_settings",
        type_="check",
    )
    op.alter_column(
        "control_plane_settings", "oidc_admin_group", new_column_name="oidc_administrator_group"
    )
    for column_name in _GROUP_COLUMNS_ADDED:
        op.add_column(
            "control_plane_settings", sa.Column(column_name, sa.String(255), nullable=True)
        )
    for column_name in ("oidc_administrator_group", *_GROUP_COLUMNS_ADDED):
        op.create_check_constraint(
            f"ck_control_plane_settings_{column_name}_not_empty",
            "control_plane_settings",
            f"{column_name} <> ''",
        )


def downgrade() -> None:
    for column_name in ("oidc_administrator_group", *_GROUP_COLUMNS_ADDED):
        op.drop_constraint(
            f"ck_control_plane_settings_{column_name}_not_empty",
            "control_plane_settings",
            type_="check",
        )
    for column_name in _GROUP_COLUMNS_ADDED:
        op.drop_column("control_plane_settings", column_name)
    op.alter_column(
        "control_plane_settings", "oidc_administrator_group", new_column_name="oidc_admin_group"
    )
    op.create_check_constraint(
        "ck_control_plane_settings_oidc_admin_group_not_empty",
        "control_plane_settings",
        "oidc_admin_group <> ''",
    )
    op.add_column(
        "users",
        sa.Column("is_admin", sa.Boolean(), nullable=False, server_default=sa.false()),
    )
    op.add_column(
        "users",
        sa.Column("is_system", sa.Boolean(), nullable=False, server_default=sa.false()),
    )
    op.execute(
        "UPDATE users SET is_admin = EXISTS (SELECT 1 FROM user_roles r "
        "WHERE r.user_id = users.user_id AND r.role = 'administrator')"
    )
    op.execute("UPDATE users SET is_system = (account_kind = 'service-account')")
    op.drop_constraint("ck_users_service_account_never_signs_in", "users", type_="check")
    op.drop_constraint("ck_users_account_kind", "users", type_="check")
    op.drop_column("users", "account_kind")
    op.drop_table("user_roles")
