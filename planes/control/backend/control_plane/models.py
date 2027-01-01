import uuid
from datetime import UTC, datetime

from sqlalchemy import (
    JSON,
    BigInteger,
    Boolean,
    CheckConstraint,
    DateTime,
    Double,
    Integer,
    ForeignKey,
    ForeignKeyConstraint,
    Index,
    PrimaryKeyConstraint,
    String,
    Text,
    UniqueConstraint,
    Uuid,
    func,
    text,
)
from sqlalchemy.dialects.postgresql import ARRAY, JSONB
from sqlalchemy.ext.hybrid import hybrid_property
from sqlalchemy.orm import DeclarativeBase, Mapped, mapped_column
from sqlalchemy.sql.elements import ColumnElement


class Base(DeclarativeBase):
    pass


#: The seeded system user: the creator of the control plane's own records
#: (service API keys). Fixed id so code and the seeding migration reference
#: the same actor; unique username, no password (``password_hash`` is NULL,
#: so password sign-in refuses it), not an administrator. It exists so attribution
#: never has a NULL -- never to act.
SYSTEM_USER_ID = uuid.UUID("00000000-0000-4000-8000-000000000001")
SYSTEM_USERNAME = "system"


#: The longest deploy profile path: the profile directory's path from the repository's
#: root. Below the catalog's git_subdirectory it is bounded by the object storage key
#: the profile's files are stored under, which the deploy profile checker's path budget
#: keeps (https://github.com/onprem-ai/deployment-catalog/blob/main/spec/docs/format.md,
#: "The directory").
DEPLOY_PROFILE_PATH_MAX_LENGTH = 1024

#: The foreign-key reference to an inference node's identity column: every
#: table that carries an inference node writes this reference, and SQLAlchemy
#: spells it as one string per declaration.
INFERENCE_NODE_ID_FK = "inference_nodes.inference_node_id"
CONTROL_PLANE_NODE_ID_FK = "control_plane_nodes.control_plane_node_id"
DESIRED_INFERENCE_SERVICE_REPLICA_ID_FK = (
    "desired_inference_service_replicas.inference_service_replica_id"
)


class UserRow(Base):
    """One account that can act in the control plane.

    A person signs in: a local account carries a ``password_hash``; a single sign-on
    account carries the identity provider's ``oidc_issuer`` and ``oidc_subject``
    instead and has no password. A service account never signs in: it has neither,
    and exists to own control plane API keys for a component or an automation (the
    system account, the API gateway). What an account may do is its roles
    (``user_roles``). ``is_active`` is an administrator's decision about this one
    account: false refuses its browser sessions and its control plane API keys alike.
    """

    __tablename__ = "users"
    __table_args__ = (
        UniqueConstraint(
            "oidc_issuer", "oidc_subject", name="uq_users_oidc_issuer_oidc_subject"
        ),
        CheckConstraint(
            "(oidc_issuer IS NULL) = (oidc_subject IS NULL)",
            name="ck_users_oidc_identity_complete",
        ),
        CheckConstraint(
            "account_kind IN ('person', 'service-account')", name="ck_users_account_kind"
        ),
        CheckConstraint(
            "account_kind = 'person' OR (password_hash IS NULL AND oidc_issuer IS NULL)",
            name="ck_users_service_account_never_signs_in",
        ),
    )

    user_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True, default=uuid.uuid4)
    username: Mapped[str] = mapped_column(String(128), unique=True, index=True)
    email: Mapped[str | None] = mapped_column(String(320))
    # NULL: the account has no password, and password sign-in refuses it -- every
    # service account, and every single sign-on account.
    password_hash: Mapped[str | None] = mapped_column(String(512), nullable=True)
    is_active: Mapped[bool] = mapped_column(Boolean, default=True)
    # ``person`` or ``service-account``. The setup gate, the last-administrator guard
    # and anything else that counts people read this, never the username.
    account_kind: Mapped[str] = mapped_column(String(32), nullable=False, default="person")
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # The identity provider that vouches for a single sign-on account (its issuer
    # URL) and its permanent id for the person (the ID token's ``sub``). Both set
    # or both NULL; NULL is a local account. Never matched by username or email,
    # which identity providers let change and reuse.
    oidc_issuer: Mapped[str | None] = mapped_column(String(2048), nullable=True)
    oidc_subject: Mapped[str | None] = mapped_column(String(255), nullable=True)
    # When the account last signed in with a browser; NULL until it first does.
    last_sign_in_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True), nullable=True
    )
    # When the password was last set or changed after the account was created: by the
    # person (``/api/v1/users/change-own-password``) or by an administrator
    # (``/api/v1/users/set-password``). NULL while that never happened. A browser
    # session of the account that started before it is signed out
    # (``session_predates_password_change``); its control plane API keys are not.
    password_changed_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True), nullable=True
    )


class UserRoleRow(Base):
    """One role an account holds (``control_plane.permissions.Role``).

    An account holds one or more roles and may do what any of them allows. Accounts
    are deactivated, never deleted, so their roles stay with them.
    """

    __tablename__ = "user_roles"
    __table_args__ = (
        CheckConstraint(
            "role IN ('administrator', 'operator', 'viewer', 'error-report-submitter')",
            name="ck_user_roles_role",
        ),
    )

    user_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey("users.user_id"), primary_key=True
    )
    role: Mapped[str] = mapped_column(String(32), primary_key=True)


class ControlPlaneApiKeyRow(Base):
    """One control plane API key a user presents as ``Authorization: Bearer``.

    It opens the control plane's API and its MCP endpoint; the API gateway accepts
    API gateway keys only (``api_gateway_keys``). It acts as the user who created
    it: a script or an agent operating the platform does so as the person it works
    for. The SHA-256 digest of the key is the only value stored and the only value
    the control plane compares; the key itself exists in the creation response,
    exactly once. Revocation is the only way a control plane API key stops working
    -- there is no delete, so "why does this agent keep failing?" is answered by the
    record and the audit trail ("its key was revoked on Tuesday"). ``last_used_at``
    is written when a request authenticates with the key, so an operator can tell a
    key in use from a forgotten one before revoking it.

    ``encrypted_secret_value`` holds an AES-GCM-encrypted copy of the key when its
    user opted in at creation -- the only moment the key exists to store -- so a
    control plane agent can later act with it. NULL without the opt-in, and cleared
    by revocation.

    ``scopes`` narrows what the key may do: a request with it may do what its account's
    roles allow and its scopes name (``control_plane.permissions.KEY_SCOPE_ALL_OF_ACCOUNT``,
    or permission names). Never empty.

    ``allowed_source_ranges`` narrows where the key works from: the network ranges a
    request with it may come from. NULL means any address. Never empty.
    """

    __tablename__ = "control_plane_api_keys"
    __table_args__ = (
        CheckConstraint(
            "expires_at > created_at", name="ck_control_plane_api_keys_expires_after_creation"
        ),
        # PostgreSQL only: SQLite, which the tests run on, has no arrays. The code that
        # writes a key refuses an empty list and an unknown scope before the database.
        CheckConstraint(
            "cardinality(scopes) >= 1", name="ck_control_plane_api_keys_scopes_not_empty"
        ).ddl_if(dialect="postgresql"),
        # PostgreSQL only, for the same reason. A NULL passes the check: no limit is
        # NULL, never an empty list.
        CheckConstraint(
            "cardinality(allowed_source_ranges) >= 1",
            name="ck_control_plane_api_keys_source_ranges_not_empty",
        ).ddl_if(dialect="postgresql"),
        # A name is unique per user, revoked included, so the list never shows
        # two different lifetimes under one name.
        UniqueConstraint("user_id", "name", name="uq_control_plane_api_keys_user_id_name"),
    )

    control_plane_api_key_id: Mapped[uuid.UUID] = mapped_column(
        Uuid, primary_key=True, default=uuid.uuid4
    )
    # The user who created the key and whom it acts as: every request
    # authenticated by the key is theirs.
    user_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey("users.user_id"), nullable=False, index=True
    )
    name: Mapped[str] = mapped_column(String(64))
    # Enough of the key to recognize it in a list; never enough to use it. NULL for a
    # key provided to the deployment as its digest
    # (``control_plane.provisioned_control_plane_api_key``): the control plane never
    # saw that key, so no character of it is known.
    key_prefix: Mapped[str | None] = mapped_column(String(16), nullable=True)
    key_digest: Mapped[str] = mapped_column(String(64), unique=True, index=True)
    scopes: Mapped[list[str]] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"),
        nullable=False,
        # The database default ({all-of-account}) is migration 0089's: SQLite cannot
        # parse it, so the model carries only the Python default.
        default=lambda: ["all-of-account"],
    )
    # The network ranges the key works from, each one a CIDR range; one address is
    # stored as its range (/32, /128). NULL means the key works from any address.
    # Never an empty list. On SQLite a missing value is stored as NULL too
    # (none_as_null), as PostgreSQL stores it.
    allowed_source_ranges: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(none_as_null=True), "sqlite"),
        nullable=True,
    )
    # The opt-in encrypted copy of the key, or NULL when none was stored. Written in
    # the same commit as the digest, so a stored copy can never disagree with it.
    encrypted_secret_value: Mapped[str | None] = mapped_column(Text, nullable=True)
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    last_used_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True), nullable=True
    )
    revoked_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True), nullable=True
    )
    # When the key stops working, chosen at creation (30 days by default); NULL means
    # it never expires. An expired key is refused like a revoked one, and its record
    # stays, so the list still tells which client it was and when it stopped.
    expires_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True), nullable=True
    )


class ApiGatewayKeyRow(Base):
    """One API key the API gateway accepts, and nothing else.

    The gateway holds this table in memory, refreshed from the same PostgreSQL once
    a second, so a revocation takes effect on every gateway instance within about a
    second. The SHA-256 digest of the secret is always stored and
    is the only value the gateway reads; the secret itself is shown once, in the
    creation or regeneration response. A stored copy exists only where the
    administrator opted in at create or regenerate: then ``encrypted_secret_value``
    holds the AES-GCM ciphertext of the secret under the config encryption secret,
    and only the per-key administrator reveal command reads it back. Revocation
    clears the stored copy; the row, the digest, and the audit trail remain.
    """

    __tablename__ = "api_gateway_keys"

    api_gateway_key_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True, default=uuid.uuid4)
    name: Mapped[str] = mapped_column(String(64), unique=True, index=True)
    # Enough of the secret to recognize a key in a list; never enough that use it.
    key_prefix: Mapped[str] = mapped_column(String(16))
    key_digest: Mapped[str] = mapped_column(String(64), unique=True, index=True)
    # The opt-in encrypted copy of the secret, or NULL when none was stored. The
    # digest and this column are written in the same commit, so a stored copy can
    # never disagree with the digest the gateway checks.
    encrypted_secret_value: Mapped[str | None] = mapped_column(Text, nullable=True)
    # The creator: the operator who made the key, or the seeded system user
    # for the control plane's own service keys -- never NULL, so every key
    # row answers "who created this" by the same join.
    created_by_user_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey("users.user_id"), nullable=False
    )
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    revoked_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True), nullable=True)


ENV_FILE_ID_FK = "env_files.env_file_id"
ENV_FILE_VERSION_ID_FK = "env_file_versions.env_file_version_id"


class EnvFileRow(Base):
    """One env file: a named, encrypted, versioned file a replica runs with.

    The name is the operator's and is the filename a replica sees, extension included
    (``engine.env``, ``hf-token.txt``). Renaming changes future renders only: a
    replica's pinned env file keeps the name its plan was rendered with. The usage says
    how a replica uses it: ``variables`` (``KEY=value`` lines, read into the containers'
    environment through the plan's ``env_file:`` lists) or ``mounted`` (any content,
    put into the containers read-only at a path chosen when it is attached to a
    replica). The bytes live in the version rows, encrypted.
    """

    __tablename__ = "env_files"
    __table_args__ = (
        CheckConstraint(
            "env_file_usage IN ('variables', 'mounted')", name="ck_env_files_env_file_usage"
        ),
    )

    env_file_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True, default=uuid.uuid4)
    env_file_name: Mapped[str] = mapped_column(String(128), unique=True, index=True)
    env_file_usage: Mapped[str] = mapped_column(String(16))
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    created_by_user_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey("users.user_id"), nullable=False
    )


class EnvFileVersionRow(Base):
    """One saved version of one env file; a version is never changed.

    ``encrypted_env_file_bytes`` is AES-GCM ciphertext under the config encryption key
    (``control_plane.config_encryption``), the same key the stored API gateway key
    secrets use. A hard-deleted version keeps its row -- number, hash, who saved and
    deleted it, when -- so a replica pinning it shows it as removed and the next version
    never reuses its number; the ciphertext and variable names are gone.
    """

    __tablename__ = "env_file_versions"
    __table_args__ = (
        UniqueConstraint(
            "env_file_id",
            "env_file_version_number",
            name="uq_env_file_versions_env_file_version_number",
        ),
    )

    env_file_version_id: Mapped[uuid.UUID] = mapped_column(
        Uuid, primary_key=True, default=uuid.uuid4
    )
    env_file_id: Mapped[uuid.UUID] = mapped_column(ForeignKey(ENV_FILE_ID_FK), index=True)
    # Counted from 1 per env file; never reused, deleted versions included.
    env_file_version_number: Mapped[int] = mapped_column(Integer)
    # NULL exactly when the version was hard-deleted.
    encrypted_env_file_bytes: Mapped[str | None] = mapped_column(Text, nullable=True)
    # SHA-256 of the plaintext bytes, 64 lowercase hex. Not secret: it identifies the
    # version in logs, error reports and the UI, and the inference node verifies the
    # bytes it receives against it.
    env_file_sha256: Mapped[str] = mapped_column(String(64))
    env_file_size_bytes: Mapped[int] = mapped_column(Integer)
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    created_by_user_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey("users.user_id"), nullable=False
    )
    deleted_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True), nullable=True)
    deleted_by_user_id: Mapped[uuid.UUID | None] = mapped_column(
        ForeignKey("users.user_id"), nullable=True
    )


class EnvFileVersionVariableNameRow(Base):
    """One variable name one env file version defines, in file order.

    An index of the version, written when it is saved, so the deploy flow can flag a
    variable defined in more than one attached env file without decrypting anything.
    Names only, never values; removed with the version's bytes on hard-delete.
    """

    __tablename__ = "env_file_version_variable_names"
    __table_args__ = (
        PrimaryKeyConstraint(
            "env_file_version_id",
            "env_file_variable_name",
            name="pk_env_file_version_variable_names",
        ),
    )

    env_file_version_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(ENV_FILE_VERSION_ID_FK), primary_key=True
    )
    env_file_variable_name: Mapped[str] = mapped_column(String(256), primary_key=True)
    position: Mapped[int] = mapped_column(Integer)


class ControlPlaneSecretRow(Base):
    """One secret of this control plane, by name, encrypted under the configuration
    encryption key: the license key, the single sign-on client secret. The plain
    settings beside them are ``control_plane_settings``. Each value is AES-GCM ciphertext
    bound to its own associated data, so it cannot be read as another secret."""

    __tablename__ = "control_plane_secrets"

    secret_name: Mapped[str] = mapped_column(String(128), primary_key=True)
    encrypted_value: Mapped[str] = mapped_column(Text, nullable=False)


