"""Permissions and roles (docs/architecture/authentication.md).

Every route asks for one permission, and the built-in roles keep exactly the rights the
administrator flag stood for: the Operator role is what an account without the flag could
do, route for route.
"""

import uuid

import pytest
from fastapi import HTTPException
from fastapi.routing import APIRoute

from control_plane.auth import require_permission, user_from_roles
from control_plane.models import UserRow
from control_plane.auth import require_user
from control_plane.permissions import (
    PRIVILEGED_PERMISSIONS,
    ROLE_DESCRIPTIONS,
    ROLE_DISPLAY_NAMES,
    ROLE_PERMISSIONS,
    Permission,
    Role,
    narrowed_by_key_scopes,
    permissions_of_roles,
)

#: The routes anyone may call: signing in and out, the version and health checks, and
#: /llms.txt, which tells an agent how to get a key.
_OPEN_ROUTES = {
    "/api/auth/status",
    "/api/auth/setup",
    "/api/auth/login",
    "/api/auth/recovery/check",
    "/api/auth/recovery/set-password",
    "/api/auth/recovery/sign-in",
    "/api/auth/me",
    "/api/auth/logout",
    "/api/auth/oidc/login",
    "/api/auth/oidc/callback",
    "/api/version",
    "/health",
    "/llms.txt",
}

#: The routes any signed-in caller may use, which need a caller and no permission: a
#: control plane API key reads what it may do, and gives up its access.
_ANY_CALLER_ROUTES = {
    "/api/v1/control-plane/api-keys/get-own",
    "/api/v1/control-plane/api-keys/revoke-own",
}


@pytest.fixture
def routes(tmp_path, monkeypatch: pytest.MonkeyPatch) -> list[APIRoute]:
    """Every route the control plane serves. ``control_plane.main`` reads the session
    secret once, at import, as every suite that imports it arranges first. Read for each
    test: a suite that adds test-only routes to the application for its own tests (and
    removes them afterwards) is no route of the control plane's."""
    from control_plane.config import settings

    session_secret_path = tmp_path / "session-key"
    session_secret_path.write_text("test-session-secret", encoding="utf-8")
    monkeypatch.setattr(settings, "session_secret_file", str(session_secret_path))
    from control_plane.main import fastapi_app

    return [route for route in _routes(fastapi_app) if not route.path.startswith("/api/v1/testing/")]


def _routes(fastapi_app) -> list[APIRoute]:
    routes: list[APIRoute] = []

    def walk(candidates) -> None:
        for route in candidates:
            included = getattr(route, "original_router", None)
            if included is not None:
                walk(included.routes)
            elif isinstance(route, APIRoute):
                routes.append(route)

    walk(fastapi_app.routes)
    return routes


def _permissions_asked(dependant) -> set[Permission]:
    asked: set[Permission] = set()
    for dependency in dependant.dependencies:
        required = getattr(dependency.call, "required_permission", None)
        if required is not None:
            asked.add(required)
        asked |= _permissions_asked(dependency)
    return asked


def test_every_route_asks_for_exactly_one_permission(routes: list[APIRoute]) -> None:
    """A route cannot be added without deciding who may call it."""
    missing, several = [], []
    for route in routes:
        if route.path in _OPEN_ROUTES | _ANY_CALLER_ROUTES:
            continue
        asked = _permissions_asked(route.dependant)
        if not asked:
            missing.append(f"{sorted(route.methods)} {route.path}")
        elif len(asked) > 1:
            several.append(f"{sorted(route.methods)} {route.path}: {sorted(asked)}")
    assert not missing, (
        "These routes ask for no permission; give each Depends(require_permission(...)):\n"
        + "\n".join(missing)
    )
    assert not several, "These routes ask for more than one permission:\n" + "\n".join(several)


def test_the_open_routes_ask_for_none(routes: list[APIRoute]) -> None:
    for route in routes:
        if route.path in _OPEN_ROUTES:
            assert not _permissions_asked(route.dependant), route.path


