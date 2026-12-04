"""GET /api/v1/model-catalog/deploy-profiles/revisions/list over the API, against a real
git server standing in for the catalog git server."""

import uuid
from datetime import datetime

import pytest

from control_plane.auth import require_user
from control_plane.config import settings
from control_plane.permissions import Permission, Role
from tests.control_plane.accounts import account
from tests.control_plane.catalog_history_test_support import (
    GITHUB,
    PROFILE,
    PUSHED,
    RevisionCatalogs,
    revision_catalogs,  # noqa: F401 -- the fixture
)

pytestmark = pytest.mark.asyncio


LIST = "/api/v1/model-catalog/deploy-profiles/revisions/list"


async def _list(harness: RevisionCatalogs, model_catalog_id: str = GITHUB, deploy_profile_path: str = PROFILE, **query):
    return await harness.client.get(
        LIST, params={"model_catalog_id": model_catalog_id, "deploy_profile_path": deploy_profile_path, **query}
    )


async def test_the_revisions_of_a_profile_newest_first_with_their_parsed_subjects(revision_catalogs: RevisionCatalogs):
    response = await _list(revision_catalogs)

    assert response.status_code == 200, response.text
    body = response.json()
    commits = revision_catalogs.commits
    assert [row["model_catalog_revision_id"] for row in body["revisions"]] == [
        commits["x3"],
        commits["x2"],
        commits["x1"],
    ]
    newest, fix, first = body["revisions"]
    assert newest["subject"] == "Update model-x by hand"
    assert (newest["change_type"], newest["text"], newest["pull_request_number"]) == (
        None,
        "Update model-x by hand",
        None,
    )
    assert (fix["change_type"], fix["scope"], fix["breaking"], fix["text"], fix["pull_request_number"]) == (
        "fix",
        None,
        False,
        "Drop shm_size from model-x",
        79,
    )
    assert (first["change_type"], first["text"]) == ("feat", "First")
    assert all(row["applied"] for row in body["revisions"])
    assert datetime.fromisoformat(first["committed_at"]).tzinfo is not None
    assert body["read_at_model_catalog_revision_id"] == commits["x3"]
    assert body["catalog_current_model_catalog_revision_id"] == commits["x3"]
    assert body["current_revision_id"] == commits["x3"]
    assert body["next_cursor"] is None


async def test_a_catalog_from_github_links_each_commit_its_pull_request_and_the_history(revision_catalogs: RevisionCatalogs):
    body = (await _list(revision_catalogs)).json()

    repository = "https://github.com/acme/deployment-catalog"
    fix = body["revisions"][1]
    assert fix["commit_url"] == f"{repository}/commit/{revision_catalogs.commits['x2']}"
    assert fix["pull_request_url"] == f"{repository}/pull/79"
    assert body["revisions"][0]["pull_request_url"] is None
    assert body["history_url"] == f"{repository}/commits/main/{PROFILE}"


async def test_a_catalog_without_an_upstream_has_no_links(revision_catalogs: RevisionCatalogs):
    body = (await _list(revision_catalogs, PUSHED)).json()

    assert [row["commit_url"] for row in body["revisions"]] == [None, None, None]
    assert [row["pull_request_url"] for row in body["revisions"]] == [None, None, None]
    assert body["revisions"][1]["pull_request_number"] == 79
    assert body["history_url"] is None


async def test_revisions_the_catalog_has_not_been_updated_to_are_listed_as_not_applied(revision_catalogs: RevisionCatalogs):
    await revision_catalogs.set_current_revision(GITHUB, revision_catalogs.commits["readme"])

    body = (await _list(revision_catalogs)).json()

    assert [(row["model_catalog_revision_id"], row["applied"]) for row in body["revisions"]] == [
        (revision_catalogs.commits["x3"], False),
        (revision_catalogs.commits["x2"], True),
        (revision_catalogs.commits["x1"], True),
    ]
    assert body["read_at_model_catalog_revision_id"] == revision_catalogs.commits["x3"]
    assert body["catalog_current_model_catalog_revision_id"] == revision_catalogs.commits["readme"]
    assert body["current_revision_id"] == revision_catalogs.commits["x2"]