class ControlPlaneSettingsRow(Base):
    """The operator's runtime choices for this control plane: one row.

    Every value here is changed from the Configuration page, and the row is its
    one home. An environment variable that overrides a value here is the
    exception: each one is approved by a human, documented as deployment-managed,
    and shown read-only on the Configuration page with its source.
    """

    __tablename__ = "control_plane_settings"
    __table_args__ = (
        CheckConstraint(
            "automatic_disk_cleanup_until_used_percent > 0 "
            "AND automatic_disk_cleanup_until_used_percent < automatic_disk_cleanup_start_at_used_percent "
            "AND automatic_disk_cleanup_start_at_used_percent <= 100",
            name="ck_control_plane_settings_automatic_disk_cleanup_percents",
        ),
        # PostgreSQL only: SQLite, which the tests run on, has no arrays. The commands
        # that write the list refuse the same values before the database sees them.
        CheckConstraint(
            "cardinality(login_methods) >= 1 "
            "AND login_methods <@ ARRAY['local', 'oidc']::text[]",
            name="ck_control_plane_settings_login_methods",
        ).ddl_if(dialect="postgresql"),
        *(
            CheckConstraint(
                f"{column_name} <> ''",
                name=f"ck_control_plane_settings_{column_name}_not_empty",
            )
            for column_name in (
                "oidc_issuer_url",
                "oidc_client_id",
                "oidc_display_name",
                "oidc_groups_claim",
                "oidc_username_claim",
                "oidc_allowed_group",
                "oidc_administrator_group",
                "oidc_operator_group",
                "oidc_viewer_group",
                "oidc_account_url",
            )
        ),
        CheckConstraint(
            "session_max_age_seconds BETWEEN 300 AND 2592000",
            name="ck_control_plane_settings_session_max_age_seconds",
        ),
        CheckConstraint(
            "inference_node_certificate_lifetime_days BETWEEN 1 AND 365",
            name="ck_control_plane_settings_node_certificate_lifetime",
        ),
        # The names are shortened from the column's: PostgreSQL truncates an identifier
        # over 63 bytes.
        CheckConstraint(
            "inference_port_minimum_tls_version IN ('1.2', '1.3')",
            name="ck_control_plane_settings_inference_port_min_tls",
        ),
        CheckConstraint(
            "control_plane_port_minimum_tls_version IN ('1.2', '1.3')",
            name="ck_control_plane_settings_control_plane_port_min_tls",
        ),
    )

    singleton_key: Mapped[int] = mapped_column(primary_key=True)
    timezone: Mapped[str] = mapped_column(String(128), nullable=False, default="UTC")
    # The software update channel the control plane asks the release server's
    # update API on (docs/architecture/updates.md): "stable" (the default), or a
    # release candidate suffix such as "rc". An operator's runtime choice,
    # changed from the Configuration page; no environment variable overrides it.
    software_update_channel: Mapped[str] = mapped_column(
        String(32), nullable=False, default="stable"
    )
    # The column software_update_channel replaced (migration 0130). It stays while
    # the previous release can still serve during an update and reads it; no code of
    # this release reads or writes it, and a later release removes it.
    lifecycle_manager_offer_suffix: Mapped[str] = mapped_column(
        String(32), nullable=False, default=""
    )
    # The three columns that control_plane_nodes.api_address replaced (migration 0141):
    # the API's address is a setting of each machine's config file. They stay for two
    # readers: the previous release, which can still serve during an update, and the
    # update of each machine, which takes that machine's address from here into its
    # config file (control_plane.addresses_for_config_file). No other code of this
    # release reads or writes them, and a later release removes them.
    api_gateway_public_base_url: Mapped[str | None] = mapped_column(String(2048), nullable=True)
    api_gateway_lan_base_url: Mapped[str | None] = mapped_column(String(2048), nullable=True)
    api_gateway_lan_base_url_mode: Mapped[str] = mapped_column(
        String(16), nullable=False, default="automatic"
    )
    # NULL means the default of 2 GiB. The packages are kept in object storage
    # (OBJECT_STORAGE_BUCKET), with every other stored file of the control plane.
    error_report_package_cap_bytes: Mapped[int | None] = mapped_column(BigInteger)
    # Delivered to every inference node in DesiredState.error_reports; NULL means the
    # node's own defaults apply.
    inference_node_error_report_package_directory: Mapped[str | None] = mapped_column(String(1024))
    inference_node_error_report_package_cap_bytes: Mapped[int | None] = mapped_column(BigInteger)
    # The retention of the smoke test failures' error messages (smoke_test_failures),
    # edited on the Configuration page. NULL means the default: 30 days, 10,000
    # characters per message, 1,000 failures in total, 100 per routing model.
    smoke_test_failure_retention_days: Mapped[int | None] = mapped_column(Integer())
    smoke_test_failure_error_message_max_characters: Mapped[int | None] = mapped_column(Integer())
    smoke_test_failure_max_count: Mapped[int | None] = mapped_column(Integer())
    smoke_test_failure_max_count_per_routing_model: Mapped[int | None] = mapped_column(Integer())
    # The replica benchmark's load generator image, by digest, set on the Configuration
    # API (PUT /api/config/replica-benchmark). NULL means the release's own load
    # generator, which the installed release's record names (control_plane.
    # replica_benchmarks.images).
    replica_benchmark_image: Mapped[str | None] = mapped_column(String(512))
    #: The image an OCR replica benchmark runs (the load generator with the olmOCR-Bench
    #: checker), by digest; NULL: the release's own OCR load generator.
    replica_ocr_benchmark_image: Mapped[str | None] = mapped_column(String(512))
    # How long a removed replica's running requests may take to finish before its
    # inference node stops it, in seconds, set with PUT /api/config/replica-removal and
    # sent in every desired state (DesiredState.replica_removal_request_grace). NULL means
    # the node default, 30 seconds; 0 means no wait for running requests.
    replica_removal_request_grace_seconds: Mapped[int | None] = mapped_column(Integer())
    # The automatic disk cleanup (control_plane.disk_usage_prune), set with PUT
    # /api/config/automatic-disk-cleanup: when enabled, the control plane prunes an
    # inference node whose filesystem of cached filesets reached start_at_used_percent
    # down to until_used_percent; the directories the node does not track only with
    # untracked_cached_fileset_directories, as nothing downloads them again. Off by default.
    automatic_disk_cleanup_enabled: Mapped[bool] = mapped_column(
        Boolean, nullable=False, default=False, server_default=text("false")
    )
    automatic_disk_cleanup_start_at_used_percent: Mapped[float] = mapped_column(
        Double, nullable=False, default=90.0, server_default=text("90")
    )
    automatic_disk_cleanup_until_used_percent: Mapped[float] = mapped_column(
        Double, nullable=False, default=80.0, server_default=text("80")
    )
    automatic_disk_cleanup_untracked_cached_fileset_directories: Mapped[bool] = mapped_column(
        Boolean, nullable=False, default=False, server_default=text("false")
    )
    # Request a stream from the engine and assemble one JSON response for the client.
    api_gateway_stream_from_engine_return_json: Mapped[bool] = mapped_column(
        Boolean, nullable=False, default=False, server_default=text("false")
    )
    # Whether the API gateway sends a request again to another replica of the same model
    # when the first replica provably never took it, set with PUT
    # /api/config/api-gateway-retries and read by the API gateway in its 1-second
    # refresh. NULL means the default (on, 2 attempts in total, no backoff).
    api_gateway_retries_enabled: Mapped[bool | None] = mapped_column(Boolean())
    # Attempts in total, the first one included, from 1 to 5; NULL: the default, 2.
    api_gateway_retry_max_attempts: Mapped[int | None] = mapped_column(Integer())
    # The wait before each further attempt, in milliseconds, from 0 to 5000; NULL: 0.
    api_gateway_retry_backoff_milliseconds: Mapped[int | None] = mapped_column(Integer())
    # Single sign-on (docs/architecture/authentication.md), edited on the
    # Configuration page's Sign-in card. The approved exception to this row's
    # rule: when the deployment sets LOGIN_METHODS, it overrides ``login_methods``, and when
    # it sets OIDC_ISSUER_URL, the OIDC_* variables override every ``oidc_*`` column;
    # the card shows those values read-only with their source. The client secret is
    # not here: it is the encrypted ``oidc_client_secret`` row of
    # ``control_plane_secrets``. NULL means not configured; for the groups and
    # username claims it means the default (``groups``, ``preferred_username``).
    # ``login_methods``: the ways a browser may sign in, ``local`` and ``oidc``, at
    # least one; a PostgreSQL text array (a JSON list on the tests' SQLite).
    # How long a browser session lasts after its sign-in, in seconds (5 minutes to 30
    # days); NULL means the default of 24 hours. The deployment's SESSION_MAX_AGE
    # overrides it -- the approved exception to this row's rule -- and the
    # Configuration page then shows it read-only with its source.
    session_max_age_seconds: Mapped[int | None] = mapped_column(Integer(), nullable=True)
    login_methods: Mapped[list[str]] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"),
        nullable=False,
        # The database default (ARRAY['local']) is migration 0065's: SQLite cannot
        # parse it, so the model carries only the Python default.
        default=lambda: ["local"],
    )
    oidc_issuer_url: Mapped[str | None] = mapped_column(String(2048))
    oidc_client_id: Mapped[str | None] = mapped_column(String(255))
    oidc_display_name: Mapped[str | None] = mapped_column(String(64))
    oidc_groups_claim: Mapped[str | None] = mapped_column(String(64))
    oidc_username_claim: Mapped[str | None] = mapped_column(String(64))
    oidc_allowed_group: Mapped[str | None] = mapped_column(String(255))
    # The identity provider groups whose members hold the Administrator, Operator and
    # Viewer roles (control_plane.oidc, "Roles from groups"); NULL is no such group.
    oidc_administrator_group: Mapped[str | None] = mapped_column(String(255))
    oidc_operator_group: Mapped[str | None] = mapped_column(String(255))
    oidc_viewer_group: Mapped[str | None] = mapped_column(String(255))
    # Where a person manages their own account at the identity provider; NULL shows no
    # Account item in the user menu.
    oidc_account_url: Mapped[str | None] = mapped_column(String(2048))
    # How long an inference node certificate is valid, in days (1 to 365); NULL means
    # the default of 30. A change applies to certificates issued or renewed after it.
    inference_node_certificate_lifetime_days: Mapped[int | None] = mapped_column(
        Integer(), nullable=True
    )
    # DNS names and IP addresses an operator adds to the certificates browsers and API
    # clients and inference nodes see (the edge's edge-control-plane and
    # edge-inference-api), beside the machine's addresses and the
    # control-plane address for inference nodes: a DNS name or a virtual IP the
    # machine's own addresses do not include. Validated, deduplicated and at most 32 by
    # the command that writes it; empty means none. A PostgreSQL text array (a JSON
    # list on the tests' SQLite), as login_methods.
    additional_certificate_names: Mapped[list[str]] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"),
        nullable=False,
        # The database default (an empty array) is migration 0073's: SQLite cannot
        # parse it, so the model carries only the Python default.
        default=list,
    )
    # The lowest TLS version the edge accepts on each of its two ports, "1.2" or "1.3";
    # NULL means the default of 1.2. Inference nodes speak TLS 1.3 whatever this says.
    # API_MINIMUM_TLS_VERSION and ADMIN_MINIMUM_TLS_VERSION in
    # the deployment override them (control_plane.edge_tls_policy).
    inference_port_minimum_tls_version: Mapped[str | None] = mapped_column(String(3))
    control_plane_port_minimum_tls_version: Mapped[str | None] = mapped_column(String(3))
    # Alert notifications (docs/architecture/metrics-and-observability.md), edited on the
    # Notifications page. ``alertmanager_config``: the operator's Alertmanager
    # configuration as written, secrets as ${NAME} references whose values are the
    # encrypted ``alertmanager_dotenv`` row of ``control_plane_secrets``; NULL runs the
    # shipped default, which sends nothing. ``alertmanager_templates``: the operator's
    # notification templates ({{ define }} blocks); NULL uses Alertmanager's built-in
    # ones. Both are text the control plane fills in, checks with amtool and hands to
    # Alertmanager; it acts on nothing inside them.
    alertmanager_config: Mapped[str | None] = mapped_column(Text, nullable=True)
    alertmanager_templates: Mapped[str | None] = mapped_column(Text, nullable=True)
    # The beta features an administrator switched on under Configuration -> Beta
    # features, by their name in control_plane.feature_flags (availability ``beta``),
    # each switched on its own. Empty: every beta feature is off. A PostgreSQL text
    # array (a JSON list on the tests' SQLite); the command that writes it refuses a
    # name the registry does not list.
    beta_features_enabled: Mapped[list[str]] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"),
        nullable=False,
        # The database default (an empty array) is migration 0105's.
        default=list,
    )


class CertificateAuthorityRow(Base):
    """A root certificate this control plane issues every certificate from.

    One is ``active`` (it signs); during a rotation the previous one is ``retiring``
    (still trusted, signs nothing) until no valid certificate it signed remains, then
    ``retired``. The private key is AES-GCM ciphertext under the configuration
    encryption key, its associated data bound to this row's id, so a database backup
    alone signs nothing. docs/architecture/certificate-management.md.
    """

    __tablename__ = "certificate_authorities"
    __table_args__ = (
        CheckConstraint(
            "state IN ('active', 'retiring', 'retired')",
            name="ck_certificate_authorities_state",
        ),
        # One active root at a time: the instance that loses the first-start race
        # rolls back and reads the winner's row.
        Index(
            "uq_certificate_authorities_one_active",
            "state",
            unique=True,
            postgresql_where=text("state = 'active'"),
            sqlite_where=text("state = 'active'"),
        ),
    )

    certificate_authority_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True)
    common_name: Mapped[str] = mapped_column(String(255), nullable=False)
    certificate_pem: Mapped[str] = mapped_column(Text, nullable=False)
    sha256_fingerprint: Mapped[str] = mapped_column(String(64), nullable=False, unique=True)
    encrypted_private_key: Mapped[str] = mapped_column(Text, nullable=False)
    state: Mapped[str] = mapped_column(String(16), nullable=False)
    not_valid_before: Mapped[datetime] = mapped_column(DateTime(timezone=True), nullable=False)
    not_valid_after: Mapped[datetime] = mapped_column(DateTime(timezone=True), nullable=False)
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), nullable=False)
    retired_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True), nullable=True)


class IssuedCertificateRow(Base):
    """One certificate issued from a root: a server certificate for one of the edge
    proxy's endpoints, or an inference node certificate.

    Server certificates carry their private key (the edge proxy presents it), encrypted
    like the root's; an inference node certificate carries none, because its key never
    leaves the node. ``revoked_at`` is the revocation every verifier checks.
    """

    __tablename__ = "issued_certificates"
    __table_args__ = (
        CheckConstraint(
            "certificate_kind IN ('server', 'inference-node')",
            name="ck_issued_certificates_kind",
        ),
        CheckConstraint(
            "source IN ('issued', 'uploaded', 'provisioned')",
            name="ck_issued_certificates_source",
        ),
        CheckConstraint(
            "(certificate_kind = 'inference-node') = (inference_node_id IS NOT NULL)",
            name="ck_issued_certificates_node_names_node",
        ),
        CheckConstraint(
            "(certificate_kind = 'server') = (endpoint IS NOT NULL)",
            name="ck_issued_certificates_server_names_endpoint",
        ),
        Index("ix_issued_certificates_node", "inference_node_id", "not_valid_after"),
        Index("ix_issued_certificates_endpoint", "endpoint", "not_valid_after"),
        # A serial is unique among the certificates our roots issued; an uploaded or
        # provisioned certificate carries its own CA's serial, and one is stored once
        # per surface it serves.
        Index(
            "uq_issued_certificates_issued_serial",
            "serial_number",
            unique=True,
            postgresql_where=text("source = 'issued'"),
            sqlite_where=text("source = 'issued'"),
        ),
        # The certificate source of a client-facing surface: at most one uploaded or
        # provisioned certificate per endpoint is in use (unrevoked); none means the
        # one issued from our root (Built-in).
        Index(
            "uq_issued_certificates_one_public_in_use",
            "endpoint",
            unique=True,
            postgresql_where=text("source IN ('uploaded', 'provisioned') AND revoked_at IS NULL"),
            sqlite_where=text("source IN ('uploaded', 'provisioned') AND revoked_at IS NULL"),
        ),
    )

    issued_certificate_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True)
    certificate_kind: Mapped[str] = mapped_column(String(16), nullable=False)
    # Who issued it: our root ('issued'), or the operator ('uploaded') or the installer
    # ('provisioned'), in which case certificate_authority_id is NULL. An uploaded or
    # provisioned certificate serves one client-facing endpoint ('edge-inference-api' or
    # 'edge-control-plane') while revoked_at is NULL; revoked_at is when it was taken out
    # of service (another source chosen, or replaced), and equals issued_at for
    # provisioned files read while another source was chosen.
    source: Mapped[str] = mapped_column(String(16), nullable=False, default="issued")
    certificate_authority_id: Mapped[uuid.UUID | None] = mapped_column(
        ForeignKey("certificate_authorities.certificate_authority_id"), nullable=True
    )
    # The inference node an inference node certificate names. Deliberately no foreign
    # key to inference_nodes: a new node's certificate is issued at enrollment, before
    # its first hello creates its inference_nodes row, and that row's hello-reported
    # columns cannot be filled earlier without invented values.
    inference_node_id: Mapped[uuid.UUID | None] = mapped_column(Uuid, nullable=True)
    # The edge proxy endpoint a server certificate is for: 'edge-inference-api' (the
    # inference port: the inference API and every inference node connection) or
    # 'edge-control-plane' (the control plane port).
    endpoint: Mapped[str | None] = mapped_column(String(64), nullable=True)
    serial_number: Mapped[str] = mapped_column(String(64), nullable=False)
    # The leaf; for an uploaded or provisioned certificate the leaf followed by the rest
    # of the chain the operator or the installer gave.
    certificate_pem: Mapped[str] = mapped_column(Text, nullable=False)
    sha256_fingerprint: Mapped[str] = mapped_column(String(64), nullable=False)
    subject_alternative_names: Mapped[list[str]] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"), nullable=False
    )
    encrypted_private_key: Mapped[str | None] = mapped_column(Text, nullable=True)
    not_valid_before: Mapped[datetime] = mapped_column(DateTime(timezone=True), nullable=False)
    not_valid_after: Mapped[datetime] = mapped_column(DateTime(timezone=True), nullable=False)
    issued_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), nullable=False)
    revoked_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True), nullable=True)