def test_the_routes_of_any_caller_still_need_a_caller(routes: list[APIRoute]) -> None:
    def calls(dependant) -> set[object]:
        return {each.call for each in dependant.dependencies}.union(
            *(calls(each) for each in dependant.dependencies)
        )

    found = {route.path: route for route in routes if route.path in _ANY_CALLER_ROUTES}
    assert set(found) == _ANY_CALLER_ROUTES
    for path, route in found.items():
        assert require_user in calls(route.dependant), path


def test_every_permission_is_asked_for_by_some_route(routes: list[APIRoute]) -> None:
    """A permission no route asks for is a name that grants nothing. The two checked in
    a route's body instead of its dependency are listed by name."""
    asked = set()
    for route in routes:
        asked |= _permissions_asked(route.dependant)
    checked_in_body = {
        Permission.INFERENCE_NODE_LOGS_WRITE,  # stopping another account's follow
        Permission.CONTROL_PLANE_API_KEYS_READ,  # every account's keys
        Permission.CONTROL_PLANE_API_KEYS_REVOKE_ANY,  # revoking another account's key
    }
    assert set(Permission) - asked - checked_in_body == set()


def test_the_administrator_holds_every_permission() -> None:
    assert ROLE_PERMISSIONS[Role.ADMINISTRATOR] == frozenset(Permission)


