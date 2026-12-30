import socket
import ipaddress
import uuid
from pathlib import Path
from typing import Literal
from urllib.parse import urlsplit

from pydantic import Field, ValidationInfo, field_validator
from pydantic_settings import BaseSettings, SettingsConfigDict


def read_required_secret(path: str) -> str:
    try:
        value = Path(path).read_text(encoding="utf-8").strip()
    except OSError as exc:
        raise RuntimeError(f"Cannot read required secret {path}: {exc}") from exc
    if not value:
        raise RuntimeError(f"Required secret {path} is empty")
    return value


#: Where releases are published: the download address a deployment uses when it
#: names no mirror.
DEFAULT_SOFTWARE_RELEASE_URL = "https://get.onprem.ai"
#: The download address releases before 5.0 named by default. It serves the same
#: files; a deployment that still names it reads the current default.
RETIRED_SOFTWARE_RELEASE_URL = "https://license.api.onprem.ai"

DEFAULT_OBJECT_STORAGE_ENDPOINT_URL = "http://object-storage:9000"
DEFAULT_OBJECT_STORAGE_BUCKET = "onprem-ai-control-plane"
DEFAULT_OBJECT_STORAGE_REGION = "us-east-1"

#: Every secret an orchestrator provides, as (environment variable, settings attribute).
#: One list, so the compose file, the Kubernetes manifests, the developer helper script
#: and this startup check cannot drift apart. The control plane reads these files and
#: never writes one.
REQUIRED_SECRET_FILES: tuple[tuple[str, str], ...] = (
    ("SESSION_SECRET_FILE", "session_secret_file"),
    ("CONFIG_ENCRYPTION_KEY_FILE", "config_encryption_key_file"),
    ("OBJECT_STORAGE_ACCESS_KEY_FILE", "object_storage_access_key_file"),
    ("OBJECT_STORAGE_SECRET_KEY_FILE", "object_storage_secret_key_file"),
)

#: Said once, in the one place a missing secret is discovered.
SECRETS_COME_FROM_THE_ORCHESTRATOR = (
    "Each of these is a file the orchestrator provides at /run/secrets/<name> -- Docker "
    "Compose `secrets:` or the Kubernetes equivalent -- and the control plane never "
    "creates one. In development, run planes/control/dev/create-dev-secrets.sh."
)


# The identity OnPrem AI signs every stored model with: the URI subject alternative
# name of the license server's model signing certificate, issued by the OnPrem AI
# Signing Root CA. A name only; nothing is served at this URL and nothing fetches it.
ONPREM_AI_MODEL_SIGNING_IDENTITY = "https://onprem.ai/signing/model-weights"