class InferenceNodeJoinTokenRow(Base):
    """One join token from the Add Inference Node dialog: single use, 15 minutes.

    Only the token's SHA-256 digest is stored; the token itself is shown once and
    never kept. ``used_at`` and ``used_by_inference_node_id`` record the join that
    consumed it. ``join_token_purpose`` says what the token may join: an inference node
    (``inference-node``), the one purpose there is.
    """

    __tablename__ = "inference_node_join_tokens"
    __table_args__ = (
        CheckConstraint(
            "join_token_purpose IN ('inference-node')",
            name="ck_inference_node_join_tokens_purpose",
        ),
    )

    join_token_sha256: Mapped[str] = mapped_column(String(64), primary_key=True)
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), nullable=False)
    expires_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), nullable=False)
    created_by_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid, nullable=True)
    used_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True), nullable=True)
    used_by_inference_node_id: Mapped[uuid.UUID | None] = mapped_column(Uuid, nullable=True)
    join_token_purpose: Mapped[str] = mapped_column(
        String(64), nullable=False, default="inference-node", server_default="inference-node"
    )


class MachineLocationColumns:
    """Where a machine is on the map: the same columns on ``inference_nodes`` and
    ``control_plane_nodes`` (docs/architecture/data-architecture.md).

    The ``ip_location_*`` columns are the license server's IP geolocation of the
    machine's ``observed_public_address``, written by every control-plane backend
    instance's location lookup (``control_plane.ip_locations``): the address it was for,
    the coordinates (both or neither), city and country code (each NULL when the license
    server named none), and when the license server answered. With no location, the
    reason in operator words with the next step is in ``ip_location_unavailable_reason``,
    and the error report a failed lookup wrote is in ``ip_location_error_report_id``.

    ``location_mode`` says which location the map shows: ``automatic`` (the IP location)
    or ``manual`` (``manual_location_latitude`` and ``manual_location_longitude``, set by
    an operator). ``automatic`` stores no manual coordinates and ``manual`` stores both,
    the rule ``control_plane_nodes.control_plane_address_mode`` follows.
    """

    ip_location_address: Mapped[str | None] = mapped_column(String(64))
    ip_location_latitude: Mapped[float | None] = mapped_column(Double)
    ip_location_longitude: Mapped[float | None] = mapped_column(Double)
    ip_location_city: Mapped[str | None] = mapped_column(String(255))
    ip_location_country_code: Mapped[str | None] = mapped_column(String(2))
    ip_location_looked_up_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # Operator words: why there is no IP location. Cropped, never refused.
    ip_location_unavailable_reason: Mapped[str | None] = mapped_column(Text)
    ip_location_error_report_id: Mapped[str | None] = mapped_column(String(64))
    location_mode: Mapped[str] = mapped_column(
        String(16), nullable=False, default="automatic", server_default="automatic"
    )
    manual_location_latitude: Mapped[float | None] = mapped_column(Double)
    manual_location_longitude: Mapped[float | None] = mapped_column(Double)


def machine_location_check_constraints(table_name: str) -> tuple[CheckConstraint, ...]:
    """The checks of ``MachineLocationColumns`` on one table, named after the table."""
    return (
        CheckConstraint(
            "(ip_location_latitude IS NULL) = (ip_location_longitude IS NULL)",
            name=f"ck_{table_name}_ip_location_coordinates",
        ),
        CheckConstraint(
            "location_mode IN ('automatic', 'manual')",
            name=f"ck_{table_name}_location_mode",
        ),
        # 'automatic' stores no manual coordinates: a value there would be read as the
        # location by a reader that skipped the mode. 'manual' stores both.
        CheckConstraint(
            "(location_mode = 'automatic' AND manual_location_latitude IS NULL "
            "AND manual_location_longitude IS NULL) OR (location_mode = 'manual' "
            "AND manual_location_latitude IS NOT NULL "
            "AND manual_location_longitude IS NOT NULL)",
            name=f"ck_{table_name}_manual_location",
        ),
    )


class ControlPlaneNodeRow(MachineLocationColumns, Base):
    """One control-plane machine: its identity, and its addresses and ports as the
    machine itself reports them.

    The home of a machine's addresses and ports is its config file
    (/etc/onprem-ai/control-plane/config.env). The machine writes the ones it runs with
    into this row at every start, so any control-plane backend instance can show every
    machine's; nothing else writes them (control_plane.control_plane_address):

    - ``control_plane_address``: the address inference nodes dial the machine by, its
      setting NODE_CONNECT_ADDRESS. ``control_plane_address_mode`` is 'manual' with it,
      and 'automatic' without: the nodes then dial ``lan_address_detected``. The
      address in effect becomes the machine's endpoint row on the topology
      (``control_plane_endpoints``).
    - ``api_address`` and ``admin_address``: its settings API_ADDRESS and ADMIN_ADDRESS,
      NULL when they are not set.
    - ``api_https_port`` and ``admin_https_port``: its published ports, and
      ``node_connect_https_port``: the port inference nodes dial, the API port when they
      have none of their own. NULL until the machine started with a release that reports
      them.

    ``lan_address_*`` and ``other_lan_addresses_detected`` are what the machine's own
    detector last answered, reported at registration and at every heartbeat: the file
    the detector writes is readable only on its own machine. ``api_http_port`` is
    reported with them: the port the API answers on over plain HTTP, NULL while the
    machine allows only HTTPS.

    ``observed_public_address`` is the address the license server saw for this
    machine's outbound traffic, asked by the machine's control-plane backend instances
    at start and every 15 minutes (``control_plane.public_address``), with the time the
    answer arrived: the same two columns ``inference_nodes`` has. Where the machine is
    (``MachineLocationColumns``) is looked up from it.

    ``config_file_*`` and ``previous_admin_https_port`` are what onprem-ai-ctl on the
    machine last said of the config file: the lines for the addresses and ports (NAME=value;
    NULL without a file), its mistakes, and the names of the settings that somebody edited
    and did not apply. They are only shown; nothing runs by them.

    ``settings_change_*`` is the last change of the addresses and ports asked for in the UI,
    the API or MCP, and what became of it (``control_plane.network_settings_change``). These
    columns are the request and its outcome, never the settings in effect: the machine
    writes the values into its config file. ``settings_change_state``: 'requested' = the
    machine did not begin, 'applying' = its services restart, 'applied' = in effect,
    'refused' = nothing was changed, 'taken-back' = the control plane was not healthy with
    it, and settings and config file are as before, 'not-taken' = the machine did not react,
    and nothing was changed.
    """

    __tablename__ = "control_plane_nodes"
    __table_args__ = (
        CheckConstraint(
            "control_plane_address_mode IN ('automatic', 'manual')",
            name="ck_control_plane_nodes_cp_address_mode",
        ),
        # 'automatic' stores no address: a value there would be read as the address
        # by a reader that skipped the mode.
        CheckConstraint(
            "control_plane_address_mode = 'manual' OR control_plane_address IS NULL",
            name="ck_control_plane_nodes_cp_address_manual",
        ),
        CheckConstraint(
            "settings_change_state IN ('requested', 'applying', 'applied', 'refused', "
            "'taken-back', 'not-taken')",
            name="ck_control_plane_nodes_settings_change_state",
        ),
        *machine_location_check_constraints("control_plane_nodes"),
    )

    control_plane_node_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True)
    hostname: Mapped[str] = mapped_column(String(255))
    first_registered_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    last_registered_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    control_plane_address_mode: Mapped[str] = mapped_column(
        String(16), nullable=False, default="automatic", server_default="automatic"
    )
    control_plane_address: Mapped[str | None] = mapped_column(String(255))
    # The LAN address the machine's detector last answered; NULL when it found none
    # (the reason is in the next column) or before the machine reported.
    lan_address_detected: Mapped[str | None] = mapped_column(String(255))
    # Operator words: why the detector gave no LAN address. Cropped, never refused.
    lan_address_detection_unavailable_reason: Mapped[str | None] = mapped_column(Text)
    # When the machine last reported its detection; NULL before it ever did.
    lan_address_reported_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # The machine's /etc/machine-id, as an inference node reports its own: one machine
    # has one id whichever plane runs on it. NULL until this control plane node read it.
    machine_id: Mapped[str | None] = mapped_column(String(64))
    # The IP addresses of the machine's other network interfaces, beside
    # lan_address_detected (the one of its default route); NULL until the machine
    # reported with a release that knows them.
    other_lan_addresses_detected: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(none_as_null=True), "sqlite")
    )
    api_address: Mapped[str | None] = mapped_column(String(255))
    api_https_port: Mapped[int | None] = mapped_column(Integer)
    api_http_port: Mapped[int | None] = mapped_column(Integer)
    node_connect_https_port: Mapped[int | None] = mapped_column(Integer)
    admin_address: Mapped[str | None] = mapped_column(String(255))
    admin_https_port: Mapped[int | None] = mapped_column(Integer)
    # The address the license server saw for this machine's outbound traffic, and when
    # the answer arrived; NULL until one did (an air-gapped machine never has one).
    observed_public_address: Mapped[str | None] = mapped_column(String(64))
    observed_public_address_observed_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True)
    )
    config_file_reported_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    config_file_lines: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(none_as_null=True), "sqlite")
    )
    config_file_mistakes: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(none_as_null=True), "sqlite")
    )
    config_file_edits_not_applied: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(none_as_null=True), "sqlite")
    )
    # Open beside admin_https_port until somebody signed in on that; NULL when none is.
    previous_admin_https_port: Mapped[int | None] = mapped_column(Integer)
    # Open until every inference node uses node_connect_https_port; NULL when none is.
    previous_node_connect_https_port: Mapped[int | None] = mapped_column(Integer)
    # The same id on every machine the change was asked for.
    settings_change_id: Mapped[uuid.UUID | None] = mapped_column(Uuid)
    settings_change_requested_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True)
    )
    # NAME=value; no value gives the setting its default.
    settings_change_lines: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(none_as_null=True), "sqlite")
    )
    # The names of config_file_edits_not_applied that the user agreed to apply too.
    settings_change_also_apply_edits: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(none_as_null=True), "sqlite")
    )
    settings_change_state: Mapped[str | None] = mapped_column(String(16))
    settings_change_message: Mapped[str | None] = mapped_column(Text)
    settings_change_error_report_id: Mapped[str | None] = mapped_column(String(64))
    settings_change_ended_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))


class ControlPlaneTopologyRow(Base):
    __tablename__ = "control_plane_topology"

    singleton_key: Mapped[int] = mapped_column(primary_key=True)
    topology_revision: Mapped[int] = mapped_column(BigInteger)
    updated_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class ControlPlaneEndpointRow(Base):
    __tablename__ = "control_plane_endpoints"

    control_plane_endpoint_id: Mapped[uuid.UUID] = mapped_column(
        Uuid, primary_key=True, default=uuid.uuid4
    )
    control_plane_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(CONTROL_PLANE_NODE_ID_FK), index=True
    )
    management_address: Mapped[str] = mapped_column(String(255))
    management_port: Mapped[int] = mapped_column()
    enabled: Mapped[bool] = mapped_column(Boolean, default=True)
    updated_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class ControlPlaneBackendInstanceRow(Base):
    __tablename__ = "control_plane_backend_instances"

    cp_backend_instance_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True)
    control_plane_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(CONTROL_PLANE_NODE_ID_FK), index=True
    )
    process_started_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    lease_renewed_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    lease_expires_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), index=True)
    process_ended_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # The control-plane version this process runs, written when it registers (the
    # version of a running process never changes); the Updates page lists it per
    # control-plane machine. NULL for a process registered before it was recorded.
    control_plane_version: Mapped[str | None] = mapped_column(String(64), nullable=True)
    # The processor architecture this process runs on, in the release targets'
    # spelling (amd64, arm64), written when it registers: the update API names each
    # control-plane machine with it (docs/architecture/updates.md). NULL for a
    # process registered before it was recorded.
    architecture: Mapped[str | None] = mapped_column(String(32), nullable=True)