def test_the_operator_is_what_an_account_without_the_administrator_flag_could_do(
    routes: list[APIRoute],
) -> None:
    """Route for route: every route open to any signed-in account before roles existed
    is one an Operator may call, and no administrator-only route is. The list is
    today's routes open to the Operator, by path."""
    operator = permissions_of_roles({Role.OPERATOR})
    not_administrator_only = {
        # Added with the roles: every role holds it; it did not exist
        # under the administrator flag.
        "/api/v1/error-reports/submit",
        # Added with passwords: every person changes their own.
        "/api/v1/users/change-own-password",
        "/api/v1/model-catalog/deploy-profiles/list",
        "/api/v1/model-catalog/deploy-profiles/search",
        "/api/v1/model-catalog/deploy-profiles/get",
        "/api/v1/model-catalog/deploy-profiles/performance-benchmarks/get",
        "/api/v1/model-catalog/deploy-profiles/embedding-benchmarks/get",
        "/api/v1/model-catalog/deploy-profiles/ocr-benchmarks/get",
        "/api/v1/model-catalog/deploy-profiles/decision-benchmarks/get",
        "/api/v1/model-catalog/deploy-profiles/agentic-benchmarks/get",
        "/api/v1/model-catalog/deploy-profiles/document/get",
        "/api/v1/model-catalog/deploy-profiles/revisions/list",
        "/api/v1/model-catalog/deploy-profiles/find-by-path",
        "/api/v1/model-catalog/deploy-profiles/list-files",
        "/api/v1/model-catalog/deploy-profiles/read-file",
        "/api/v1/model-catalog/deploy-profiles/read-logo",
        "/api/v1/model-catalog/deploy-profiles/check",
        "/api/v1/model-catalog/catalogs/list",
        "/api/v1/model-catalog/catalogs/git-access",
        "/api/v1/model-catalog/catalogs/files/list",
        "/api/v1/model-catalog/catalogs/files/read",
        "/api/config/license-key GET",
        "/api/config/system GET",
        "/api/config/inference-node-endpoints GET",
        # The addresses and ports of every control-plane machine; the change is the
        # administrator's.
        "/api/config/network-settings",
        "/api/config/error-reports GET",
        "/api/config/test-request-failures GET",
        # Added with the replica benchmark image setting: an Operator reads settings;
        # changing one stays administrator-only.
        "/api/config/replica-benchmark GET",
        # Added with the replica removal grace: an Operator reads settings; changing it
        # stays administrator-only.
        "/api/config/replica-removal GET",
        # Added with the API gateway retries: likewise.
        "/api/config/api-gateway-retries GET",
        "/api/config/api-gateway-streaming GET",
        # Added with the beta features: an Operator reads settings, so it reads which
        # beta features are switched on; switching one stays administrator-only.
        "/api/config/beta-features GET",
        # Added with the automatic disk cleanup: an Operator reads settings; switching it
        # stays administrator-only.
        "/api/config/automatic-disk-cleanup GET",
        # Added with the outbound proxy: an Operator reads the settings; checking the
        # destinations through the proxy sends the proxy's credentials and traffic
        # outside, so it stays administrator-only.
        "/api/config/outbound-proxy GET",
        "/api/gateway/endpoints",
        "/api/v1/inference-nodes/list",
        # Added with the overview methods: the same nodes an Operator lists,
        # in short rows, and one of them in full.
        "/api/v1/inference-nodes/overview",
        "/api/v1/inference-nodes/get",
        # Added with the Locations page: where the machines an Operator already lists are.
        "/api/v1/locations/list",
        "/api/v1/inference-nodes/model-artifacts/list",
        "/api/v1/inference-nodes/model-artifacts/request-download",
        "/api/v1/inference-nodes/cached-file-sets/remove",
        "/api/v1/inference-nodes/model-artifacts/deploy-profiles/remove",
        "/api/v1/inference-nodes/cached-file-sets/retry",
        "/api/v1/inference-nodes/model-artifacts/model-images/remove",
        "/api/v1/inference-nodes/model-artifacts/model-images/retry",
        # Added with the download pause: an Operator who downloads gives one download
        # priority over another.
        "/api/v1/inference-nodes/cached-file-sets/pause",
        "/api/v1/inference-nodes/cached-file-sets/resume",
        "/api/v1/inference-nodes/model-artifacts/model-images/pause",
        "/api/v1/inference-nodes/model-artifacts/model-images/resume",
        "/api/v1/inference-services/propose-replica-placement",
        # Added with the profile edit at deploy: an Operator who deploys chooses the GPU
        # memory a service books, and reads the profile a service runs.
        "/api/v1/inference-services/propose-gpu-memory-edit",
        "/api/v1/inference-services/deployed-profiles/list-files",
        "/api/v1/inference-services/deployed-profiles/read-file",
        "/api/v1/inference-services/deployed-profiles/get",
        "/api/v1/inference-services/begin-deploy",
        "/api/v1/inference-services/deploy",
        "/api/v1/inference-services/set-replicas",
        "/api/v1/inference-services/redeploy",
        "/api/v1/inference-services/list",
        "/api/v1/inference-services/overview",
        "/api/v1/inference-services/get",
        # Added with the replica phase history: an Operator who reads a service reads
        # what happened to its replicas.
        "/api/v1/inference-services/replica-events/list",
        "/api/v1/inference-services/replica-events/search",
        "/api/v1/inference-services/undeploy",
        "/api/v1/inference-services/replicas/undeploy",
        "/api/v1/inference-services/replicas/restart",
        "/api/v1/inference-services/replicas/retry",
        # The replica benchmark: an Operator who deploys a model measures it.
        "/api/v1/inference-services/replicas/benchmark/start",
        "/api/v1/inference-services/replicas/benchmark/get",
        "/api/v1/inference-services/replicas/benchmark/cancel",
        # The capability tests: an Operator who deploys a model checks what it answers.
        "/api/v1/inference-services/capability-tests/run",
        "/api/v1/inference-services/replicas/follow-output",
        "/api/v1/inference-services/replicas/renew-output-follow",
        "/api/v1/inference-services/replicas/stop-output-follow",
        "/api/v1/settings/error-trace-policy/get",
        # Configuration → Providers: an Operator reads settings.
        "/api/v1/settings/model-weight-providers/list",
        "/api/v1/settings/model-weight-providers/model-signing-trust",
        "/api/v1/live-channels/list",
        "/api/v1/live-channels/get",
        # The bounded waits on what an Operator reads already (control_plane.wait_for_change).
        "/api/v1/inference-services/replicas/wait-for-change",
        "/api/v1/inference-services/replicas/benchmark/wait-for-change",
        "/api/v1/inference-nodes/model-artifacts/wait-for-change",
        "/api/v1/model-catalog/catalogs/wait-for-change",
        "/api/v1/operator-surfaces/list",
        # Reading the documentation finds a section by its words.
        "/api/docs/search",
        "/api/v1/inference-nodes/compute-devices/inspect-processes",
        "/api/v1/inference-nodes/containers/inspect",
        "/api/v1/api-gateway/keys/list",
        "/api/v1/control-plane/api-keys/list",
        "/api/v1/control-plane/api-keys/create",
        "/api/v1/control-plane/api-keys/revoke",
        "/api/v1/control-plane/api-keys/reveal-key",
        # Added with agent access by confirmation: whoever makes their own keys copies
        # the instructions for their own agent.
        "/api/v1/control-plane/api-keys/agent-access-instructions/get",
        "/api/v1/env-files/list",
        "/api/v1/service-uptime/daily-uptime",
        "/api/v1/service-uptime/events",
        "/api/v1/service-uptime/timeline",
        "/api/v1/service-uptime/overview",
        "/api/v1/service-uptime/timeline/events",
        "/api/v1/service-uptime/timeline/gpu-sensors",
        "/api/v1/usage/gateway/token-usage",
        "/api/v1/usage/gateway/passthrough-request-usage",
        "/api/v1/usage/gpu/power-usage",
        "/api/v1/usage/gateway/kv-cache-utilization",
        "/api/v1/usage/prefix-cache-hit-rate",
        "/api/v1/usage/overview",
        "/api/v1/usage/gateway/unsuccessful-requests",
        "/api/v1/usage/gpu-power-and-energy",
        "/api/v1/usage/live-traffic",
        "/api/v1/inference-nodes/live-use",
        # Added with the disk usage read: what fills each machine, from the inference
        # nodes' reports and the control plane node's own measurement.
        "/api/v1/disk-usage/list",
        "/api/v1/disk-usage/get",
        # Added with prune: an Operator who removes an unused cached fileset gets space
        # back the same way, several at once.
        "/api/v1/disk-usage/prune",
        "/api/v1/inference-nodes/model-artifacts/overview",
        "/api/v1/alerts/rules/search",
        "/api/docs/overview",
        "/api/v1/usage/gateway/unsuccessful-requests-timeline",
        "/api/v1/time-series/inference-nodes/list-latest-sample-times",
        # Added with the DevOps agent: an Operator reads metrics and chats with it.
        "/api/v1/time-series/query",
        "/api/v1/time-series/query-range",
        "/api/v1/time-series/list-names",
        # Added with Grafana access: the same reads in the Prometheus HTTP API.
        "/api/v1/prometheus/api/v1/query",
        "/api/v1/prometheus/api/v1/query_range",
        "/api/v1/prometheus/api/v1/series",
        "/api/v1/prometheus/api/v1/labels",
        "/api/v1/prometheus/api/v1/label/{label_name}/values",
        "/api/v1/prometheus/api/v1/metadata",
        "/api/v1/prometheus/api/v1/status/buildinfo",
        "/api/v1/devops-agent/threads/list",
        "/api/v1/devops-agent/threads/get",
        "/api/v1/devops-agent/threads/delete",
        "/api/v1/devops-agent/threads/download",
        # Added with compaction: who chats with the agent compacts a conversation.
        "/api/v1/devops-agent/threads/compact",
        "/api/v1/alerts/rules",
        "/api/v1/alerts/active",
        # Added with acknowledging and silencing alerts: the Operator who answers an
        # alert marks it as known.
        "/api/v1/alerts/acknowledge",
        "/api/v1/alerts/silence",
        "/api/v1/alerts/end-silence",
        # Added with alert notifications: an Operator reads settings, so it reads the
        # notification configuration and templates (never the secrets).
        "/api/v1/alert-notifications/config/get",
        "/api/v1/alert-notifications/templates/get",
        "/api/docs/index",
        # Added with the agent skills: whoever reads the documentation reads the skills
        # that point to it.
        "/api/v1/agent-skills/list",
        "/api/v1/agent-skills/get",
        "/api/docs/content",
        # Added with the documentation's downloads: whoever reads a document reads the
        # file it offers.
        "/api/docs/download",
        "/api/certificates/ca-info",
        "/api/certificates/ca.crt",
        "/api/certificates/list",
        "/api/v1/logs/read-archive",
        "/api/v1/logs/download-archive",
        # Added with logs/read: an Operator reads the inference node logs it could
        # already read whole through the console log window.
        "/api/v1/logs/list",
        "/api/v1/logs/read",
        "/api/control-plane/status",
        # git over HTTPS for catalogs: an Operator clones (model-catalog:read); a push
        # asks for model-catalog:write in the request, which the Operator lacks.
        "/git/{path:path}",
    }
    seen = set()
    for route in routes:
        if route.path in _OPEN_ROUTES | _ANY_CALLER_ROUTES:
            continue
        for method in route.methods:
            name = f"{route.path} {method}"
            key = name if name in not_administrator_only else route.path
            (asked,) = _permissions_asked(route.dependant)
            allowed = asked in operator
            if key in not_administrator_only:
                seen.add(key)
                assert allowed, f"{method} {route.path} was open to every account; {asked} is not the Operator's"
            else:
                assert not allowed, (
                    f"{method} {route.path} was administrator-only; the Operator holds {asked}"
                )
    assert seen == not_administrator_only, sorted(not_administrator_only - seen)