async def test_each_running_service_is_answered_on_the_profile_revision_it_runs(revision_catalogs: RevisionCatalogs):
    commits = revision_catalogs.commits
    first_at_readme = await revision_catalogs.deploy_at(GITHUB, commits["readme"])
    second_at_readme = await revision_catalogs.deploy_at(GITHUB, commits["readme"])
    at_x3 = await revision_catalogs.deploy_at(GITHUB, commits["x3"])
    at_a_lost_commit = await revision_catalogs.deploy_at(GITHUB, "0" * 40)
    await revision_catalogs.deploy_at(GITHUB, commits["x1"], removed=True)
    await revision_catalogs.deploy_at(PUSHED, commits["pushed-x1"])

    body = (await _list(revision_catalogs)).json()

    answered = {entry["inference_service_id"]: entry for entry in body["deployed_revisions"]}
    # One entry per running service of this profile in this catalog: not the service
    # whose only replica is being removed, not the other catalog's.
    assert set(answered) == {first_at_readme, second_at_readme, at_x3, at_a_lost_commit}
    assert {
        service: (entry["model_catalog_revision_id"], entry["shown_on_revision_id"], entry["replica_count"])
        for service, entry in answered.items()
    } == {
        first_at_readme: (commits["readme"], commits["x2"], 1),
        second_at_readme: (commits["readme"], commits["x2"], 1),
        at_x3: (commits["x3"], commits["x3"], 1),
        at_a_lost_commit: ("0" * 40, None, 1),
    }
    assert set(answered[at_x3]) == {
        "inference_service_id",
        "routing_model_id",
        "model_catalog_revision_id",
        "shown_on_revision_id",
        "replica_count",
        "deploy_profile_edited",
        "redeploy_unavailable_reason",
    }
    assert answered[at_x3]["routing_model_id"] == "model-a"


async def test_a_service_edited_at_deploy_is_answered_as_edited_with_why_it_cannot_be_redeployed(
    revision_catalogs: RevisionCatalogs,
):
    from control_plane.inference_service_inventory import current_deploy_profile_digests
    from control_plane.models import DesiredInferenceServiceRow

    edited = await revision_catalogs.deploy_at(GITHUB, revision_catalogs.commits["x3"])
    plain = await revision_catalogs.deploy_at(GITHUB, revision_catalogs.commits["x3"])
    async with revision_catalogs.sessions() as database_session:
        for service_id, snapshot_digest in ((edited, "sha256:" + "e" * 64), (plain, None)):
            service = await database_session.get(DesiredInferenceServiceRow, service_id)
            digests = await current_deploy_profile_digests(database_session, [service])
            current_digest = digests[(GITHUB, PROFILE)]
            service.deploy_profile_digest = current_digest
            service.deployed_profile_snapshot_digest = snapshot_digest or current_digest
        await database_session.commit()

    answered = {
        entry["inference_service_id"]: entry for entry in (await _list(revision_catalogs)).json()["deployed_revisions"]
    }

    assert answered[edited]["deploy_profile_edited"] is True
    assert "edited at deploy" in answered[edited]["redeploy_unavailable_reason"]
    assert answered[plain]["deploy_profile_edited"] is False
    assert answered[plain]["redeploy_unavailable_reason"] is None


async def test_the_replicas_of_one_service_are_counted_without_those_being_removed(
    revision_catalogs: RevisionCatalogs,
):
    from datetime import UTC
    from datetime import datetime as moment

    from control_plane.models import DesiredInferenceServiceReplicaRow
    from sqlalchemy import select

    service_id = await revision_catalogs.deploy_at(GITHUB, revision_catalogs.commits["x3"])
    async with revision_catalogs.sessions() as database_session:
        replica = (
            await database_session.scalars(
                select(DesiredInferenceServiceReplicaRow).where(
                    DesiredInferenceServiceReplicaRow.inference_service_id == service_id
                )
            )
        ).one()
        for number, removed in ((2, False), (3, True)):
            database_session.add(
                DesiredInferenceServiceReplicaRow(
                    **{
                        column.name: getattr(replica, column.name)
                        for column in DesiredInferenceServiceReplicaRow.__table__.columns
                        if column.name not in ("inference_service_replica_id", "removal_requested_at")
                    },
                    inference_service_replica_id=f"___probe___-replica-{number}",
                    removal_requested_at=moment.now(UTC) if removed else None,
                )
            )
        await database_session.commit()

    [entry] = (await _list(revision_catalogs)).json()["deployed_revisions"]

    assert entry["inference_service_id"] == service_id
    assert entry["replica_count"] == 2


async def test_a_profile_nothing_runs_has_an_empty_list_of_deployed_revisions(revision_catalogs: RevisionCatalogs):
    assert (await _list(revision_catalogs)).json()["deployed_revisions"] == []


async def test_an_account_that_cannot_read_inference_services_gets_the_history_without_deployments(
    revision_catalogs: RevisionCatalogs,
):
    from control_plane.main import fastapi_app

    await revision_catalogs.deploy_at(GITHUB, revision_catalogs.commits["x3"])
    reader = account("___probe___-catalog-reader", Role.VIEWER, user_id=uuid.uuid4())
    reader = reader.model_copy(update={"permissions": [Permission.MODEL_CATALOG_READ.value]})
    fastapi_app.dependency_overrides[require_user] = lambda: reader

    response = await _list(revision_catalogs)

    assert response.status_code == 200, response.text
    assert response.json()["deployed_revisions"] is None
    assert len(response.json()["revisions"]) == 3