class ObservedInferenceNodeMaintenanceRow(Base):
    """The maintenance an inference node last reported (observed).

    One row per node of a release that reports maintenance; a node without a row takes
    work. The node owns its maintenance: every snapshot replaces the row, and writing it
    changes nothing on the node. Start and end maintenance with
    POST /api/v1/inference-nodes/start-maintenance and end-maintenance.
    """

    __tablename__ = "observed_inference_node_maintenance"
    __table_args__ = (
        CheckConstraint(
            "phase IN ('accepting-work', 'entering-maintenance', 'in-maintenance')",
            name="ck_observed_inference_node_maintenance_phase",
        ),
        CheckConstraint(
            "reason IS NULL OR reason IN ('operator-requested', 'software-update', 'machine-shutdown')",
            name="ck_observed_inference_node_maintenance_reason",
        ),
        CheckConstraint(
            "requester_kind IS NULL OR requester_kind IN "
            "('control-plane-request', 'node-command-user', 'node-automatic')",
            name="ck_observed_inference_node_maintenance_requester_kind",
        ),
    )

    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK, ondelete="CASCADE"), primary_key=True
    )
    phase: Mapped[str] = mapped_column(String(32))
    # NULL while accepting-work.
    reason: Mapped[str | None] = mapped_column(String(32))
    # The operator's note; NULL when none was given.
    note: Mapped[str | None] = mapped_column(Text)
    # Who started it, NULL while accepting-work: control-plane-request (requester_value
    # is the request id its audit record carries), node-command-user (the local user
    # name), node-automatic (requester_value NULL).
    requester_kind: Mapped[str | None] = mapped_column(String(32))
    requester_value: Mapped[str | None] = mapped_column(String(255))
    # While entering-maintenance: when the node stops the models and jobs still running.
    grace_period_ends_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # When the phase last changed, on the node's clock.
    changed_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    observed_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class InferenceNodeRow(MachineLocationColumns, Base):
    __tablename__ = "inference_nodes"
    __table_args__ = machine_location_check_constraints("inference_nodes")

    inference_node_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True)
    # The name an operator gave the node; NULL when none was given. Never copied from
    # the hostname: a copy goes stale the day the machine is renamed.
    nickname: Mapped[str | None] = mapped_column(String(255))
    # What the node reports on every connection, so it is always current.
    hostname: Mapped[str] = mapped_column(String(255))
    latest_boot_id: Mapped[str] = mapped_column(String(128))
    lifecycle_manager_version: Mapped[str] = mapped_column(String(64))
    # Whether the node's major version is older than this control plane's, as judged at
    # its latest hello (control_plane/software_updates/compatibility.py): the
    # update_required state. Its models keep running and serving; the control plane
    # sends it no desired state but the software update pin, never offers it as a deploy
    # target, and its card names the update. The next hello of a compatible major
    # clears it.
    update_required: Mapped[bool] = mapped_column(Boolean, default=False)
    execution_class: Mapped[str] = mapped_column(String(64))
    container_runtime: Mapped[str] = mapped_column(String(128))
    container_runtime_version: Mapped[str] = mapped_column(String(128))
    supports_dynamic_mig: Mapped[bool] = mapped_column(Boolean, default=False)
    administrative_state: Mapped[str] = mapped_column(String(32), default="active")
    administrative_state_changed_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), default=lambda: datetime.now(UTC)
    )
    observed_state_revision: Mapped[int] = mapped_column(BigInteger, default=0)
    applied_desired_state_revision: Mapped[int] = mapped_column(BigInteger, default=0)
    first_seen_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    latest_snapshot_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    hardware_inventory: Mapped[dict | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    # The node's full provider detections, as reported in NodeHello's
    # capabilities (docs/architecture/hardware-detection.md): each
    # platform-instantiated provider's overall verdict, devices found even
    # when unusable, and every capability with its four-state status and
    # reason. NULL until the node has said hello, and when its hello carries
    # none (hardware discovery failed before any provider was probed).
    provider_detections: Mapped[list | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    # The NVIDIA driver version ("595.71.05") and the CUDA version that driver supports
    # ("13.2"), each exactly as the node's NVIDIA detection read it in its latest
    # NodeHello. NULL when the node reported no such version: no NVIDIA GPU, a driver
    # it could not read, or no hello since the column was added. A deploy compares them
    # with the deploy profile's minimums.
    nvidia_driver_version: Mapped[str | None] = mapped_column(String(64))
    nvidia_cuda_version: Mapped[str | None] = mapped_column(String(64))
    # The node's inference-engine detections, as reported in NodeHello's
    # capabilities: one presence check per engine the node can start as a
    # host process — detected with the engine's own version spelling, or
    # not detected with the reason and next step. NULL until the node has
    # said hello; every hello carries one check per engine the node can start.
    inference_engine_detections: Mapped[list | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    # What the node's container-runtime probe ran and what came back: the
    # probe's reason (the contract's container_runtime_error) and one
    # evidence entry per ordered check. NULL until the node has said hello;
    # every hello carries the probe.
    container_runtime_probe: Mapped[dict | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    # How this node's software is running: "installed" (from a release
    # directory) or "development" (from a working tree). Empty until the
    # node has said hello.
    installation: Mapped[str] = mapped_column(String(32), default="")
    # Why the node itself says a software update cannot run on it now, in
    # operator words with the next step (NodeCapabilities.
    # software_update_unavailable_reason). Replaced by every hello, so a fixed
    # node clears it; NULL when the node reports nothing in the way.
    software_update_unavailable_reason: Mapped[str | None] = mapped_column(Text)
    # The node's GPU health monitoring state as its latest snapshot reported:
    # "running", "not_applicable" (no NVIDIA GPU or no container runtime, so
    # the node collects no GPU health metrics by design), or "failed" (the
    # exporter should run but does not). NULL until the node has reported
    # one: a node that has not is not read as either.
    gpu_health_monitoring_state: Mapped[str | None] = mapped_column(String(16))
    # The complete operator-facing reason, including the exporter's own error,
    # when the state is "failed"; NULL otherwise.
    gpu_health_monitoring_failure_reason: Mapped[str | None] = mapped_column(Text)
    # The error report the failure wrote, to open from the Servers page;
    # NULL when the failure wrote none.
    gpu_health_monitoring_error_report_id: Mapped[str | None] = mapped_column(String(64))
    victoria_metrics_connection: Mapped[dict | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    inference_gateway_connection: Mapped[dict | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    # The node's own report of its management-stream connection: the
    # control-plane management address it dialed and the phase at reporting
    # time. The report names the endpoint — the session-lease view in
    # ``connection_status`` remains the authoritative liveness signal,
    # because a node cannot report over a stream that is down.
    management_connection: Mapped[dict | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    # The node's own report of its latest new connection to the control plane for a
    # file transfer: CONNECTED after an attempt that reached the control plane, FAILED
    # with the reason when it could not open one. A held management stream can stay up
    # while every new connection fails (a certificate that no longer names the address
    # the node dials), so this is the one place that shows it. NULL until reported.
    file_transfers_connection: Mapped[dict | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    desired_state_error: Mapped[dict | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    # Revision of the complete DesiredState most recently built for this node. It only
    # advances when the desired-state fingerprint changes or an operator forces a retry.
    desired_state_revision: Mapped[int] = mapped_column(BigInteger, default=0)
    desired_state_fingerprint: Mapped[str | None] = mapped_column(String(64))
    # The node's StorageInventory list as reported in its latest NodeSnapshot.
    storage_inventory: Mapped[list | None] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    # Where the node keeps its files, as reported in its latest NodeSnapshot. NULL until
    # the node has reported them.
    data_directories: Mapped[dict | None] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    # The address the license server saw for this node's egress, and when the node
    # received that answer, as the node's latest snapshot reported them. NULL when never
    # observed: an air-gapped node, or a license server without the endpoint.
    # Diagnostic only; nothing ever connects to it.
    observed_public_address: Mapped[str | None] = mapped_column(String(64))
    observed_public_address_observed_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True)
    )


    @hybrid_property
    def display_name(self) -> str:
        """The node's name wherever it is shown: its nickname, or its hostname when it
        has none. Derived, never stored."""
        return self.nickname or self.hostname

    @display_name.inplace.expression
    @classmethod
    def _display_name_expression(cls) -> ColumnElement[str]:
        return func.coalesce(cls.nickname, cls.hostname)

class InferenceNodeSessionRow(Base):
    __tablename__ = "inference_node_sessions"

    inference_node_session_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True)
    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), index=True
    )
    control_plane_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(CONTROL_PLANE_NODE_ID_FK), index=True
    )
    cp_backend_instance_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey("control_plane_backend_instances.cp_backend_instance_id"), index=True
    )
    inference_node_boot_id: Mapped[str] = mapped_column(String(128))
    connected_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    lease_renewed_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    lease_expires_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), index=True)
    ended_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    end_reason: Mapped[str | None] = mapped_column(String(255))
    # Set only when a failure ended the session: its error code and the error report
    # written for it. The Servers page shows them on a disconnected node's card. NULL for
    # every session that ended normally, and for every session before migration 0053.
    end_error_code: Mapped[str | None] = mapped_column(String(128))
    end_error_report_id: Mapped[str | None] = mapped_column(String(64))
    # The management stream's source address as this control plane saw it when it admitted
    # the stream. Through port mapping or a load balancer it can be a gateway's address,
    # never more than "as seen by the control plane". NULL when the transport named no
    # network address (a Unix socket).
    observed_lan_address: Mapped[str | None] = mapped_column(String(64))


class InferenceNodeHardwareIdentityRow(Base):
    """One node registration's hardware fingerprint signals and first match.

    The signals arrive with the hardware inventory; the row is written the first
    time a registration answers them and refreshed on every later answer. The
    single-value tiers carry their normalized match keys as plain columns (the
    operator-visible read and a future index); the raw values as reported stay
    in the ``signals`` JSON beside the set tiers. The ladder runs once, on the
    first answer -- that is when a machine that removed and reinstalled its node
    software appears as a brand-new id -- and its outcome is stored beside the
    signals with the tier it answered from; the resolution records the
    operator's answer to the proposal.
    """

    __tablename__ = "inference_node_hardware_identity"

    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), primary_key=True
    )
    # The raw signals as reported, plus the set tiers (GPU UUIDs, disk serials,
    # MAC addresses), each null or empty when the node answered an absence.
    signals: Mapped[dict] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    # The single-value tiers' normalized match keys.
    tpm_ek_public_key: Mapped[str | None] = mapped_column(String(4096))
    product_uuid: Mapped[str | None] = mapped_column(String(128))
    system_serial: Mapped[str | None] = mapped_column(String(256))
    board_serial: Mapped[str | None] = mapped_column(String(256))
    chassis_serial: Mapped[str | None] = mapped_column(String(256))
    machine_id: Mapped[str | None] = mapped_column(String(128))
    answered_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # The first answer's ladder outcome: no_match, single_candidate, ambiguous.
    match_status: Mapped[str | None] = mapped_column(String(32))
    # The canonical tier name the match answered from.
    matched_tier: Mapped[str | None] = mapped_column(String(64))
    # The candidate registrations, as a JSON list of inference node ids.
    candidate_inference_node_ids: Mapped[dict | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    matched_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # The operator's answer to a stored proposal: confirmed or declined, with
    # the administrator who answered and when.
    resolution: Mapped[str | None] = mapped_column(String(16))
    resolved_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    resolved_by_username: Mapped[str | None] = mapped_column(String(255))


class DesiredInferenceNodeCachedFileSetRow(Base):
    """Cached file sets the control plane wants on one inference node (desired): pinned
    files from one source the node downloads once into its file cache and keeps, of
    every content kind (docs/architecture/model-weight-providers.md). The node keeps exactly the
    sets listed here and removes from its disk a set no longer listed once no replica or
    job names it; the files are required state, downloaded again only when lost."""

    __tablename__ = "desired_inference_node_cached_file_sets"
    __table_args__ = (
        CheckConstraint(
            "content_kind IN ('model-weights', 'benchmarks')",
            name="ck_desired_inference_node_cached_file_sets_content_kind",
        ),
    )

    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), primary_key=True, index=True
    )
    # A provider directory name (control_plane.model_weight_providers): where and how the
    # files are addressed.
    provider: Mapped[str] = mapped_column(String(64), primary_key=True)
    # Identity and directory name on the node, derived from the source by its provider
    # (control_plane.model_weight_providers).
    cache_key: Mapped[str] = mapped_column(String(255), primary_key=True)
    # What the files are used for: 'model-weights' (an inference engine loads them, a
    # replica mounts them) or 'benchmarks' (a benchmark load generator reads them, a
    # replica job mounts them). The download is the same for both.
    content_kind: Mapped[str] = mapped_column(String(32))
    # The model catalog the set was first requested from, whose provider signing policy
    # the node verifies it with; NULL for a set no catalog requested.
    model_catalog_id: Mapped[str | None] = mapped_column(String(64), nullable=True)
    # Where the files are downloaded from (control_plane.model_weight_providers): the
    # provider's repository name, its pinned commit (NULL for a provider without one),
    # and the file selection: NULL downloads every file of the repository, an empty
    # array none.
    repository: Mapped[str] = mapped_column(String(255))
    revision: Mapped[str | None] = mapped_column(String(64), nullable=True)
    files: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"), nullable=True
    )
    # Protobuf enum name, for example RETENTION_POLICY_RETAIN.
    retention_policy: Mapped[str] = mapped_column(String(64))
    requested_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    requested_by_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid)
    # When an operator paused the download; NULL while it is not paused. The node stops a
    # paused download, keeps what it downloaded and starts it again once this is NULL.
    paused_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True), nullable=True)


class DesiredInferenceNodeModelImageRow(Base):
    """Model images the control plane wants present on one inference node (desired)."""

    __tablename__ = "desired_inference_node_model_images"

    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), primary_key=True, index=True
    )
    # Identity: the tagged image reference without its digest, "<repository>:<tag>".
    model_image_id: Mapped[str] = mapped_column(String(512), primary_key=True)
    image_reference: Mapped[str] = mapped_column(String(512))
    # "sha256:<64 hex>"; the node pulls by this digest and verifies against it.
    # The digest the catalog pins the image to; NULL for an image the profile names by
    # its tag only, which each inference node resolves at its first pull and reports.
    # Never a placeholder.
    expected_digest: Mapped[str | None] = mapped_column(String(80), nullable=True)
    # Protobuf enum name, for example RETENTION_POLICY_RETAIN.
    retention_policy: Mapped[str] = mapped_column(String(64))
    requested_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    requested_by_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid)
    # When an operator paused the download; NULL while it is not paused. The node stops a
    # paused download, keeps what it downloaded and starts it again once this is NULL.
    paused_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True), nullable=True)


class DesiredInferenceNodeCachedFileSetProfileRequestRow(Base):
    """One deploy profile that requested one desired cached file set on one inference node.

    A cached file set is one directory on the node, however many deploy profiles need it;
    each profile that asked for it, by a download request or a deploy, has its own row
    here. The row records which catalog content the request was read from, so the node's
    artifacts can be shown by the deploy profile they belong to, and it stays when an
    inference service deployed from the profile is undeployed: the artifacts are still
    the profile's. Removing the cached file set removes its rows.
    """

    __tablename__ = "desired_inference_node_cached_file_set_profile_requests"
    __table_args__ = (
        PrimaryKeyConstraint(
            "inference_node_id",
            "provider",
            "cache_key",
            "model_catalog_id",
            "deploy_profile_path",
            name="pk_desired_inference_node_cached_file_set_profile_requests",
        ),
        ForeignKeyConstraint(
            ["inference_node_id", "provider", "cache_key"],
            [
                "desired_inference_node_cached_file_sets.inference_node_id",
                "desired_inference_node_cached_file_sets.provider",
                "desired_inference_node_cached_file_sets.cache_key",
            ],
            name="fk_cached_file_set_profile_requests_cached_file_set",
        ),
    )

    inference_node_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True)
    provider: Mapped[str] = mapped_column(String(64), primary_key=True)
    cache_key: Mapped[str] = mapped_column(String(255), primary_key=True)
    # The deploy profile's identity: a deploy profile path is unique only within its
    # catalog, so the pair names it, never a concatenated id.
    model_catalog_id: Mapped[str] = mapped_column(String(64), primary_key=True)
    deploy_profile_path: Mapped[str] = mapped_column(String(DEPLOY_PROFILE_PATH_MAX_LENGTH), primary_key=True)
    # The profile's content digest at its latest request (the tree digest of its
    # directory, as ``model_catalog_deploy_profiles.deploy_profile_digest``): whether the
    # profile changed since is the comparison of the two, whatever the catalog did.
    deploy_profile_digest: Mapped[str] = mapped_column(String(80))
    # The profile's name and subtitle as its catalog listed them at the latest request,
    # so the group keeps its title after a catalog update drops the profile. NULL when
    # the profile carried none, and for requests recorded before migration 0058.
    deploy_profile_display_name: Mapped[str | None] = mapped_column(String(255))
    deploy_profile_display_subtitle: Mapped[str | None] = mapped_column(String(255))
    # When, and by whom, the profile last requested the weight; a repeated request
    # moves them, the revision, and the display name forward together.
    requested_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    requested_by_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid)


class DesiredInferenceNodeModelImageRequestRow(Base):
    """One deploy profile that requested one desired model image on one inference node.

    The model image's counterpart of ``DesiredInferenceNodeCachedFileSetProfileRequestRow``: one
    image on the node, one row per deploy profile that asked for it.
    """

    __tablename__ = "desired_inference_node_model_image_requests"
    __table_args__ = (
        PrimaryKeyConstraint(
            "inference_node_id",
            "model_image_id",
            "model_catalog_id",
            "deploy_profile_path",
            name="pk_desired_inference_node_model_image_requests",
        ),
        ForeignKeyConstraint(
            ["inference_node_id", "model_image_id"],
            [
                "desired_inference_node_model_images.inference_node_id",
                "desired_inference_node_model_images.model_image_id",
            ],
            name="fk_model_image_requests_model_image",
        ),
    )

    inference_node_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True)
    model_image_id: Mapped[str] = mapped_column(String(512), primary_key=True)
    model_catalog_id: Mapped[str] = mapped_column(String(64), primary_key=True)
    deploy_profile_path: Mapped[str] = mapped_column(String(DEPLOY_PROFILE_PATH_MAX_LENGTH), primary_key=True)
    # The profile's content digest at its latest request, as on the model weight request.
    deploy_profile_digest: Mapped[str] = mapped_column(String(80))
    deploy_profile_display_name: Mapped[str | None] = mapped_column(String(255))
    deploy_profile_display_subtitle: Mapped[str | None] = mapped_column(String(255))
    requested_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    requested_by_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid)