def test_the_viewer_reads_everything_and_changes_nothing() -> None:
    viewer = permissions_of_roles({Role.VIEWER})
    for permission in Permission:
        if permission.value.endswith(":read"):
            assert permission in viewer, permission
    changes = {
        p
        for p in viewer
        if not p.value.endswith(":read")
        and p
        not in {
            Permission.CONTROL_PLANE_API_KEYS_WRITE,
            Permission.ERROR_REPORTS_SUBMIT,
            Permission.USERS_CHANGE_OWN_PASSWORD,
        }
    }
    assert changes == set()


def test_the_error_report_submitter_submits_and_reads_nothing() -> None:
    assert ROLE_PERMISSIONS[Role.ERROR_REPORT_SUBMITTER] == {Permission.ERROR_REPORTS_SUBMIT}


def test_an_account_may_do_what_any_of_its_roles_allows() -> None:
    both = permissions_of_roles({Role.OPERATOR, Role.VIEWER})
    assert Permission.INFERENCE_SERVICES_WRITE in both  # the Operator's
    assert Permission.AUDIT_LOG_READ in both  # the Viewer's
    assert Permission.SETTINGS_WRITE not in both  # neither's


def test_every_role_has_a_name_and_a_description() -> None:
    for role in Role:
        assert ROLE_DISPLAY_NAMES[role]
        assert ROLE_DESCRIPTIONS[role].endswith(".")