class Settings(BaseSettings):
    # The deployment always sets DATABASE_URL with the generated password
    # (backend.generated.env; the development compose file sets its own). The default
    # names the host and database only and carries no password, so a control plane
    # started without DATABASE_URL is refused by PostgreSQL instead of connecting with
    # a password written in the code.
    database_url: str = Field(
        default="postgresql+asyncpg://onprem_ai@postgres:5432/onprem_ai",
        alias="DATABASE_URL",
    )
    redis_url: str = Field(default="redis://redis:6379/0", alias="REDIS_URL")
    # Empty means this control plane shows no metrics-derived columns: a deployment
    # without a queryable VictoriaMetrics still works, and says so where the numbers
    # would have been.
    victoria_metrics_query_url: str | None = Field(
        default=None, alias="VICTORIA_METRICS_QUERY_URL"
    )
    inference_node_notifications_channel: str = Field(
        default="onprem_ai:inference_node_notifications",
        alias="INFERENCE_NODE_NOTIFICATIONS_CHANNEL",
    )
    # The console log chunks' own bus: the chunk itself is the notification, so the
    # channel is separate from the state-change notifications whose shape it does not
    # share (contracts/management.md).
    console_log_notifications_channel: str = Field(
        default="onprem_ai:console_log_notifications",
        alias="CONSOLE_LOG_NOTIFICATIONS_CHANNEL",
    )
    # The license server's download service the software update offers are
    # validated against: the same base URL the inference node's updater
    # resolves releases from, overridable for a mirror.
    software_release_url: str = Field(
        default=DEFAULT_SOFTWARE_RELEASE_URL,
        alias="SOFTWARE_RELEASE_URL",
    )
    software_update_notifications_channel: str = Field(
        default="onprem_ai:software_update_notifications",
        alias="SOFTWARE_UPDATE_NOTIFICATIONS_CHANNEL",
    )
    inference_node_telemetry_ttl_seconds: int = Field(
        default=10, alias="INFERENCE_NODE_TELEMETRY_TTL_SECONDS"
    )
    inference_node_inventory_interval_seconds: float = Field(
        default=2, alias="INFERENCE_NODE_INVENTORY_INTERVAL_SECONDS", gt=0
    )
    model_artifact_inventory_interval_seconds: float = Field(
        default=2.0, alias="MODEL_ARTIFACT_INVENTORY_INTERVAL_SECONDS", gt=0
    )
    # The hardware catalog directory that ships inside the control plane image (the
    # Dockerfile copies `hardware-catalog/` here): startup publishes it into object
    # storage and indexes it (control_plane.hardware_catalog).
    built_in_hardware_catalog_dir: str = Field(
        default="/workspace/hardware-catalog", alias="BUILT_IN_HARDWARE_CATALOG_DIR"
    )
    # Environment only: how long one git call may run (a look-up of the ref, or the
    # fetch of one commit) before it is stopped.
    catalog_git_timeout_seconds: float = Field(
        default=300.0, alias="CATALOG_GIT_TIMEOUT_SECONDS", gt=0
    )
    # The folder of the operator's own certificate authorities, trusted in addition
    # to the system's on every outbound connection
    # (control_plane.trusted_certificate_authorities). The release's compose file
    # mounts the machine's /etc/onprem-ai/trusted-certificate-authorities/ here; unset, no
    # certificate authority of the operator's is trusted.
    trusted_certificate_authorities_directory: str | None = Field(
        default=None, alias="TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY"
    )
    # Retired: the one file a git catalog's private certificate authority was named
    # by. Read only to say, in the log and the connection test, that it is no longer
    # read and where the file belongs (the trusted-certificate-authorities folder).
    retired_catalog_git_ca_bundle_file: str | None = Field(
        default=None, alias="CATALOG_GIT_CA_BUNDLE_FILE"
    )
    # How often every enabled catalog's source is asked for its newest revision, which
    # the catalog's card then offers as an update to apply.
    catalog_update_check_interval_seconds: float = Field(
        default=3600.0, alias="CATALOG_UPDATE_CHECK_INTERVAL_SECONDS", gt=0
    )
    grpc_host: str = Field(default="0.0.0.0", alias="GRPC_HOST")
    grpc_port: int = Field(default=8451, alias="GRPC_PORT")
    # The inference node enrollment port: the one gRPC listener the edge proxy forwards
    # calls to without an inference node certificate, serving only EnrollInferenceNode
    # (the join token is its proof). A listener of its own so it carries the tight
    # connection limits of short join calls (grpc_transport.enrollment_server_options).
    # Plaintext HTTP/2 like the management port: the edge terminates TLS.
    grpc_enrollment_port: int = Field(default=8453, alias="GRPC_ENROLLMENT_PORT")
    # The password of the API gateway's own read-only PostgreSQL role, a secret file the
    # orchestrator provides to the init step (which sets it on the role) and to the API
    # gateway (which connects with it). control_plane.api_gateway_database_role.
    api_gateway_database_password_file: str = Field(
        default="/run/secrets/api_gateway_database_password",
        alias="API_GATEWAY_DATABASE_PASSWORD_FILE",
    )
    # This machine's addresses and ports, from its config file
    # (/etc/onprem-ai/control-plane/config.env). They belong to one machine, and the
    # file is their one home: every start of the control plane reads them again, and
    # each machine reports its own into its row (control_plane.control_plane_address),
    # so any machine can show every machine's.
    #
    # The host name or IP address API clients use. None: they use the machine's
    # detected LAN addresses.
    api_address: str | None = Field(default=None, alias="API_ADDRESS")
    # The host name or IP address inference nodes dial to reach this machine. None: the
    # machine's detected LAN address.
    node_connect_address: str | None = Field(default=None, alias="NODE_CONNECT_ADDRESS")
    # The host name or IP address of the web UI, in every link the platform builds
    # itself. None: api_address, else the detected LAN address.
    admin_address: str | None = Field(default=None, alias="ADMIN_ADDRESS")
    # The machine's published ports (docs/architecture/network-requirements.md, R2), as
    # clients dial them: the edge proxy's API port (the inference API, and every
    # inference node connection unless they have a port of their own) and its control
    # plane port (the UI, this API, MCP). The control plane builds the addresses it shows
    # and sends with them.
    api_https_port: int = Field(default=443, ge=1, le=65535, alias="API_HTTPS_PORT")
    admin_https_port: int = Field(default=3443, ge=1, le=65535, alias="ADMIN_HTTPS_PORT")
    # The port of inference nodes when it is not the API port. None: they share it. Read
    # node_connect_https_port_in_effect for the port they dial.
    node_connect_https_port: int | None = Field(
        default=None, ge=1, le=65535, alias="NODE_CONNECT_HTTPS_PORT"
    )
    # Where the installer's certificate files (<install directory>/tls/) are mounted
    # read-only, so choosing Installer files on the Configuration page imports them at
    # once. Unset when the deployment mounts none.
    provisioned_certificate_directory: str | None = Field(
        default=None, alias="PROVISIONED_CERTIFICATE_DIRECTORY"
    )
    # The installed release's record (<install directory>/state/release.json),
    # mounted read-only: onprem-ai-ctl writes the exact release there at every
    # install, update and return to the previous release, so the control plane
    # reports the candidate it runs (3.1.0-rc.2), not its package's base version.
    # Unset where no installer ran (a development checkout): the package's own
    # version is reported then.
    installed_release_file: str | None = Field(default=None, alias="INSTALLED_RELEASE_FILE")
    # The API gateway's HTTP address as this control-plane backend instance
    # reaches it on the compose network: the smoke test's requests and the
    # gateway's health check go to it.
    api_gateway_http_url: str = Field(
        default="http://api-gateway:8450", alias="API_GATEWAY_HTTP_URL"
    )
    # The inference node transport endpoint's address on the compose network: every
    # control-plane backend instance checks its health path there.
    inference_node_transport_endpoint_url: str = Field(
        default="http://inference-node-transport-endpoint:8460",
        alias="INFERENCE_NODE_TRANSPORT_ENDPOINT_URL",
    )
    @field_validator("control_plane_development_checkout", mode="before")
    @classmethod
    def _validate_control_plane_development_checkout(cls, value: object) -> bool:
        if value is None or value == "" or value is False:
            return False
        if value == "1" or value is True:
            return True
        raise ValueError(
            f"CONTROL_PLANE_DEVELOPMENT_CHECKOUT must be 1 or unset (got {value!r}); only "
            "the development stack sets it. On an installed control plane, remove it from "
            "the deployment's environment and restart the control plane."
        )

    @field_validator("software_release_url")
    @classmethod
    def _current_software_release_url(cls, value: str) -> str:
        """The download address releases before 5.0 stored by default reads as the
        current one: the same releases, served at their current address. Any other
        address is a mirror and stays as given."""
        if value.strip().rstrip("/") == RETIRED_SOFTWARE_RELEASE_URL:
            return DEFAULT_SOFTWARE_RELEASE_URL
        return value

    @field_validator("api_gateway_http_url")
    @classmethod
    def _validate_api_gateway_http_url(cls, value: str) -> str:
        try:
            parsed = urlsplit(value)
            port = parsed.port
        except ValueError as exc:
            raise ValueError(
                f"API_GATEWAY_HTTP_URL is malformed ({type(exc).__name__}: {exc})"
            ) from exc
        if parsed.scheme not in {"http", "https"} or not parsed.hostname:
            raise ValueError(
                "API_GATEWAY_HTTP_URL must be an absolute http or https URL, for "
                "example http://api-gateway:8450"
            )
        if parsed.username is not None or parsed.password is not None:
            raise ValueError(
                "API_GATEWAY_HTTP_URL userinfo is not allowed; the gateway accepts "
                "API keys, not URL credentials"
            )
        if port is not None and not 1 <= port <= 65535:
            raise ValueError("API_GATEWAY_HTTP_URL has an invalid port")
        if parsed.path not in {"", "/"} or parsed.query or parsed.fragment:
            raise ValueError(
                "API_GATEWAY_HTTP_URL must not contain a path, query, or fragment; it "
                "is a base URL the gateway's routes are appended to"
            )
        return value.rstrip("/")

    @field_validator("node_connect_https_port", mode="before")
    @classmethod
    def _blank_node_connect_https_port_is_unset(cls, value: object) -> object:
        """``NODE_CONNECT_HTTPS_PORT=`` (a compose file's ``${...:-}``) is not set."""
        if isinstance(value, str) and not value.strip():
            return None
        return value

    @property
    def node_connect_https_port_in_effect(self) -> int:
        """The port inference nodes dial this machine on."""
        if self.node_connect_https_port is not None:
            return self.node_connect_https_port
        return self.api_https_port

    @field_validator("api_address", "node_connect_address", "admin_address")
    @classmethod
    def _validate_machine_address(
        cls, value: str | None, info: ValidationInfo
    ) -> str | None:
        """A host name or an IP address, never a port: each port is a setting of its own.
        onprem-ai-ctl refuses anything else before it reaches this process."""
        if value is None or not value.strip():
            return None
        address = value.strip()
        try:
            # An IPv6 address holds colons, and no port.
            return str(ipaddress.IPv6Address(address))
        except ValueError:
            pass
        if any(character in address for character in ":/ ["):
            raise ValueError(
                f"{(info.field_name or 'the address').upper()} must be a host name or an IP address, without a "
                f"protocol, a port or a path, not {address!r}"
            )
        return address
    # How often the smoke test runs each deployed model's verification request.
    smoke_test_interval_seconds: float = Field(
        default=60.0, alias="SMOKE_TEST_INTERVAL_SECONDS"
    )
    # How often each control-plane backend instance asks every inference node
    # whose management stream it holds for a fresh snapshot. Nodes send a full
    # snapshot when they connect; this pull keeps `observed_at` advancing for
    # connected nodes, which is what makes a stale report detectable (the
    # replica deploy stage's report freshness check) -- a node that is connected but has
    # stopped reporting is a platform defect the stored facts alone can
    # never show.
    snapshot_request_interval_seconds: float = Field(
        default=30.0, gt=0, alias="SNAPSHOT_REQUEST_INTERVAL_SECONDS"
    )
    # How often the control plane writes the inference node liveness series
    # (one sample per registered node, 1 while its session lease is live),
    # the series the InferenceNodeLost alert reads.
    node_liveness_series_interval_seconds: float = Field(
        default=60.0, gt=0, alias="NODE_LIVENESS_SERIES_INTERVAL_SECONDS"
    )
    # Where this backend instance pushes its own samples (the smoke test's
    # trend series) as Prometheus text exposition -- the same import endpoint
    # the API gateway pushes to.
    victoria_metrics_import_url: str | None = Field(
        default=None, alias="VICTORIA_METRICS_IMPORT_URL"
    )
    # Where the alert evaluation service answers (vmalert's HTTP API). Empty
    # means this deployment evaluates no alert rules: the alerts endpoints
    # say the capability is not configured rather than failing as though the
    # service were down.
    vmalert_url: str | None = Field(default=None, alias="VMALERT_URL")
    # Where the notification router answers (Alertmanager's HTTP API), for
    # the Alerts page's notification_configured answer. Empty means the
    # deployment routes no notifications, which reads as not configured.
    alertmanager_url: str | None = Field(default=None, alias="ALERTMANAGER_URL")
    # The directory this instance shares with Alertmanager, where it writes the final
    # alert notification configuration (control_plane.alertmanager_delivery). Set only
    # on the machine that runs Alertmanager, mounted at the path Alertmanager reads
    # (/etc/alertmanager/generated). Empty: this instance writes no file; it announces
    # a stored change on the notification bus for the instances that do.
    alertmanager_config_directory: str | None = Field(
        default=None, alias="ALERTMANAGER_CONFIG_DIRECTORY"
    )
    # Where the update-sidecar answers: the service in the installed compose stack
    # that starts the control plane's own update-job. Empty means this deployment
    # has none (the development stack, a control plane run by hand), and the
    # Configuration page says the control plane cannot update itself from there.
    update_sidecar_url: str | None = Field(default=None, alias="UPDATE_SIDECAR_URL")
    # Environment only, set by the development stack alone (planes/control/compose.yaml,
    # which dev/run-dev.sh starts): this control plane runs from a development checkout.
    # "1" or unset; the page labels its version "dev" so a development stack is never
    # mistaken for an installed one. The inference node's INFERENCE_NODE_DEVELOPMENT_CHECKOUT
    # is the same marker on the other plane.
    control_plane_development_checkout: bool = Field(
        default=False, alias="CONTROL_PLANE_DEVELOPMENT_CHECKOUT"
    )
    grpc_shutdown_grace_seconds: int = Field(default=5, alias="GRPC_SHUTDOWN_GRACE_SECONDS")
    inference_node_session_lease_duration_seconds: int = Field(
        default=60, alias="INFERENCE_NODE_SESSION_LEASE_DURATION_SECONDS"
    )
    inference_node_session_lease_renewal_seconds_left: int = Field(
        default=30,
        alias="INFERENCE_NODE_SESSION_LEASE_RENEWAL_SECONDS_LEFT",
        gt=0,
    )
    # How long a node whose session ended still reads connected before it reads
    # reconnecting. Smaller, and every short reconnect changes the badge; larger, and a
    # real drop shows later. Counted from the session's end, never from the age of a
    # telemetry sample.
    inference_node_reconnecting_after_seconds: float = Field(
        default=10, alias="INFERENCE_NODE_RECONNECTING_AFTER_SECONDS", gt=0
    )
    inference_node_lost_after_seconds: int = Field(
        default=900, alias="INFERENCE_NODE_LOST_AFTER_SECONDS"
    )
    cp_backend_instance_lease_seconds: int = Field(
        default=30, alias="CP_BACKEND_INSTANCE_LEASE_SECONDS"
    )
    cp_backend_instance_heartbeat_seconds: int = Field(
        default=10, alias="CP_BACKEND_INSTANCE_HEARTBEAT_SECONDS"
    )
    control_plane_node_id: uuid.UUID = Field(
        default_factory=lambda: uuid.uuid5(uuid.NAMESPACE_DNS, socket.gethostname()),
        alias="CONTROL_PLANE_NODE_ID",
    )
    cp_backend_instance_id: uuid.UUID = Field(
        default_factory=uuid.uuid4,
        alias="CP_BACKEND_INSTANCE_ID",
    )
    # The machine's /etc/machine-id, mounted read-only: the id of this control plane
    # node's machine, the same an inference node on it reports.
    machine_id_file: str = Field(
        default="/var/lib/onprem-ai/machine-id", alias="MACHINE_ID_FILE"
    )
    # The control plane's data folder on this machine, mounted read-only: the
    # filesystem it is on is measured for the disk usage read.
    control_plane_data_directory_mount: str = Field(
        default="/var/lib/onprem-ai/control-plane-data",
        alias="CONTROL_PLANE_DATA_DIRECTORY_MOUNT",
    )
    # The container admission control of this machine, which answers what the
    # container engine's stores hold (GET /system/df); "host:port".
    container_admission_control_address: str = Field(
        default="container-admission-control:2375",
        alias="CONTAINER_ADMISSION_CONTROL_ADDRESS",
    )
    session_secret_file: str = Field(
        default="/run/secrets/session_key", alias="SESSION_SECRET_FILE"
    )
    config_encryption_key_file: str = Field(
        default="/run/secrets/config_encryption_key",
        alias="CONFIG_ENCRYPTION_KEY_FILE",
    )
    # Object storage holds the bytes of every error report package (docs/architecture/error-reports.md, "Storage on the control plane").
    # Installation-time and environment-only: an operator sets these when the control
    # plane is installed, and the Configuration page shows them read-only. The default
    # endpoint is the dev stack's own service so a checkout runs without an .env file;
    # every other deployment sets it, and a wrong endpoint fails startup with the reason
    # rather than being guessed at.
    object_storage_endpoint_url: str = Field(
        default=DEFAULT_OBJECT_STORAGE_ENDPOINT_URL, alias="OBJECT_STORAGE_ENDPOINT_URL"
    )
    object_storage_bucket: str = Field(
        default=DEFAULT_OBJECT_STORAGE_BUCKET, alias="OBJECT_STORAGE_BUCKET"
    )
    object_storage_region: str = Field(
        default=DEFAULT_OBJECT_STORAGE_REGION, alias="OBJECT_STORAGE_REGION"
    )
    object_storage_access_key_file: str = Field(
        default="/run/secrets/object_storage_access_key",
        alias="OBJECT_STORAGE_ACCESS_KEY_FILE",
    )
    object_storage_secret_key_file: str = Field(
        default="/run/secrets/object_storage_secret_key",
        alias="OBJECT_STORAGE_SECRET_KEY_FILE",
    )
    # The catalog git server (walgit, the catalog-git service; control_plane.catalog_git_server).
    catalog_git_url: str = Field(default="http://catalog-git:8080", alias="CATALOG_GIT_URL")
    license_server_entitlement_url: str = Field(
        default="https://entitlement.api.onprem.ai/v1/entitlement",
        alias="LICENSE_SERVER_ENTITLEMENT_URL",
    )
    license_server_timeout_seconds: float = Field(
        default=10.0,
        alias="LICENSE_SERVER_TIMEOUT_SECONDS",
        gt=0,
    )
    model_storage_api_url: str = Field(
        default="https://license.api.onprem.ai",
        alias="MODEL_STORAGE_API_URL",
    )
    model_storage_request_concurrency: int = Field(
        default=8,
        alias="MODEL_STORAGE_REQUEST_CONCURRENCY",
        ge=1,
    )
    # The three fields below are installation-time seeds for the signing policy that
    # lives on each model catalog's row (migration 0049): each is adopted once, at the
    # built-in catalog's creation, and never read again. The signing policy of any
    # other catalog is an operator choice at its registration; afterwards the model
    # catalog's update-signing-policy command is the one place it changes. The
    # identity defaults to the one OnPrem AI signs its models with
    # (ONPREM_AI_MODEL_SIGNING_IDENTITY); the issuer is unset by default, because our
    # signing certificates come from our own certificate authority and carry no OIDC
    # issuer.
    model_storage_verify_signatures: bool = Field(
        default=True,
        alias="MODEL_STORAGE_VERIFY_SIGNATURES",
    )
    model_storage_sigstore_identity: str = Field(
        default=ONPREM_AI_MODEL_SIGNING_IDENTITY,
        alias="MODEL_STORAGE_SIGSTORE_IDENTITY",
    )
    model_storage_sigstore_issuer: str | None = Field(
        default=None,
        alias="MODEL_STORAGE_SIGSTORE_ISSUER",
    )
    session_cookie_name: str = Field(default="onprem_ai_session", alias="SESSION_COOKIE_NAME")
    # How long a browser session lasts after its sign-in, in seconds. None when the
    # deployment does not set it: the Configuration page's value applies (default 24
    # hours). When set, it overrides that value and the page shows it read-only.
    session_max_age: int | None = Field(default=None, alias="SESSION_MAX_AGE", ge=300, le=2592000)

    @field_validator("session_max_age", mode="before")
    @classmethod
    def _blank_session_max_age_is_unset(cls, value: object) -> object:
        """``SESSION_MAX_AGE=`` (a compose file's ``${SESSION_MAX_AGE:-}``) is not set:
        the Configuration page's value applies."""
        if isinstance(value, str) and not value.strip():
            return None
        return value
    # The lowest TLS version the edge accepts on each port, deployment-managed. None when
    # the deployment does not set it: the Configuration page's value applies (default
    # 1.2). When set, it overrides that value and the page shows it read-only.
    api_minimum_tls_version: Literal["1.2", "1.3"] | None = Field(
        default=None, alias="API_MINIMUM_TLS_VERSION"
    )
    admin_minimum_tls_version: Literal["1.2", "1.3"] | None = Field(
        default=None, alias="ADMIN_MINIMUM_TLS_VERSION"
    )

    @field_validator(
        "api_minimum_tls_version",
        "admin_minimum_tls_version",
        mode="before",
    )
    @classmethod
    def _blank_minimum_tls_version_is_unset(cls, value: object) -> object:
        """``API_MINIMUM_TLS_VERSION=`` (a compose file's ``${...:-}``) is not set: the
        Configuration page's value applies."""
        if isinstance(value, str) and not value.strip():
            return None
        return value.strip() if isinstance(value, str) else value

    secure_cookies: bool = Field(default=False, alias="SECURE_COOKIES")
    # Single sign-on, deployment-managed (docs/architecture/authentication.md). Each
    # is None when the deployment does not set it, and the Configuration page's stored
    # value applies. When OIDC_ISSUER_URL is set, every identity provider setting comes
    # from these variables and the stored ones are not read; LOGIN_METHODS (a
    # comma-separated list: local, oidc, or both) is managed on its own. ``control_plane.single_sign_on_settings`` validates them at startup
    # and combines them with the stored values; nothing else reads them.
    login_methods: str | None = Field(default=None, alias="LOGIN_METHODS")
    oidc_issuer_url: str | None = Field(default=None, alias="OIDC_ISSUER_URL")
    oidc_client_id: str | None = Field(default=None, alias="OIDC_CLIENT_ID")
    oidc_client_secret_file: str | None = Field(default=None, alias="OIDC_CLIENT_SECRET_FILE")
    oidc_display_name: str | None = Field(default=None, alias="OIDC_DISPLAY_NAME")
    oidc_groups_claim: str | None = Field(default=None, alias="OIDC_GROUPS_CLAIM")
    oidc_username_claim: str | None = Field(default=None, alias="OIDC_USERNAME_CLAIM")
    oidc_allowed_group: str | None = Field(default=None, alias="OIDC_ALLOWED_GROUP")
    oidc_administrator_group: str | None = Field(default=None, alias="OIDC_ADMINISTRATOR_GROUP")
    oidc_operator_group: str | None = Field(default=None, alias="OIDC_OPERATOR_GROUP")
    oidc_viewer_group: str | None = Field(default=None, alias="OIDC_VIEWER_GROUP")
    # Where a person manages their own account at the identity provider (Keycloak's
    # account console, say). Set, it shows as Account in the user menu of everyone
    # signed in with single sign-on.
    oidc_account_url: str | None = Field(default=None, alias="OIDC_ACCOUNT_URL")
    # Retired: the one file the identity provider's private certificate authority was
    # named by. Read only to say that it is no longer read and where the file belongs
    # (the trusted-certificate-authorities folder).
    retired_oidc_ca_bundle_file: str | None = Field(default=None, alias="OIDC_CA_BUNDLE_FILE")
    # Environment only: the recovery override. True turns password sign-in back on for
    # every local account, whatever the login methods say.
    auth_force_local_login: bool = Field(default=False, alias="AUTH_FORCE_LOCAL_LOGIN")
    # Environment only, development and CI: single sign-on over plain HTTP.
    oidc_allow_insecure_http: bool = Field(default=False, alias="OIDC_ALLOW_INSECURE_HTTP")
    # A control plane API key provided to the deployment, so a provisioning system holds
    # API access from the first start with nobody signing in
    # (control_plane.provisioned_control_plane_api_key). Off unless the digest file is
    # set: a file holding the key's digest (lowercase hex SHA-256), the account it acts
    # as, the key's name, and whether that account is created as a local administrator
    # when it does not exist. Applied at every start; the key row is created once.
    provisioned_control_plane_api_key_digest_file: str | None = Field(
        default=None, alias="PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE"
    )
    provisioned_control_plane_api_key_username: str | None = Field(
        default=None, alias="PROVISIONED_CONTROL_PLANE_API_KEY_USERNAME"
    )
    provisioned_control_plane_api_key_name: str | None = Field(
        default=None, alias="PROVISIONED_CONTROL_PLANE_API_KEY_NAME"
    )
    provisioned_control_plane_api_key_create_administrator: bool = Field(
        default=False, alias="PROVISIONED_CONTROL_PLANE_API_KEY_CREATE_ADMINISTRATOR"
    )
    # The digest of the API gateway's own control plane API key, which the installer
    # generates (control_plane.api_gateway_service_account); unset in a run without the
    # gateway's key.
    api_gateway_control_plane_api_key_digest_file: str | None = Field(
        default=None, alias="API_GATEWAY_CONTROL_PLANE_API_KEY_DIGEST_FILE"
    )
    # The key's scopes, comma-separated: all-of-account (the default), permission names,
    # or both; a privileged permission (permissions.PRIVILEGED_PERMISSIONS) is reached
    # only when named here. Applied when the key's row is created.
    provisioned_control_plane_api_key_scopes: str | None = Field(
        default=None, alias="PROVISIONED_CONTROL_PLANE_API_KEY_SCOPES"
    )

    @field_validator(
        "login_methods",
        "oidc_issuer_url",
        "oidc_client_id",
        "oidc_client_secret_file",
        "oidc_display_name",
        "oidc_groups_claim",
        "oidc_username_claim",
        "oidc_allowed_group",
        "oidc_administrator_group",
        "oidc_operator_group",
        "oidc_viewer_group",
        "oidc_account_url",
        "retired_oidc_ca_bundle_file",
        "retired_catalog_git_ca_bundle_file",
        "trusted_certificate_authorities_directory",
        "provisioned_control_plane_api_key_digest_file",
        "provisioned_control_plane_api_key_username",
        "provisioned_control_plane_api_key_name",
        "provisioned_control_plane_api_key_scopes",
        "api_gateway_control_plane_api_key_digest_file",
        "alertmanager_config_directory",
    )
    @classmethod
    def _blank_single_sign_on_value_is_unset(cls, value: str | None) -> str | None:
        """A variable set to the empty string is not set: a compose file that passes
        ``${OIDC_ISSUER_URL:-}`` must not switch the settings to deployment-managed, nor
        ``${PROVISIONED_CONTROL_PLANE_API_KEY_DIGEST_FILE:-}`` provide a key."""
        if value is None:
            return None
        stripped = value.strip()
        return stripped or None

    model_config = SettingsConfigDict(case_sensitive=False, populate_by_name=True)

    @field_validator("vmalert_url", "alertmanager_url")
    @classmethod
    def _validate_alerting_service_url(cls, value: str | None, info: ValidationInfo) -> str | None:
        if value is None:
            return None
        try:
            parsed = urlsplit(value)
            port = parsed.port
        except ValueError as exc:
            raise ValueError(
                f"{(info.field_name or "the URL").upper()} is malformed ({type(exc).__name__}: {exc})"
            ) from exc
        if parsed.scheme not in {"http", "https"} or not parsed.hostname:
            raise ValueError(
                f"{(info.field_name or "the URL").upper()} must be an absolute http or https URL"
            )
        if parsed.username is not None or parsed.password is not None:
            raise ValueError(f"{(info.field_name or "the URL").upper()} must not contain user information")
        if port is not None and not 1 <= port <= 65535:
            raise ValueError(f"{(info.field_name or "the URL").upper()} has an invalid port")
        if parsed.query or parsed.fragment:
            raise ValueError(
                f"{(info.field_name or "the URL").upper()} must not contain a query or fragment"
            )
        return value.rstrip("/")

    @field_validator("model_storage_api_url")
    @classmethod
    def _validate_model_storage_api_url(cls, value: str) -> str:
        try:
            parsed = urlsplit(value)
            port = parsed.port
        except ValueError as exc:
            raise ValueError(
                f"MODEL_STORAGE_API_URL is malformed ({type(exc).__name__}: {exc})"
            ) from exc
        if parsed.scheme != "https" or not parsed.hostname:
            raise ValueError(
                "MODEL_STORAGE_API_URL must be an absolute https URL; the license key is "
                "sent as a bearer token and must never travel over plain HTTP"
            )
        if parsed.username is not None or parsed.password is not None:
            raise ValueError(
                "MODEL_STORAGE_API_URL userinfo is not allowed; the stored license key "
                "authenticates model storage requests"
            )
        if port is not None and not 1 <= port <= 65535:
            raise ValueError("MODEL_STORAGE_API_URL has an invalid port")
        if parsed.query or parsed.fragment:
            raise ValueError("MODEL_STORAGE_API_URL must not contain a query or fragment")
        return value.rstrip("/")

    @field_validator("object_storage_endpoint_url")
    @classmethod
    def _validate_object_storage_endpoint_url(cls, value: str) -> str:
        """No credential may live in this URL, because this URL is logged.

        Every failure of the package store names the endpoint so an operator knows which
        store refused them. That is only safe while the
        endpoint cannot carry userinfo or a signed query parameter, so both are refused
        here rather than redacted at every use.
        """
        try:
            parsed = urlsplit(value)
            port = parsed.port
        except ValueError as exc:
            raise ValueError(
                f"OBJECT_STORAGE_ENDPOINT_URL is malformed ({type(exc).__name__}): {exc}"
            ) from exc
        if parsed.scheme not in {"http", "https"} or not parsed.hostname:
            raise ValueError(
                "OBJECT_STORAGE_ENDPOINT_URL must be an absolute http or https URL, for "
                "example http://object-storage:9000"
            )
        if parsed.username is not None or parsed.password is not None:
            raise ValueError(
                "OBJECT_STORAGE_ENDPOINT_URL userinfo is not allowed; the access key and "
                "the secret key are read from OBJECT_STORAGE_ACCESS_KEY_FILE and "
                "OBJECT_STORAGE_SECRET_KEY_FILE"
            )
        if parsed.query or parsed.fragment:
            raise ValueError(
                "OBJECT_STORAGE_ENDPOINT_URL must not contain a query or a fragment; the "
                "endpoint is logged with every object storage failure and a signed query "
                "parameter would be logged with it"
            )
        if port is not None and not 1 <= port <= 65535:
            raise ValueError("OBJECT_STORAGE_ENDPOINT_URL has an invalid port")
        return value.rstrip("/")

    @field_validator("model_storage_sigstore_identity", mode="before")
    @classmethod
    def _blank_sigstore_identity_is_the_built_in_one(cls, value: object) -> object:
        """``MODEL_STORAGE_SIGSTORE_IDENTITY=`` (a compose file's
        ``${MODEL_STORAGE_SIGSTORE_IDENTITY:-}``) is not set: the built-in identity
        applies. A deployment that verifies nothing turns verification off instead."""
        if isinstance(value, str) and not value.strip():
            return ONPREM_AI_MODEL_SIGNING_IDENTITY
        return value.strip() if isinstance(value, str) else value

    @field_validator("model_storage_sigstore_issuer")
    @classmethod
    def _blank_sigstore_issuer_is_unset(cls, value: str | None) -> str | None:
        if value is None:
            return None
        stripped = value.strip()
        return stripped or None

    @property
    def session_secret_key(self) -> str:
        return read_required_secret(self.session_secret_file)

    @property
    def object_storage_access_key(self) -> str:
        return read_required_secret(self.object_storage_access_key_file)

    @property
    def object_storage_secret_key(self) -> str:
        return read_required_secret(self.object_storage_secret_key_file)


settings = Settings()


def verify_required_secrets(control_plane_settings: Settings) -> None:
    """Raise unless every secret this control-plane backend instance needs is readable.

    Reports all of them, not the first: an operator wiring these files into an
    orchestrator should learn about every mistake in one restart. The values are read
    and discarded -- reading is the only way to know a file is present, non-empty and
    permitted to this process -- and no value ever reaches the message.
    """
    failures = []
    for environment_variable, attribute_name in REQUIRED_SECRET_FILES:
        secret_file_path = getattr(control_plane_settings, attribute_name)
        try:
            read_required_secret(secret_file_path)
        except RuntimeError as exc:
            failures.append(f"{environment_variable} names {secret_file_path}: {exc}")
    if failures:
        raise RuntimeError(
            "This control-plane backend instance cannot start, because "
            f"{len(failures)} of its {len(REQUIRED_SECRET_FILES)} secrets cannot be used: "
            + " ".join(failures)
            + " "
            + SECRETS_COME_FROM_THE_ORCHESTRATOR
        )