class InferenceNodeSoftwareUpdateRequestRow(Base):
    """One operator's software update request: the who, the exact pin, and
    when -- the append-only origin record every update attempt joins onto.
    The desired row stays authoritative for what is pinned now; this table
    is the history of every pin ever requested.
    """

    __tablename__ = "inference_node_software_update_requests"

    inference_node_software_update_request_id: Mapped[uuid.UUID] = mapped_column(
        Uuid(), primary_key=True, default=uuid.uuid4
    )
    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), index=True
    )
    version: Mapped[str] = mapped_column(String(64))
    manifest_sha256: Mapped[str] = mapped_column(String(64))
    # The update put the node into maintenance first, with the operator's consent
    # (accept_maintenance): false for an update that kept the node's models running.
    enter_maintenance_before_switch: Mapped[bool] = mapped_column(Boolean, default=False)
    requested_by_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid)
    requested_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class ControlPlaneSoftwareUpdateRequestRow(Base):
    """One operator's request to update the control plane itself to one release.

    Written when the request is accepted, before the update-job starts; the
    outcome columns are filled once, when a control-plane backend instance of
    the updated (or rolled-back) stack reads the update-job's final status.
    The update-job's own status file is the live progress; this row is the
    record of who asked for what and how it ended.
    """

    __tablename__ = "control_plane_software_update_requests"

    control_plane_software_update_request_id: Mapped[uuid.UUID] = mapped_column(
        Uuid(), primary_key=True, default=uuid.uuid4
    )
    # The release the control plane ran when the request was made, and the one
    # it was asked to run: exact release spellings (X.Y.Z, X.Y.Z-rc.N).
    from_version: Mapped[str] = mapped_column(String(64))
    target_version: Mapped[str] = mapped_column(String(64))
    manifest_sha256: Mapped[str] = mapped_column(String(64))
    requested_by_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid)
    requested_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # NULL while the update runs; then healthy, failed, or rolled-back (the
    # update-job's terminal phases).
    outcome: Mapped[str | None] = mapped_column(String(32))
    outcome_message: Mapped[str | None] = mapped_column(Text)
    finished_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # The error report written for an unexpected failure; NULL for a success,
    # an expected failure, or an update still running.
    error_report_id: Mapped[str | None] = mapped_column(String(64))


class SoftwareUpdateNoticeRow(Base):
    """One phase of one update attempt, exactly as the node reported it over
    its management stream -- the durable history the transient bus delivery
    never kept. An attempt's phases are the notices between its request and
    the next request.
    """

    __tablename__ = "software_update_notices"
    __table_args__ = (
        UniqueConstraint("event_id", name="uq_software_update_notices_event_id"),
        Index("ix_software_update_notices_node_sequence", "inference_node_id", "event_sequence"),
    )

    software_update_notice_id: Mapped[uuid.UUID] = mapped_column(
        Uuid(), primary_key=True, default=uuid.uuid4
    )
    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), index=True
    )
    phase: Mapped[str] = mapped_column(String(32))
    # Operator words, as the node reported them. Cropped, never refused.
    message: Mapped[str] = mapped_column(Text)
    occurred_at: Mapped[datetime] = mapped_column(DateTime(timezone=True), index=True)
    # The node's event id: a replayed notice after a reconnect is ignored rather than
    # stored twice.
    event_id: Mapped[str] = mapped_column(String(64))
    # The notice's place in the node's software update event stream; the highest one
    # held is the stream's resume cursor in ControlHello.
    event_sequence: Mapped[int] = mapped_column(BigInteger)


class DesiredInferenceNodeLifecycleManagerReleaseRow(Base):
    """The lifecycle manager release the control plane wants one inference node to run.

    One row per inference node: an exact pin (the clean release version plus the
    SHA-256 of that release's manifest, exactly as the distribution service
    publishes it), written by the software update request and carried in every
    built desired state until an operator changes or clears it. PostgreSQL stays
    authoritative for the pin; the distribution service is only read to validate
    an offered release before it is pinned.
    """

    __tablename__ = "desired_inference_node_lifecycle_manager_releases"

    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), primary_key=True
    )
    # Clean release number, e.g. "3.1.0"; an rc number never appears here.
    version: Mapped[str] = mapped_column(String(32))
    # SHA-256 of releases/v<version>/manifest.json, 64 hex characters.
    manifest_sha256: Mapped[str] = mapped_column(String(64))
    # The update needs the node in maintenance before it switches: a
    # maintenance_for_update rule matched and the operator consented. Sent as the pin's
    # enter_maintenance_before_switch.
    enter_maintenance_before_switch: Mapped[bool] = mapped_column(Boolean, default=False)
    requested_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    requested_by_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid)
    # The node went back to its previous release after it switched to this one (its
    # rolled-back notice). The control plane sends this pin no more, so the node does
    # not update, stop its models and roll back again on every connection; a new
    # request clears it.
    rolled_back_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True), nullable=True)


class ObservedInferenceNodeCachedFileSetRow(Base):
    """Cached file sets actually present on one inference node (observed): every
    directory under its file cache's provider directories, as the node last reported."""

    __tablename__ = "observed_inference_node_cached_file_sets"
    __table_args__ = (
        CheckConstraint(
            "content_kind IS NULL OR content_kind IN ('model-weights', 'benchmarks')",
            name="ck_observed_inference_node_cached_file_sets_content_kind",
        ),
    )

    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), primary_key=True
    )
    # A provider directory name; "" for directories outside every provider directory.
    provider: Mapped[str] = mapped_column(String(64), primary_key=True)
    # The directory's name under its provider directory: the cache key of a set the node
    # made, or the name of a directory it found and did not make.
    directory_name: Mapped[str] = mapped_column(String(255), primary_key=True)
    # NULL for a directory the lifecycle manager did not create.
    cache_key: Mapped[str | None] = mapped_column(String(255))
    # What its files are used for, as the node reported; NULL for a directory the
    # lifecycle manager did not create.
    content_kind: Mapped[str | None] = mapped_column(String(32))
    size_bytes: Mapped[int] = mapped_column(BigInteger)
    # The part of size_bytes no other cached file set on the node shares (sets with the
    # same files share them as hard links): what removing this set frees. NULL when the
    # node did not report it (a node of an earlier release).
    unshared_size_bytes: Mapped[int | None] = mapped_column(BigInteger)
    # Protobuf ResourcePhase enum name, for example RESOURCE_PHASE_READY.
    phase: Mapped[str] = mapped_column(String(64))
    error: Mapped[dict | None] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    observed_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # When a replica that mounted it was last released on the node, as the node
    # reports it. NULL: none since the node records it, a directory the node did not
    # create, or a node of an earlier release.
    last_used_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))


class ObservedInferenceNodeModelImageRow(Base):
    """Model images actually present on one inference node (observed)."""

    __tablename__ = "observed_inference_node_model_images"

    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), primary_key=True
    )
    image_reference: Mapped[str] = mapped_column(String(512), primary_key=True)
    # NULL for images the lifecycle manager did not pull for a desired model image.
    model_image_id: Mapped[str | None] = mapped_column(String(512))
    # NULL until the node has inspected the image and reports its digest.
    digest: Mapped[str | None] = mapped_column(String(80))
    size_bytes: Mapped[int] = mapped_column(BigInteger)
    # Protobuf ResourcePhase enum name, for example RESOURCE_PHASE_READY.
    phase: Mapped[str] = mapped_column(String(64))
    error: Mapped[dict | None] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    observed_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # When a replica that ran it was last released on the node, as the node reports
    # it. NULL: none since the node records it, an image the node did not pull, or a
    # node of an earlier release.
    last_used_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))


DISK_USE_TYPES = (
    "container-images",
    "containers",
    "container-volumes",
    "container-build-cache",
    "console-logs",
    "inference-node-data",
)


class ObservedInferenceNodeDiskUseRow(Base):
    """What one type of stored thing holds on an inference node's disk, as the node's
    latest measurement reported it; each snapshot replaces the node's rows."""

    __tablename__ = "observed_inference_node_disk_use"
    __table_args__ = (
        CheckConstraint(
            "type IN (" + ", ".join(f"'{disk_use_type}'" for disk_use_type in DISK_USE_TYPES) + ")",
            name="ck_observed_inference_node_disk_use_type",
        ),
    )

    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK, ondelete="CASCADE"), primary_key=True
    )
    type: Mapped[str] = mapped_column(String(32), primary_key=True)
    # The filesystem it is on, by its device; NULL when the node could not trace it.
    device: Mapped[str | None] = mapped_column(String(255))
    size_bytes: Mapped[int] = mapped_column(BigInteger)
    # The part nothing uses now; removing it frees the space.
    reclaimable_bytes: Mapped[int] = mapped_column(BigInteger)
    # Why the node could not measure it; the sizes are then 0.
    error: Mapped[dict | None] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    measured_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class DesiredInferenceServiceRow(Base):
    """One inference service: a deploy profile an operator deployed (desired).

    The inference service is the group; its replicas are the rows below and their count
    is the replica count. ``deploy_profile_path`` names the deploy profile this service was
    made from and is deliberately not unique: the catalog is a library of templates, and
    any number of services may be deployed from one of them, each with its own GPUs,
    allocation and lifecycle. It never crosses the wire, exactly as with model weights.

    ``routing_model_id`` is the model name clients send as ``model`` and the API gateway
    routes on. It is a label, not an identity: several services may carry the same one,
    and the same service may have been given a name different from its profile's.
    ``inference_service_id`` remains the only thing that identifies a service.
    """

    __tablename__ = "desired_inference_services"
    __table_args__ = (
        UniqueConstraint(
            "deploy_request_id", name="uq_desired_inference_services_deploy_request_id"
        ),
    )

    # Canonical UUID text. The id crosses the wire as a protobuf string and comes back
    # from the inference node as one, so it is stored as the string it travels as.
    inference_service_id: Mapped[str] = mapped_column(String(64), primary_key=True)
    # The model catalog this service's deploy profile was read from. A deploy profile
    # path is unique only within its catalog, so the origin is this pair, never a
    # concatenated id. Pre-catalog services were deployed from the built-in catalog,
    # which migration 0027 backfilled as the default catalog id. NULL for a service whose
    # profile was sent with its deploy and is in no catalog.
    model_catalog_id: Mapped[str | None] = mapped_column(String(64), nullable=True)
    # Indexed, not unique: the same profile is expected to back several services.
    deploy_profile_path: Mapped[str] = mapped_column(String(DEPLOY_PROFILE_PATH_MAX_LENGTH), index=True)
    # Indexed because resolving "which services answer to this model name" is the API
    # gateway's and the API page's commonest question about this table. Null when neither
    # the deploy request nor the deploy profile gave one: the service is then addressable
    # only by its inference service id.
    routing_model_id: Mapped[str | None] = mapped_column(String(255), index=True)
    # The API gateway path prefixes this service's passthrough APIs answer under, with
    # the routing model id filled in (``/ocr-prod``, ``/ocr-prod/ocr``): what the
    # gateway routes, and what a deploy checks no service of another model name
    # already holds. Set once at deploy. NULL when the service has no passthrough API.
    gateway_path_prefixes: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"), nullable=True
    )
    # For each of ``gateway_path_prefixes``, in the same order, the prefix the engine
    # receives in its place (``/api/v2``, or ``/``). Set with it, NULL with it.
    gateway_upstream_path_prefixes: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"), nullable=True
    )
    # For each of ``gateway_path_prefixes``, in the same order, the container and port
    # its requests go to (the passthrough API's ``container`` and ``port`` in the deploy
    # profile). Set with it, NULL with it.
    gateway_path_upstream_containers: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"), nullable=True
    )
    gateway_path_upstream_ports: Mapped[list[int] | None] = mapped_column(
        ARRAY(Integer()).with_variant(JSON(), "sqlite"), nullable=True
    )
    # The container and port the service's OpenAI and Anthropic requests go to, routed
    # by the request's ``model``; NULL when the service has no such API.
    openai_upstream_container: Mapped[str | None] = mapped_column(Text, nullable=True)
    openai_upstream_port: Mapped[int | None] = mapped_column(Integer, nullable=True)
    anthropic_upstream_container: Mapped[str | None] = mapped_column(Text, nullable=True)
    anthropic_upstream_port: Mapped[int | None] = mapped_column(Integer, nullable=True)
    # The containers and ports the engine publishes its event streams on (the deploy
    # profile's ``engine_events``), paired by position; NULL when it declares none.
    byte_stream_upstream_containers: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"), nullable=True
    )
    byte_stream_upstream_ports: Mapped[list[int] | None] = mapped_column(
        ARRAY(Integer()).with_variant(JSON(), "sqlite"), nullable=True
    )
    # The catalog revision the deploy profile was read at. NULL when the catalog row
    # carried no revision at deploy time; never a placeholder.
    model_catalog_revision_id: Mapped[str | None] = mapped_column(String(80))
    # The deploy profile's whole directory as it was deployed, the operator's file
    # replacements included, stored under deployed-profile-snapshots/<digest>/
    # (control_plane.deployed_profile_snapshots): replicas added later and the smoke
    # test read it, never the catalog. Its tree digest also says whether two services
    # run the same profile content.
    deployed_profile_snapshot_digest: Mapped[str] = mapped_column(String(80))
    # The tree digest of the catalog's deploy profile the deploy read, before the
    # operator's file replacements (as ``model_catalog_deploy_profiles.deploy_profile_digest``).
    # It differs from deployed_profile_snapshot_digest exactly when the service runs an
    # edited profile, and the catalog's current digest differs from it exactly when the
    # catalog changed the profile since the deploy.
    deploy_profile_digest: Mapped[str] = mapped_column(String(80))
    requested_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    requested_by_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid)
    # The id the deploy request carried, minted once per deploy by the caller: a
    # repeated request (a retry, a second click) names the same id and is answered
    # with this service instead of creating another.
    deploy_request_id: Mapped[uuid.UUID] = mapped_column(Uuid)


class DesiredInferenceServiceReplicaRow(Base):
    """One running copy of an inference service on one inference node (desired).

    A service may run several replicas on one inference node, each on its own GPUs: a
    GPU runs at most one replica of a service that is not being removed, which the
    deploy code enforces (``_refuse_a_gpu_named_for_two_replicas`` and the check
    against the service's running replicas).

    ``removal_requested_at`` is set when an operator removes the replica (undeploy, or
    ``set-replicas`` without it): the desired state leaves it out, so the node stops
    it, and the row stays, with its GPU booking, until the node's snapshot no longer
    contains the replica. The ingest deletes it then.
    """

    __tablename__ = "desired_inference_service_replicas"

    inference_service_replica_id: Mapped[str] = mapped_column(String(64), primary_key=True)
    inference_service_id: Mapped[str] = mapped_column(
        ForeignKey("desired_inference_services.inference_service_id"), index=True
    )
    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), index=True
    )
    # The deployment plan this replica runs. The plan is the document, in object
    # storage; this row only points at it.
    deployment_plan_digest: Mapped[str] = mapped_column(
        ForeignKey("deployment_plans.deployment_plan_digest"), index=True
    )
    # Stamped by every restart; the new value changes the replica's spec, which makes
    # the node replace the replica with itself. NULL until the first restart.
    restarted_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    requested_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # When an operator removed the replica; NULL while it is wanted. A removed replica
    # is left out of the desired state and deleted when its node confirms the stop.
    removal_requested_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # The host RAM this replica booked on its inference node when it was deployed: the
    # deploy profile's ``hardware.memory.host_bytes`` (allocated host RAM). A booking,
    # never a measurement: planning reads it to know what the node's RAM has promised,
    # and it does not change when the profile does. It lasts as long as this row, a
    # failed, stopped or removed replica included. NULL when the profile states none.
    # Only what this replica holds for itself: memory that several replicas share (one
    # table that replicas of one deploy profile revision on one node use together) is
    # never written here, not even split among them (docs/architecture/host-ram-allocation.md).
    host_ram_allocated_bytes: Mapped[int | None] = mapped_column(BigInteger)