async def test_an_account_that_cannot_read_the_catalog_is_refused(revision_catalogs: RevisionCatalogs):
    from control_plane.main import fastapi_app

    stranger = account("___probe___-stranger", Role.VIEWER, user_id=uuid.uuid4())
    stranger = stranger.model_copy(update={"permissions": [Permission.INFERENCE_SERVICES_READ.value]})
    fastapi_app.dependency_overrides[require_user] = lambda: stranger

    assert (await _list(revision_catalogs)).status_code == 403


async def test_the_list_pages_by_the_last_rows_commit(revision_catalogs: RevisionCatalogs):
    first = (await _list(revision_catalogs, limit=2)).json()

    assert [row["model_catalog_revision_id"] for row in first["revisions"]] == [
        revision_catalogs.commits["x3"],
        revision_catalogs.commits["x2"],
    ]
    assert first["next_cursor"] == revision_catalogs.commits["x2"]

    second = (await _list(revision_catalogs, limit=2, cursor=first["next_cursor"])).json()

    assert [row["model_catalog_revision_id"] for row in second["revisions"]] == [revision_catalogs.commits["x1"]]
    assert second["next_cursor"] is None
    # What does not depend on the page is the same on every page.
    assert second["current_revision_id"] == revision_catalogs.commits["x3"]


async def test_a_cursor_that_is_no_row_of_the_list_is_refused(revision_catalogs: RevisionCatalogs):
    response = await _list(revision_catalogs, cursor="f" * 40)

    assert response.status_code == 422
    assert "next_cursor" in response.json()["detail"]


async def test_a_profile_that_does_not_read_still_has_its_history(revision_catalogs: RevisionCatalogs):
    repository = revision_catalogs.repositories[GITHUB]
    broken = repository.commit("gpu-a/model-broken/ai-deploy.yaml", "not: a profile\n", "feat: broken")
    repository.push()
    await revision_catalogs.set_current_revision(GITHUB, broken)

    response = await _list(revision_catalogs, deploy_profile_path="gpu-a/model-broken")

    assert response.status_code == 200, response.text
    assert [row["model_catalog_revision_id"] for row in response.json()["revisions"]] == [broken]


async def test_an_unknown_catalog_and_an_unknown_profile_are_not_found(revision_catalogs: RevisionCatalogs):
    unknown_catalog = await _list(revision_catalogs, "0199e1a2-0000-7000-8000-00000000dead")
    unknown_profile = await _list(revision_catalogs, deploy_profile_path="gpu-a/model-nobody-has")

    assert unknown_catalog.status_code == 404
    assert unknown_profile.status_code == 404
    assert "gpu-a/model-nobody-has" in unknown_profile.json()["detail"]


async def test_a_git_server_that_does_not_answer_is_a_503_with_the_reason(
    revision_catalogs: RevisionCatalogs, monkeypatch: pytest.MonkeyPatch
):
    monkeypatch.setattr(settings, "catalog_git_url", "http://127.0.0.1:9")

    response = await _list(revision_catalogs)

    assert response.status_code == 503
    assert "catalog git server" in response.json()["detail"]


async def test_the_history_link_encodes_the_profile_path():
    from control_plane.deploy_profile_revision_reads import _history_url

    assert (
        _history_url("https://github.com/acme/deployment-catalog", "refs/heads/main", "gpu a/model#1")
        == "https://github.com/acme/deployment-catalog/commits/main/gpu%20a/model%231"
    )
    assert _history_url(None, "main", "gpu-a/model-x") is None


async def test_a_row_stays_within_its_size_budget(revision_catalogs: RevisionCatalogs):
    # As MCP answers it (compact JSON), for a subject as long as a commit subject gets.
    import json

    from tests.control_plane.catalog_test_support import test_profile_marker

    repository = revision_catalogs.repositories[GITHUB]
    subject = "fix(catalog): model-x: " + "a long change description " * 6 + "(#12345)"
    heavy = repository.commit(f"{PROFILE}/ai-deploy.yaml", test_profile_marker("model-x-heavy"), subject)
    repository.push()
    await revision_catalogs.set_current_revision(GITHUB, heavy)

    answer = await _list(revision_catalogs)

    assert answer.status_code == 200, answer.text
    rows = answer.json()["revisions"]
    assert rows[0]["model_catalog_revision_id"] == heavy
    sizes = [len(json.dumps(row, separators=(",", ":"))) for row in rows]
    assert max(sizes) <= 1200, sizes