def _account(roles: set[Role]):
    row = UserRow(user_id=uuid.uuid4(), username="___probe___account", email=None)
    return user_from_roles(row, frozenset(roles))


@pytest.mark.asyncio
async def test_a_refusal_names_the_permission_and_the_roles_that_hold_it() -> None:
    check = require_permission(Permission.SETTINGS_WRITE)
    with pytest.raises(HTTPException) as refused:
        await check(_account({Role.VIEWER}))
    assert refused.value.status_code == 403
    assert "settings:write" in refused.value.detail
    assert "Administrator" in refused.value.detail
    assert "Configuration → Access → Users" in refused.value.detail
    allowed = _account({Role.ADMINISTRATOR})
    assert await check(allowed) is allowed


#: Protocol endpoints whose permission depends on the request, checked by their own
#: dependency through the same control plane API key verification: git over HTTPS for
#: catalogs reads with model-catalog:read and pushes with model-catalog:write
#: (control_plane.catalog_git_server, tests/control_plane/test_catalog_git_server.py).
_PROTOCOL_ENDPOINTS = {"/git/{path:path}": "_require_git_permission"}


def test_no_route_refuses_a_control_plane_api_key_outright(routes: list[APIRoute]) -> None:
    """Everything is possible programmatically: every route that asks for a permission
    asks it the one way, ``require_permission``, which a browser session and a control
    plane API key both pass when they hold it. A dependency that refuses keys outright
    (a browser-only route) has no place, whatever the permission."""
    browser_only = []
    for route in routes:
        for dependency in _dependency_calls(route.dependant):
            name = getattr(dependency, "__name__", "")
            if _PROTOCOL_ENDPOINTS.get(route.path) == name:
                continue
            if getattr(dependency, "required_permission", None) is not None and not name.startswith(
                "require_permission_"
            ):
                browser_only.append(f"{sorted(route.methods)} {route.path}: {name}")
    assert not browser_only, (
        "These routes ask for their permission another way than require_permission, so a "
        "control plane API key may be refused outright; use require_permission and mark "
        "the permission privileged (permissions.PRIVILEGED_PERMISSIONS) if a key should "
        "reach it only when named:\n" + "\n".join(browser_only)
    )