class DesiredInferenceServiceReplicaGpuAssignmentRow(Base):
    """One GPU one replica runs on, and the VRAM the replica booked on it.

    Replicas of different services may share a GPU: the deploy warns about a GPU without
    enough free VRAM, and never refuses it. A GPU runs at most one replica of one
    service that is not being removed; the deploy code enforces it, because a removed
    replica keeps its booking until its stop is confirmed while a new replica of the
    same service may already book the GPU. Indexed by node and GPU for the lookup of
    what a GPU already carries. Scoped to the node because the node's own inventory is
    what names the GPU; a machine installed again as a new inference node reports the
    same UUIDs while the old node's replicas may still exist.
    """

    __tablename__ = "desired_inference_service_replica_gpu_assignments"
    __table_args__ = (
        PrimaryKeyConstraint(
            "inference_service_replica_id",
            "gpu_uuid",
            name="pk_desired_inference_service_replica_gpu_assignments",
        ),
        Index(
            "ix_desired_inference_service_replica_gpu_assignments_gpu",
            "inference_node_id",
            "gpu_uuid",
        ),
    )

    inference_service_replica_id: Mapped[str] = mapped_column(
        ForeignKey(DESIRED_INFERENCE_SERVICE_REPLICA_ID_FK), primary_key=True
    )
    # The replica's service: what the deploy's check reads to refuse a GPU named for
    # two running replicas of one service.
    inference_service_id: Mapped[str] = mapped_column(
        ForeignKey(
            "desired_inference_services.inference_service_id",
            name="fk_replica_gpu_assignments_service",
        )
    )
    inference_node_id: Mapped[uuid.UUID] = mapped_column(ForeignKey(INFERENCE_NODE_ID_FK))
    # The GPU's UUID as the node reports it (``ComputeDevice.provider_device_id``).
    gpu_uuid: Mapped[str] = mapped_column(String(128), primary_key=True)
    # The GPU's place in the replica's sorted GPU list, the order the plan names them.
    position: Mapped[int] = mapped_column(Integer)
    # The VRAM this replica booked on this GPU when it was deployed: the deploy
    # profile's ``hardware.gpu.memory_bytes_per_device``, recorded beside the plan
    # rendered from the same profile. A booking, never a measurement: planning reads it
    # to know what the GPU has promised, and it does not change when the profile does.
    vram_allocated_bytes: Mapped[int] = mapped_column(BigInteger)
    # The VRAM the replica's engine is held to on this GPU by its own memory flag in the
    # deployment plan (the flag's fraction of this GPU's capacity); NULL when the engine
    # sets none, so nothing holds it to its booking. An index of the plan, like the GPU
    # UUIDs: derived when the plan was rendered, never re-read from the plan.
    vram_engine_limit_bytes: Mapped[int | None] = mapped_column(BigInteger)


class DesiredInferenceServiceReplicaCachedFileSetMountRow(Base):
    """One cached file set one replica's deployment plan mounts.

    An index of the plan, written from the rendering at deploy time, so the desired
    state names the cached file sets the node must hold before starting the replica and
    the artifact removal path can say which replica still references one.
    """

    __tablename__ = "desired_inference_service_replica_cached_file_set_mounts"
    __table_args__ = (
        PrimaryKeyConstraint(
            "inference_service_replica_id",
            "cached_file_set_path",
            name="pk_desired_inference_service_replica_cached_file_set_mounts",
        ),
    )

    inference_service_replica_id: Mapped[str] = mapped_column(
        ForeignKey(DESIRED_INFERENCE_SERVICE_REPLICA_ID_FK), primary_key=True
    )
    # "<provider>/<cache key>", the set's directory under the node's file cache, for
    # example "onprem-ai/org--Model-A--model".
    cached_file_set_path: Mapped[str] = mapped_column(String(320), primary_key=True)
    position: Mapped[int] = mapped_column(Integer)


class DesiredInferenceServiceReplicaModelImageRow(Base):
    """One model image one replica's deployment plan runs; an index of the plan."""

    __tablename__ = "desired_inference_service_replica_model_images"
    __table_args__ = (
        PrimaryKeyConstraint(
            "inference_service_replica_id",
            "model_image_id",
            name="pk_desired_inference_service_replica_model_images",
        ),
    )

    inference_service_replica_id: Mapped[str] = mapped_column(
        ForeignKey(DESIRED_INFERENCE_SERVICE_REPLICA_ID_FK), primary_key=True
    )
    model_image_id: Mapped[str] = mapped_column(String(512), primary_key=True)
    position: Mapped[int] = mapped_column(Integer)


class DesiredInferenceServiceEnvFileAttachmentRow(Base):
    """One env file an operator attached to an inference service, at a position.

    Every replica of the service is rendered with the service's attachments first, in
    this order, then its own; the replica's pinned env files record the result.
    """

    __tablename__ = "desired_inference_service_env_file_attachments"
    __table_args__ = (
        PrimaryKeyConstraint(
            "inference_service_id",
            "position",
            name="pk_desired_inference_service_env_file_attachments",
        ),
    )

    inference_service_id: Mapped[str] = mapped_column(
        ForeignKey("desired_inference_services.inference_service_id"), primary_key=True
    )
    position: Mapped[int] = mapped_column(Integer, primary_key=True)
    env_file_id: Mapped[uuid.UUID] = mapped_column(ForeignKey(ENV_FILE_ID_FK), index=True)


class DesiredInferenceServiceReplicaEnvFileAttachmentRow(Base):
    """One env file an operator attached to one replica, at a position after the
    service's attachments. ``container_path`` is where a ``mounted`` env file appears
    in the replica's containers; NULL for a ``variables`` env file."""

    __tablename__ = "desired_inference_service_replica_env_file_attachments"
    __table_args__ = (
        PrimaryKeyConstraint(
            "inference_service_replica_id",
            "position",
            name="pk_desired_inference_service_replica_env_file_attachments",
        ),
        # Named here: the derived name passes PostgreSQL's 63-character limit.
        Index("ix_desired_replica_env_file_attachments_env_file_id", "env_file_id"),
        CheckConstraint(
            "container_path IS NULL OR container_path LIKE '/%'",
            name="ck_replica_env_file_attachments_container_path",
        ),
    )

    inference_service_replica_id: Mapped[str] = mapped_column(
        ForeignKey(DESIRED_INFERENCE_SERVICE_REPLICA_ID_FK), primary_key=True
    )
    position: Mapped[int] = mapped_column(Integer, primary_key=True)
    env_file_id: Mapped[uuid.UUID] = mapped_column(ForeignKey(ENV_FILE_ID_FK))
    container_path: Mapped[str | None] = mapped_column(String(512), nullable=True)


class DesiredInferenceServiceReplicaPinnedEnvFileRow(Base):
    """One env file version one replica runs with, at its position in the plan's
    ``env_file:`` lists.

    Written when the plan is rendered (deploy) and again by a restart, which pins each
    attached env file's current version. ``env_file_name_as_rendered`` is the filename
    the plan names and stays fixed when the env file is renamed. ``container_path`` is
    where a ``mounted`` env file appears in the replica's containers, fixed with the
    plan; NULL for a ``variables`` env file, which the plan's ``env_file:`` lists name.
    A pinned version that was hard-deleted keeps this row: the replica shows it as
    removed.
    """

    __tablename__ = "desired_inference_service_replica_pinned_env_files"
    __table_args__ = (
        PrimaryKeyConstraint(
            "inference_service_replica_id",
            "position",
            name="pk_desired_inference_service_replica_pinned_env_files",
        ),
        # Named here: the derived names pass PostgreSQL's 63-character limit.
        Index("ix_desired_replica_pinned_env_files_env_file_id", "env_file_id"),
        Index("ix_desired_replica_pinned_env_files_env_file_version_id", "env_file_version_id"),
        CheckConstraint(
            "container_path IS NULL OR container_path LIKE '/%'",
            name="ck_replica_pinned_env_files_container_path",
        ),
    )

    inference_service_replica_id: Mapped[str] = mapped_column(
        ForeignKey(DESIRED_INFERENCE_SERVICE_REPLICA_ID_FK), primary_key=True
    )
    position: Mapped[int] = mapped_column(Integer, primary_key=True)
    env_file_id: Mapped[uuid.UUID] = mapped_column(ForeignKey(ENV_FILE_ID_FK))
    env_file_version_id: Mapped[uuid.UUID] = mapped_column(ForeignKey(ENV_FILE_VERSION_ID_FK))
    env_file_name_as_rendered: Mapped[str] = mapped_column(String(128))
    container_path: Mapped[str | None] = mapped_column(String(512), nullable=True)


class DeploymentPlanRow(Base):
    """One stored deployment plan: its address and format, never its content.

    The plan's files live in object storage under ``deployment-plans/<digest>/``. A plan
    is immutable and content-addressed, so this row and its file rows are written once,
    when the plan is first stored, and shared by every replica that runs the same plan.
    """

    __tablename__ = "deployment_plans"

    # ``tree-<sha256>`` over the plan's files (``control_plane.tree_digest``).
    deployment_plan_digest: Mapped[str] = mapped_column(String(80), primary_key=True)
    deployment_plan_format_version: Mapped[int] = mapped_column(Integer)
    stored_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class DeploymentPlanFileRow(Base):
    """One file of one stored deployment plan: path, size and digest, the index the
    desired state carries so the node can fetch and verify each file."""

    __tablename__ = "deployment_plan_files"
    __table_args__ = (
        PrimaryKeyConstraint(
            "deployment_plan_digest", "relative_path", name="pk_deployment_plan_files"
        ),
    )

    deployment_plan_digest: Mapped[str] = mapped_column(
        ForeignKey("deployment_plans.deployment_plan_digest"), primary_key=True
    )
    relative_path: Mapped[str] = mapped_column(String(1024), primary_key=True)
    size_bytes: Mapped[int] = mapped_column(BigInteger)
    sha256: Mapped[str] = mapped_column(String(64))


class InferenceNodeDeploymentPlanFormatVersionRow(Base):
    """One deployment plan format version an inference node reports it can run.

    Replaced on every NodeHello from ``NodeCapabilities.supported_deployment_plan_format_versions``;
    a node that reports none has no rows and is refused every deploy.
    """

    __tablename__ = "inference_node_deployment_plan_format_versions"
    __table_args__ = (
        PrimaryKeyConstraint(
            "inference_node_id",
            "deployment_plan_format_version",
            name="pk_inference_node_deployment_plan_format_versions",
        ),
    )

    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), primary_key=True
    )
    deployment_plan_format_version: Mapped[int] = mapped_column(Integer, primary_key=True)


class InferenceNodeGpuRow(Base):
    """One GPU in an inference node's latest reported hardware inventory, with the
    attributes a deploy checks against the deploy profile.

    Replaced whenever a NodeSnapshot carries the hardware inventory. ``gpu_uuid`` is the
    GPU's UUID as the inventory reports it, the same key an operator selects GPUs by.
    A node that has not reported its inventory since this table was added has no rows.
    """

    __tablename__ = "inference_node_gpus"
    __table_args__ = (
        PrimaryKeyConstraint("inference_node_id", "gpu_uuid", name="pk_inference_node_gpus"),
    )

    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK), primary_key=True
    )
    gpu_uuid: Mapped[str] = mapped_column(String(128), primary_key=True)
    # The GPU's CUDA compute capability, major.minor ("12.0"); NULL when the node
    # reported none for it.
    compute_capability: Mapped[str | None] = mapped_column(String(16))


class ObservedInferenceServiceReplicaStatusRow(Base):
    """What one inference node reports about one of its replicas (observed).

    Written only when something an operator still needs after a restart changed: a
    snapshot replaces every row of the node, a ``NodeEvent.inference_service_replica``
    upserts one, a ``RESOURCE_KIND_INFERENCE_SERVICE_REPLICA`` result updates
    ``resource_phase`` and ``error``. Progress percent, the elapsed time in the status
    line, and measured VRAM live in Redis instead.
    """

    __tablename__ = "observed_inference_service_replica_statuses"
    # The conventional ix_<table>_<column> name is 64 characters, one over
    # PostgreSQL's 63-character identifier limit; migration 0012 uses this name.
    __table_args__ = (
        Index(
            "ix_observed_inference_service_replica_statuses_node_id",
            "inference_node_id",
        ),
    )

    inference_service_replica_id: Mapped[str] = mapped_column(String(64), primary_key=True)
    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK)
    )
    inference_service_id: Mapped[str] = mapped_column(String(64))
    # InferenceServiceReplicaPhase enum name, for example
    # INFERENCE_SERVICE_REPLICA_PHASE_READY.
    phase: Mapped[str] = mapped_column(String(64))
    # ResourcePhase enum name of the latest ResourceResult; NULL until one arrives.
    resource_phase: Mapped[str | None] = mapped_column(String(64))
    status_message: Mapped[str] = mapped_column(Text)
    # The deploy's console log stream id, as the node minted it; empty when no
    # stream exists. The console_logs package owns what the id means; this row only
    # carries it to the inventory.
    console_log_stream_id: Mapped[str] = mapped_column(String(36), default="")
    # [{gpu_uuid}]; measured use is in Redis.
    gpu_allocations: Mapped[list] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    # [{container_port, host_port, host_address, protocol}]
    port_allocations: Mapped[list] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    # Whether requests can reach this replica through the API gateways, all of them
    # taken together (``InferenceServiceReplicaStatus.inference_gateway_route``),
    # independent of the runtime phase. All four are NULL until the node reports one;
    # each API gateway's own acknowledgement is a row of
    # ``observed_inference_gateway_routes``.
    # InferenceGatewayRoutePhase enum name, for example
    # INFERENCE_GATEWAY_ROUTE_PHASE_ROUTABLE.
    inference_gateway_route_phase: Mapped[str | None] = mapped_column(String(64))
    # The API gateway session that acknowledged the route; NULL when none did.
    inference_gateway_session_id: Mapped[str | None] = mapped_column(String(64))
    inference_gateway_route_changed_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True)
    )
    # Why the route is not routable: {code, message, retryable, context}; NULL when
    # nothing failed.
    inference_gateway_route_error: Mapped[dict | None] = mapped_column(
        JSON().with_variant(JSONB, "postgresql")
    )
    # [{name, state, health, exit_code, restart_count, started_at, status_message,
    #   model_image_id, runtime_container_name, runtime_container_id, runtime_image_id,
    #   finished_at, oom_killed}]
    containers: Mapped[list] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    error: Mapped[dict | None] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    observed_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class ObservedInferenceGatewayRouteRow(Base):
    """One API gateway's acknowledgement of one replica's route, as the replica's node
    reports it (``InferenceServiceReplicaStatus.inference_gateway_routes``): one row per
    replica and API gateway, the API gateway named by the control-plane machine it runs
    on. Replaced with the replica's status; the combined verdict over every API gateway
    is the replica's own row (``inference_gateway_route_phase``)."""

    __tablename__ = "observed_inference_gateway_routes"
    __table_args__ = (
        PrimaryKeyConstraint(
            "inference_service_replica_id",
            "api_gateway_control_plane_node_id",
            name="pk_observed_inference_gateway_routes",
        ),
        ForeignKeyConstraint(
            ["inference_service_replica_id"],
            ["observed_inference_service_replica_statuses.inference_service_replica_id"],
            ondelete="CASCADE",
            name="fk_observed_inference_gateway_routes_replica",
        ),
    )

    inference_service_replica_id: Mapped[str] = mapped_column(String(64))
    # The control-plane machine the API gateway runs on, as its welcome named it.
    api_gateway_control_plane_node_id: Mapped[uuid.UUID] = mapped_column(Uuid)
    # InferenceGatewayRoutePhase enum name.
    phase: Mapped[str] = mapped_column(String(64))
    # The API gateway session that acknowledged the route; NULL when none did yet.
    inference_gateway_session_id: Mapped[str | None] = mapped_column(String(64))
    changed_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # Why this API gateway cannot route to the replica: {code, message, retryable,
    # context}; NULL when nothing failed.
    error: Mapped[dict | None] = mapped_column(JSON().with_variant(JSONB, "postgresql"))


class ObservedInferenceServiceReplicaEventRow(Base):
    """One row of the reconciliation event log an inference node shipped (observed).

    Stored under the node's ``event_id`` so a replayed event after a reconnect is
    harmless, and carrying the node's per-node monotonic ``event_sequence`` so the
    highest one held is the resume cursor in ``ControlHello``.
    """

    __tablename__ = "observed_inference_service_replica_events"
    __table_args__ = (
        # The resume cursor lookup filters by node and orders by sequence; the migration
        # is the source of truth for PostgreSQL and this composite index matches it
        # exactly rather than declaring three separate single-column indexes.
        Index(
            "ix_observed_inference_service_replica_events_node_sequence",
            "inference_node_id",
            "event_sequence",
        ),
        Index(
            "ix_observed_inference_service_replica_events_replica_id",
            "inference_service_replica_id",
        ),
        Index(
            "ix_observed_inference_service_replica_events_service_id",
            "inference_service_id",
            "occurred_at",
        ),
    )

    event_id: Mapped[str] = mapped_column(String(64), primary_key=True)
    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK)
    )
    inference_service_replica_id: Mapped[str] = mapped_column(String(64))
    # The inference service of the event's replica, as the node reported it, so a
    # service's events stay readable after its replicas are removed. NULL when not known:
    # an ``events-lost`` event names no replica, and an event stored before migration 0119
    # whose replica was already gone could not be placed.
    inference_service_id: Mapped[str | None] = mapped_column(String(64))
    event_sequence: Mapped[int] = mapped_column(BigInteger)
    desired_state_revision: Mapped[int] = mapped_column(BigInteger)
    spec_fingerprint: Mapped[str] = mapped_column(String(64))
    transition_id: Mapped[str] = mapped_column(String(64))
    occurred_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # InferenceServiceReplicaPhase enum names.
    phase_from: Mapped[str] = mapped_column(String(64))
    phase_to: Mapped[str] = mapped_column(String(64))
    # phase-changed, docker-call-failed, time-limit-exceeded,
    # cancelled-by-newer-revision, probe-failed, unexpected-exception, events-lost.
    kind: Mapped[str] = mapped_column(String(64))
    error: Mapped[dict | None] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    context: Mapped[dict] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    # Empty on the wire when the node wrote no error report; NULL here.
    error_report_id: Mapped[str | None] = mapped_column(String(64))
    received_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class SmokeTestFailureRow(Base):
    """One distinct smoke test failure and its complete, redacted error message.

    Every check -- pass or fail, its latency, its status code, its reason -- is a
    sample of the ``onprem_ai_control_plane_smoke_test_*`` series in VictoriaMetrics, the one
    home of the checks. This table holds only what a metric cannot: the error text of
    a failed check. Repeats coalesce: the same service failing the same way again
    (``coalescing_key``: the service, the request target, the reason, the status code,
    and the message with its per-request noise removed) raises ``occurrence_count``
    and ``last_occurred_at`` on the existing row instead of adding one, so a model
    that fails every minute for a week is one row, while its per-minute record stays
    in the series.

    Bounded by the retention the operator sets on the Configuration page
    (``control_plane_settings.smoke_test_failure_*``): the age, the message length,
    the total count, and the count per routing model.
    """

    __tablename__ = "smoke_test_failures"
    __table_args__ = (
        Index("ix_smoke_test_failures_last_occurred_at", "last_occurred_at"),
        Index(
            "ix_smoke_test_failures_routing_model_id_last_occurred_at",
            "routing_model_id",
            "last_occurred_at",
        ),
        Index("ix_smoke_test_failures_coalescing_key", "coalescing_key"),
    )

    smoke_test_failure_id: Mapped[uuid.UUID] = mapped_column(
        Uuid, primary_key=True, default=uuid.uuid4
    )
    inference_service_id: Mapped[str] = mapped_column(String(64))
    routing_model_id: Mapped[str] = mapped_column(String(255))
    # The smoke test's own vocabulary: default:openai, default:openai-embeddings,
    # default:anthropic, default:decisions, declared:<path>; the same value as the
    # series' request_target label.
    request_target: Mapped[str] = mapped_column(Text())
    # The series' reason label: the API gateway's rejection reason, or the
    # smoke test's own word when no answer came from the API gateway.
    reason: Mapped[str] = mapped_column(String(64))
    # NULL when the check got no HTTP answer at all.
    status_code: Mapped[int | None] = mapped_column(Integer())
    # Redacted, and capped at the configured length (the beginning and the end
    # kept around a marker) before it is stored.
    error_message: Mapped[str] = mapped_column(Text())
    occurred_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    last_occurred_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    occurrence_count: Mapped[int] = mapped_column(Integer(), default=1)
    coalescing_key: Mapped[str] = mapped_column(String(64))


class ModelCatalogRow(Base):
    """One model catalog: a git repository of deploy profiles on the control plane's
    catalog git server, which may follow an upstream repository.

    The row is the record of the catalog and the repository it follows. Its content
    lives in object storage, one directory per imported revision under
    ``model-catalogs/<model_catalog_id>/revisions/``, and the parsed entries of the
    current revision in ``model_catalog_deploy_profiles``; PostgreSQL stays the
    authoritative record and the listing never reads object storage.

    No catalog is special: the official one (github.com/onprem-ai/deployment-catalog)
    is added when the control plane is installed and can be removed like any other.
    """

    __tablename__ = "model_catalogs"
    __table_args__ = (
        CheckConstraint(
            "last_check_status IS NULL OR last_check_status IN ('ok', 'failed')",
            name="ck_model_catalogs_last_check_status",
        ),
        CheckConstraint(
            "(import_started_at IS NULL) = (import_lease_expires_at IS NULL)",
            name="ck_model_catalogs_import_lease",
        ),
        UniqueConstraint("name", name="uq_model_catalogs_name"),
    )

    # A UUID the control plane generates when the catalog is added; the directory name
    # under the model-catalogs object-storage prefix and the catalog's git repository.
    model_catalog_id: Mapped[str] = mapped_column(String(64), primary_key=True)
    # An optional unique short name a person chooses, for example "acme-models"; NULL
    # when none was given.
    name: Mapped[str | None] = mapped_column(String(64), nullable=True)
    # Set on a draft: the catalog it drafts for. A draft's content is the branch
    # ``git_ref`` (``drafts/<name>``) of that catalog's repository; it has no upstream
    # and no repository of its own, and is published by moving that catalog's branch to
    # the draft's head. NULL on a catalog. Removing a catalog removes its drafts with it
    # (rows and imported content: control_plane.catalog_sources.unregister_model_catalog);
    # the database cascade is only the backstop for the rows.
    draft_of_model_catalog_id: Mapped[str | None] = mapped_column(
        String(64),
        ForeignKey("model_catalogs.model_catalog_id", ondelete="CASCADE", name="fk_model_catalogs_draft_of"),
        nullable=True,
    )
    # The https:// address of the upstream repository the catalog follows; NULL for a
    # catalog without an upstream, whose commits are pushed to the control plane.
    source_location: Mapped[str | None] = mapped_column(String(2048), nullable=True)
    # The branch, tag or commit the catalog follows: of its upstream, or, without one,
    # the branch of its own repository that is imported.
    git_ref: Mapped[str] = mapped_column(String(255))
    # The directory inside the repository that is the catalog's root, for example
    # "profiles": only the files below it are imported, and the deploy profile paths are
    # their paths relative to it. NULL for the whole repository.
    git_subdirectory: Mapped[str | None] = mapped_column(String(1024), nullable=True)
    # Path of the file holding the fetch credential for private git repositories. The
    # file is read only while a fetch runs; its value is never stored anywhere.
    credential_secret_file: Mapped[str | None] = mapped_column(String(1024), nullable=True)
    retained_revisions: Mapped[int] = mapped_column(default=3)
    enabled: Mapped[bool] = mapped_column(Boolean, default=True)
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    created_by_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid)
    # The revision the current index rows were parsed from; NULL until the first
    # successful import.
    current_model_catalog_revision_id: Mapped[str | None] = mapped_column(
        String(80), nullable=True
    )
    last_fetch_started_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True), nullable=True
    )
    last_fetch_finished_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True), nullable=True
    )
    # "ok" or "failed"; NULL until the first fetch finished.
    last_fetch_status: Mapped[str | None] = mapped_column(String(32), nullable=True)
    # The complete sanitized reason of the last failed fetch.
    last_fetch_reason: Mapped[str | None] = mapped_column(Text, nullable=True)
    # The newest revision the catalog's repository offers, as of available_checked_at:
    # the commit its ref names, equal to the current revision when there is nothing to
    # apply. NULL until a check has run.
    available_model_catalog_revision_id: Mapped[str | None] = mapped_column(
        String(80), nullable=True
    )
    available_checked_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True), nullable=True
    )
    # "ok" or "failed": the outcome of the last check; NULL until one ran.
    last_check_status: Mapped[str | None] = mapped_column(String(32), nullable=True)
    # The complete sanitized reason of the last failed check.
    last_check_reason: Mapped[str | None] = mapped_column(Text, nullable=True)
    # The import running now, whichever control-plane backend instance runs it: when it
    # began, and when another instance may take it over if this one stops renewing.
    # Both NULL when no import runs.
    import_started_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True), nullable=True
    )
    import_lease_expires_at: Mapped[datetime | None] = mapped_column(
        DateTime(timezone=True), nullable=True
    )


class CachedFileSetProviderSigningPolicyRow(Base):
    """The signing policy of one party cached file sets are downloaded from
    (``control_plane.model_weight_providers``), as an operator chooses it.

    One row per provider name (``onprem-ai``, ``huggingface``), made by migration 0115 and
    by the control plane's start when one is missing. The signing policy applies to the
    cached file sets downloaded from the provider, of every content kind: the inference
    node verifies signatures for the providers that sign their files (OnPrem AI model
    storage), and every node receives the one policy in ``DesiredState.model_storage``.
    An enabled verification with a NULL identity is deliberately incomplete, so the node
    reports the missing configuration on every desired cached file set instead of
    silently downloading unverified files. The issuer is optional: NULL pins the identity alone, as a
    certificate from our own certificate authority carries no OIDC issuer.
    """

    __tablename__ = "cached_file_set_provider_signing_policies"

    provider: Mapped[str] = mapped_column(String(64), primary_key=True)
    verify_signatures: Mapped[bool] = mapped_column(Boolean, default=True)
    sigstore_identity: Mapped[str | None] = mapped_column(String(255))
    sigstore_issuer: Mapped[str | None] = mapped_column(String(255))
    updated_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class ModelCatalogRevisionRow(Base):
    """One successfully imported revision of one model catalog.

    A revision id is a git commit sha for "git" catalogs and ``tree-<sha256>`` over the
    catalog's files for "builtin" and "pushed" catalogs. The revision's files are in
    object storage under its own prefix; this row records what was parsed and when, so a
    listing can say which content it came from and re-importing the same content is a
    no-op.
    """

    __tablename__ = "model_catalog_revisions"
    __table_args__ = (
        PrimaryKeyConstraint(
            "model_catalog_id",
            "model_catalog_revision_id",
            name="pk_model_catalog_revisions",
        ),
    )

    model_catalog_id: Mapped[str] = mapped_column(
        ForeignKey("model_catalogs.model_catalog_id"), primary_key=True
    )
    model_catalog_revision_id: Mapped[str] = mapped_column(String(80), primary_key=True)
    fetched_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    deploy_profile_count: Mapped[int] = mapped_column()
    invalid_deploy_profile_count: Mapped[int] = mapped_column()
    # For a built-in revision, the release of the control plane whose image held it:
    # during a rolling update an older release never moves the catalog back to its own
    # older content. NULL for every other source, and for built-in revisions imported
    # before this was recorded.
    imported_by_release: Mapped[str | None] = mapped_column(String(64), nullable=True)


class HardwareProductRow(Base):
    """One hardware product of the hardware catalog (``control_plane.hardware_catalog``).

    A derived index of the catalog files, replaced wholesale at every import; the files
    are the document, in object storage under ``hardware-catalog/``. A vendor's own facts
    are columns prefixed by the vendor, NULL for every other vendor.
    """

    __tablename__ = "hardware_products"

    hardware_product_id: Mapped[str] = mapped_column(String(128), primary_key=True)
    # What the product is: "gpu" today.
    kind: Mapped[str] = mapped_column(String(32))
    vendor: Mapped[str] = mapped_column(String(32))
    display_name: Mapped[str] = mapped_column(String(255))
    # The memory the driver reports for the product, in bytes.
    memory_bytes: Mapped[int] = mapped_column(BigInteger)
    # The CUDA compute capabilities GPUs of this NVIDIA product report, each as the driver
    # prints it ("12.0"); NULL for every other vendor. An architecture name, not a
    # version: compared for equality only, never as "this or higher".
    nvidia_cuda_compute_capabilities: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"), nullable=True
    )
    # The names of the MIG profiles this NVIDIA product offers, as the driver lists them
    # ("1g.24gb"); empty when none is measured yet (the product may still support MIG),
    # NULL for every other vendor. Each profile's sizes are in the catalog file.
    nvidia_mig_profiles: Mapped[list[str] | None] = mapped_column(
        ARRAY(Text()).with_variant(JSON(), "sqlite"), nullable=True
    )
    # The tree digest of the catalog files this row was imported from.
    hardware_catalog_revision_id: Mapped[str] = mapped_column(String(80))
    imported_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class HardwareProductDriverNameRow(Base):
    """One name a GPU's driver reports, and the product it resolves to: exact equality."""

    __tablename__ = "hardware_product_driver_names"

    driver_name: Mapped[str] = mapped_column(String(255), primary_key=True)
    hardware_product_id: Mapped[str] = mapped_column(
        ForeignKey("hardware_products.hardware_product_id"), index=True
    )


class ErrorReportRow(Base):
    """One unexpected failure on either plane (docs/architecture/error-reports.md, "Storage on the control plane").

    The row is lean and durable; the debugging material lives in the error report package,
    which is in object storage once this plane holds it -- ``package_files`` is the index
    of it -- or on the inference node until an operator retrieves it. ``coalescing_key`` is the writer-computed sha256 hex digest of
    (plane, inference node, domain, operation, error code, exception class, source file,
    source line, involved object ids), so one crash-looping replica coalesces into one row
    while ten replicas failing from one cause give ten rows.
    """

    __tablename__ = "error_reports"
    __table_args__ = (
        # Named as migration 0014 names it, so a later migration can alter it by name.
        PrimaryKeyConstraint("error_report_id", name="pk_error_reports"),
        Index("ix_error_reports_occurred_at", "occurred_at"),
        Index("ix_error_reports_plane", "plane"),
        Index("ix_error_reports_inference_node_id", "inference_node_id"),
        Index("ix_error_reports_coalescing_key", "coalescing_key"),
    )

    error_report_id: Mapped[str] = mapped_column(String(36), primary_key=True)
    occurred_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    last_occurred_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    occurrence_count: Mapped[int] = mapped_column(default=1)
    # ErrorReportPlane enum name, for example ERROR_REPORT_PLANE_CONTROL_PLANE.
    plane: Mapped[str] = mapped_column(String(48))
    # NULL for control-plane reports.
    inference_node_id: Mapped[uuid.UUID | None] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK)
    )
    domain: Mapped[str] = mapped_column(String(64))
    operation: Mapped[str] = mapped_column(String(255))
    error_code: Mapped[str] = mapped_column(String(64))
    # Redacted and capped at 4 kB before it is stored.
    error_message: Mapped[str] = mapped_column(Text)
    error_retryable: Mapped[bool] = mapped_column(Boolean)
    error_context: Mapped[dict] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    # Empty when the failure raised no exception (a reconciler's own failure code).
    exception_class_name: Mapped[str] = mapped_column(String(255))
    source_file: Mapped[str] = mapped_column(String(512))
    source_function: Mapped[str] = mapped_column(String(255))
    source_line: Mapped[int] = mapped_column()
    involved_object_ids: Mapped[dict] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    correlation_id: Mapped[str | None] = mapped_column(String(64))
    # Control-plane HTTP reports only.
    username: Mapped[str | None] = mapped_column(String(128))
    client_ip: Mapped[str | None] = mapped_column(String(64))
    # CONTROL_PLANE or INFERENCE_NODE.
    package_location: Mapped[str] = mapped_column(String(32))
    # PENDING, AVAILABLE, PARTIAL, RETRIEVING, RETRIEVED, EVICTED.
    package_state: Mapped[str] = mapped_column(String(32))
    # The complete, redacted reason when the state is PARTIAL or EVICTED.
    package_state_reason: Mapped[str | None] = mapped_column(Text)
    package_size_bytes: Mapped[int] = mapped_column(BigInteger, default=0)
    # [{path, byte_size, description}]
    package_files: Mapped[list] = mapped_column(JSON().with_variant(JSONB, "postgresql"))
    # When this plane last asked an inference node for the package. It is what tells a
    # backend instance that a row left RETRIEVING by an instance that is gone -- one with
    # no transfer in this instance's memory -- has been RETRIEVING longer than a transfer
    # may live, and belongs back in the state the node collected it in.
    retrieval_started_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # What the package was before that retrieval began -- AVAILABLE or PARTIAL, and the
    # node's own reason for a partial collection. `package_state` says RETRIEVING while
    # the transfer runs, so without these two the state the row must return to would be
    # lost with the backend instance that remembered it. Both are NULL
    # whenever no retrieval is running.
    retrieval_collected_package_state: Mapped[str | None] = mapped_column(String(32))
    retrieval_collected_package_state_reason: Mapped[str | None] = mapped_column(Text)
    # When the last retrieval of this package failed; NULL when none has failed since
    # the package was last retrieved. The automatic retrieval waits a backoff after it
    # and tries packages that never failed first, so one package that always fails is
    # not uploaded again and again and does not hold back the node's newer packages.
    # Why it failed is in `package_state_reason`.
    retrieval_failed_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    retrieved_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # The inference node's per-node event sequence; NULL for control-plane reports.
    event_sequence: Mapped[int | None] = mapped_column(BigInteger)
    coalescing_key: Mapped[str] = mapped_column(String(64))