def _dependency_calls(dependant) -> list:
    calls = []
    for dependency in dependant.dependencies:
        calls.append(dependency.call)
        calls.extend(_dependency_calls(dependency))
    return calls


def test_the_privileged_permissions_are_the_sensitive_ones() -> None:
    """Pinned: a permission joins this list only with a reason in permissions.py. API
    gateway keys are not on it, revealing their stored secret included: an API gateway
    key reaches only the API gateway."""
    assert {permission.value for permission in PRIVILEGED_PERMISSIONS} == {
        "control-plane-api-keys:read",
        "control-plane-api-keys:write",
        "control-plane-api-keys:revoke-any",
        "env-files:reveal",
        "alert-notification-secrets:reveal",
        "users:read",
        "users:write",
        "users:change-own-password",
        "single-sign-on-settings:read",
        "single-sign-on-settings:write",
        "certificates:rotate-root",
        "model-catalog:write",
        "model-weight-provider-access-tokens:write",
    }


def test_all_of_account_reaches_everything_but_the_privileged_permissions() -> None:
    held = permissions_of_roles({Role.ADMINISTRATOR})
    assert narrowed_by_key_scopes(held, ["all-of-account"]) == held - PRIVILEGED_PERMISSIONS
    named = narrowed_by_key_scopes(held, ["all-of-account", "users:read"])
    assert named == (held - PRIVILEGED_PERMISSIONS) | {Permission.USERS_READ}
    # A scope never widens the account: an Operator's key naming users:write gets nothing
    # from it.
    operator = permissions_of_roles({Role.OPERATOR})
    assert Permission.USERS_WRITE not in narrowed_by_key_scopes(
        operator, ["all-of-account", "users:write"]
    )


def test_prometheus_read_is_every_readers_and_alone_opens_only_itself() -> None:
    """The scope of a Grafana data source's key: every role that reads holds it, a key
    with ``all-of-account`` reaches it, and a key naming only it holds nothing else."""
    for role in (Role.ADMINISTRATOR, Role.OPERATOR, Role.VIEWER):
        assert Permission.PROMETHEUS_READ in permissions_of_roles({role})
    assert Permission.PROMETHEUS_READ not in permissions_of_roles({Role.ERROR_REPORT_SUBMITTER})
    assert Permission.PROMETHEUS_READ not in PRIVILEGED_PERMISSIONS
    held = permissions_of_roles({Role.ADMINISTRATOR})
    assert Permission.PROMETHEUS_READ in narrowed_by_key_scopes(held, ["all-of-account"])
    assert narrowed_by_key_scopes(held, ["prometheus:read"]) == {Permission.PROMETHEUS_READ}


def test_every_privileged_permission_says_what_it_opens() -> None:
    from control_plane.permissions import PRIVILEGED_PERMISSION_DESCRIPTIONS

    assert set(PRIVILEGED_PERMISSION_DESCRIPTIONS) == PRIVILEGED_PERMISSIONS


def test_a_provider_access_token_is_set_and_cleared_with_its_own_privileged_permission(
    routes: list[APIRoute],
) -> None:
    """Storing a provider's access token hands the control plane a credential, so a key
    with the default scope cannot do it: both routes ask for the one privileged
    permission, never for settings:write."""
    asked_by_path = {
        route.path: _permissions_asked(route.dependant)
        for route in routes
        if route.path.startswith("/api/v1/settings/model-weight-providers/")
    }
    for path in (
        "/api/v1/settings/model-weight-providers/set-access-token",
        "/api/v1/settings/model-weight-providers/clear-access-token",
    ):
        assert asked_by_path[path] == {Permission.MODEL_WEIGHT_PROVIDER_ACCESS_TOKENS_WRITE}
    assert Permission.MODEL_WEIGHT_PROVIDER_ACCESS_TOKENS_WRITE in PRIVILEGED_PERMISSIONS