class ControlPlaneAuditLogRow(Base):
    """One audit record: an action happened, caused by some origin.

    The record is origin-neutral (an API call is one entry point of many).
    The application only ever INSERTs; the CHECK constraints and the closed
    action vocabulary are validated on write. Tamper protection is the
    database permission and an off-host copy, not a hash
    chain (control_plane/audit.py says why).
    """

    __tablename__ = "control_plane_audit_log"
    __table_args__ = (
        Index("ix_audit_log_occurred_at", "occurred_at"),
        Index("ix_audit_log_actor_user", "actor_user_id", "occurred_at"),
        Index("ix_audit_log_node", "inference_node_id", "occurred_at"),
        Index("ix_audit_log_error_report", "error_report_id"),
        Index("ix_audit_log_routing_model", "routing_model_id", "occurred_at"),
    )

    audit_log_id: Mapped[uuid.UUID] = mapped_column(Uuid(), primary_key=True)
    occurred_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # 'user' | 'system': the operator-vs-system answer, a first-class
    # question, never an inference.
    actor_kind: Mapped[str] = mapped_column(String(16))
    actor_user_id: Mapped[uuid.UUID | None] = mapped_column(Uuid(), nullable=True)
    # The control plane API key the action was taken with; NULL for a browser session
    # and for the control plane acting on its own. Keys are revoked, never deleted.
    actor_control_plane_api_key_id: Mapped[uuid.UUID | None] = mapped_column(
        Uuid(), nullable=True
    )
    # A snapshot at event time: users are renamed, the audit names who they
    # were, not who they are. NULL when the control plane itself acted with
    # no specific user -- never an invented sentinel string (the
    # no-invented-values rule).
    actor_username: Mapped[str | None] = mapped_column(
        String(255), nullable=True
    )
    client_ip: Mapped[str | None] = mapped_column(String(64), nullable=True)
    # From the CLOSED vocabulary, validated on write: adding a value is a
    # deliberate code change, because the audited actions correlate to the
    # state machines they drive.
    action: Mapped[str] = mapped_column(String(64), index=True)
    # 'api' | 'mcp' | 'grpc' | 'internal' (ck_audit_log_trigger_kind)
    trigger_kind: Mapped[str] = mapped_column(String(16), index=True)
    # The full trigger context, shaped per kind: what fired this action.
    trigger: Mapped[dict] = mapped_column(JSON)
    inference_node_id: Mapped[uuid.UUID | None] = mapped_column(
        Uuid(), nullable=True, index=True
    )
    # The routing model a deploy, restart, or undeploy touched: a typed column because
    # the Status page's timeline reads it back to place the action on the model's lane.
    # NULL for every other action, and for a record whose model was never written.
    routing_model_id: Mapped[str | None] = mapped_column(String(255), nullable=True)
    # [{"kind": "model-weight", "id": "..."}, ...]
    targets: Mapped[list] = mapped_column(JSON, default=list)
    # The action's inputs, redacted and bounded; None when there is no
    # auditable content.
    parameters: Mapped[dict | None] = mapped_column(JSON, nullable=True)
    # 'succeeded' | 'refused' | 'failed'
    outcome: Mapped[str] = mapped_column(String(16))
    # Operator words: why the action was refused or failed. Cropped, never refused.
    outcome_reason: Mapped[str | None] = mapped_column(Text, nullable=True)
    # The error report written for this attempt, when one was: a refused or failed
    # command. NULL for a success, for a failure whose report could not be started, and
    # for every record before migration 0056 -- never guessed afterwards. A reference,
    # not a foreign key: a report is evicted to its cap while the record stays, so the
    # id may outlive the report it names.
    error_report_id: Mapped[str | None] = mapped_column(String(64), nullable=True)


class ConsoleLogStreamRow(Base):
    """One console log stream's authoritative record (contracts/management.md).

    The row is lean and durable -- identity, source, timestamps, outcome, final
    sequence, archive reference. The chunk text never enters PostgreSQL: it lives
    minutes in the Redis replay window and forever in the console log archive in
    object storage, and this row is what an operator still needs after a restart.
    """

    __tablename__ = "console_log_streams"
    __table_args__ = (
        PrimaryKeyConstraint("console_log_stream_id", name="pk_console_log_streams"),
        Index("ix_console_log_streams_inference_node_id", "inference_node_id"),
        Index("ix_console_log_streams_started_at", "started_at"),
    )

    console_log_stream_id: Mapped[str] = mapped_column(String(36), primary_key=True)
    inference_node_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(INFERENCE_NODE_ID_FK)
    )
    # ConsoleLogSource enum name, for example CONSOLE_LOG_SOURCE_NODE_SOFTWARE_UPDATE.
    console_log_source: Mapped[str] = mapped_column(String(64))
    # The producing operation's own identifier, verbatim; empty when it has none.
    operation_reference: Mapped[str] = mapped_column(String(255))
    # When the control plane ingested the stream's first chunk.
    started_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # Whether a start chunk was ever observed. A row created by the terminal
    # chunk (the control plane came up mid-run) carries the finish's own
    # moment as started_at -- a placeholder for ordering, never a fact -- and
    # this flag is what says so, so no reader answers a zero-duration run as
    # if a start had been seen.
    start_observed: Mapped[bool] = mapped_column(
        Boolean, nullable=False, default=False, server_default=text("false")
    )
    finished_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    # ConsoleLogStreamOutcome enum name; NULL while the stream runs.
    outcome: Mapped[str | None] = mapped_column(String(64))
    # The sequence of the terminal chunk.
    final_sequence: Mapped[int | None] = mapped_column(BigInteger)
    # The console log archive in object storage, once the finished stream's upload
    # completed: its key, size, and sha256 hex digest. NULL until then.
    archive_object_key: Mapped[str | None] = mapped_column(String(512))
    archive_byte_size: Mapped[int | None] = mapped_column(BigInteger)
    archive_sha256: Mapped[str | None] = mapped_column(String(64))
    # Why the finished stream has no archive, in operator words: the node could not
    # send it, it did not arrive in time, it failed verification, or retention removed
    # it. NULL while the archive is on its way, once it landed, and for a stream that
    # writes no log file.
    archive_unavailable_reason: Mapped[str | None] = mapped_column(Text)


class ConsoleLogFollowRow(Base):
    """One console log follow: a request to stream a replica's live output
    (contracts/management.md).

    The authoritative record the instance holding the node's management stream reads
    before it sends the node ``ConsoleLogFollowRequest`` or ``ConsoleLogFollowStop``.
    A record, not a document: typed columns only. The id is the followed console log
    stream's id, minted by the control plane.
    """

    __tablename__ = "console_log_follows"
    __table_args__ = (
        PrimaryKeyConstraint("console_log_stream_id", name="pk_console_log_follows"),
        Index("ix_console_log_follows_inference_node_id", "inference_node_id"),
        Index("ix_console_log_follows_follow_until", "follow_until"),
    )

    console_log_stream_id: Mapped[str] = mapped_column(String(36), primary_key=True)
    inference_node_id: Mapped[uuid.UUID] = mapped_column(ForeignKey(INFERENCE_NODE_ID_FK))
    # The followed replica. Not a foreign key: a follow outlives its replica's undeploy
    # by design -- the stream ends INTERRUPTED and the row is pruned with the rest.
    inference_service_replica_id: Mapped[str] = mapped_column(String(64))
    requested_by_user_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey("users.user_id"), nullable=False
    )
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # The lease: the node ends the stream STOPPED when it passes. Moved by every renew.
    follow_until: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    # When someone stopped the follow; NULL while it runs or merely expires.
    stopped_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))


class ErrorTraceRuleRow(Base):
    """One rule of the error trace policy an administrator stored.

    ``docs/architecture/error-trace-policy.md``: which traces a failed request leaves
    (an error report, an audit event, a log line, a count in the refused-request
    series), decided by the first rule that matches the request's caller,
    authentication, status and path. The stored rules are matched in ``position``
    order, before the shipped defaults, which are code and never rows. The update
    command replaces the whole list in one transaction; every control-plane backend
    instance reads it into a cache refreshed every few seconds.
    """

    __tablename__ = "error_trace_rules"
    __table_args__ = (
        UniqueConstraint("position", name="uq_error_trace_rules_position"),
        CheckConstraint("position >= 1", name="ck_error_trace_rules_position"),
        CheckConstraint(
            "caller IN ('ui', 'api', 'mcp', '*')", name="ck_error_trace_rules_caller"
        ),
        CheckConstraint(
            "authentication IN ('authenticated', 'unauthenticated', 'rejected', '*')",
            name="ck_error_trace_rules_authentication",
        ),
        CheckConstraint("status <> ''", name="ck_error_trace_rules_status_not_empty"),
        CheckConstraint("path <> ''", name="ck_error_trace_rules_path_not_empty"),
        CheckConstraint(
            "log_level IN ('off', 'info', 'warning', 'error')",
            name="ck_error_trace_rules_log_level",
        ),
    )

    error_trace_rule_id: Mapped[uuid.UUID] = mapped_column(
        Uuid, primary_key=True, default=uuid.uuid4
    )
    # 1-based; the order the rules are matched in.
    position: Mapped[int] = mapped_column(Integer(), nullable=False)
    # ui, api, mcp or *.
    caller: Mapped[str] = mapped_column(String(16), nullable=False)
    # authenticated, unauthenticated, rejected or *.
    authentication: Mapped[str] = mapped_column(String(32), nullable=False)
    # An exact code, a comma-separated list of codes, a class (4xx, 5xx) or *.
    status: Mapped[str] = mapped_column(String(255), nullable=False)
    # A glob over the request path (for an MCP tool call, the called route's path).
    path: Mapped[str] = mapped_column(String(1024), nullable=False)
    error_report: Mapped[bool] = mapped_column(Boolean(), nullable=False)
    audit: Mapped[bool] = mapped_column(Boolean(), nullable=False)
    metric: Mapped[bool] = mapped_column(Boolean(), nullable=False)
    # off, info, warning or error.
    log_level: Mapped[str] = mapped_column(String(16), nullable=False)


DEVOPS_AGENT_THREAD_ID_FK = "devops_agent_threads.devops_agent_thread_id"


class DevopsAgentThreadRow(Base):
    """One conversation with the DevOps agent, owned by the account that started it.

    The agent runs as that account: every tool call it makes is a route call with the
    account's permissions, so a thread is the account's own and only its owner lists,
    reads, continues or deletes it. ``title`` is the short name the thread list shows,
    generated once after the first answer; NULL until then.
    """

    __tablename__ = "devops_agent_threads"
    __table_args__ = (
        Index("ix_devops_agent_threads_owner_activity", "owner_user_id", "last_activity_at"),
    )

    devops_agent_thread_id: Mapped[uuid.UUID] = mapped_column(Uuid, primary_key=True)
    owner_user_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey("users.user_id"), nullable=False
    )
    title: Mapped[str | None] = mapped_column(String(80), nullable=True)
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))
    last_activity_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class DevopsAgentMessageRow(Base):
    """One message of a DevOps agent conversation, in order: the operator's question,
    the agent's answer and the tool calls it asked for, or one tool call's result.

    The conversation is read back in ``position`` order to continue it, exactly as it
    was: a ``user`` message carries ``content``; an ``assistant`` message carries its
    text in ``content`` (possibly empty) and its tool calls as rows of
    ``devops_agent_tool_calls``; a ``tool`` message carries the result in ``content``
    and names the call it answers in ``tool_call_id``. ``stopped_by_operator`` marks an
    answer cut short by the stop button, or a tool call that never finished because of
    it.

    A ``compaction_summary`` message is written when the conversation is compacted: its
    ``content`` is the summary the model reads instead of the old messages, and
    ``first_kept_position`` is the position of the oldest earlier message the model still
    reads in full. The summary stands for every message before that one. No message is
    deleted: the page shows them all, and only the model's reading starts at the newest
    summary (``DevopsAgentThreadStore.conversation``).
    """

    __tablename__ = "devops_agent_messages"
    __table_args__ = (
        PrimaryKeyConstraint("devops_agent_thread_id", "position"),
        CheckConstraint("position >= 0", name="ck_devops_agent_messages_position"),
        CheckConstraint(
            "role IN ('user', 'assistant', 'tool', 'compaction_summary')",
            name="ck_devops_agent_messages_role",
        ),
        CheckConstraint(
            "(role = 'tool') = (tool_call_id IS NOT NULL)",
            name="ck_devops_agent_messages_tool_call_id",
        ),
        CheckConstraint(
            "(role = 'compaction_summary') = (first_kept_position IS NOT NULL)",
            name="ck_devops_agent_messages_first_kept_position_role",
        ),
        CheckConstraint(
            "first_kept_position IS NULL OR "
            "(first_kept_position >= 0 AND first_kept_position <= position)",
            name="ck_devops_agent_messages_first_kept_position_range",
        ),
    )

    devops_agent_thread_id: Mapped[uuid.UUID] = mapped_column(
        ForeignKey(DEVOPS_AGENT_THREAD_ID_FK, ondelete="CASCADE")
    )
    position: Mapped[int] = mapped_column(Integer())
    role: Mapped[str] = mapped_column(String(32))
    content: Mapped[str] = mapped_column(Text)
    tool_call_id: Mapped[str | None] = mapped_column(String(128), nullable=True)
    #: Only on a ``compaction_summary`` message: the position of the oldest earlier
    #: message the model still reads in full.
    first_kept_position: Mapped[int | None] = mapped_column(Integer(), nullable=True)
    stopped_by_operator: Mapped[bool] = mapped_column(Boolean(), default=False)
    created_at: Mapped[datetime] = mapped_column(DateTime(timezone=True))


class DevopsAgentToolCallRow(Base):
    """One tool call an assistant message of a DevOps agent conversation asked for.

    ``tool_call_id`` is the id the model gave the call, which the ``tool`` message that
    answers it names. ``arguments_json`` is the call's arguments as the JSON text the
    model wrote (the OpenAI chat API carries them as a string too), kept to replay the
    conversation to the model and to show the call in the thread: text, because the
    control plane never acts on it as a record.
    """

    __tablename__ = "devops_agent_tool_calls"
    __table_args__ = (
        PrimaryKeyConstraint("devops_agent_thread_id", "message_position", "call_index"),
        ForeignKeyConstraint(
            ["devops_agent_thread_id", "message_position"],
            ["devops_agent_messages.devops_agent_thread_id", "devops_agent_messages.position"],
            ondelete="CASCADE",
        ),
        CheckConstraint("call_index >= 0", name="ck_devops_agent_tool_calls_call_index"),
    )

    devops_agent_thread_id: Mapped[uuid.UUID] = mapped_column(Uuid)
    message_position: Mapped[int] = mapped_column(Integer())
    call_index: Mapped[int] = mapped_column(Integer())
    tool_call_id: Mapped[str] = mapped_column(String(128))
    tool_name: Mapped[str] = mapped_column(String(128))
    arguments_json: Mapped[str] = mapped_column(Text)
