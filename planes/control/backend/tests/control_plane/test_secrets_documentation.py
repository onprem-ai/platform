"""The secrets guide must cover the files checked at startup and the costs of rotation."""

from pathlib import Path

from control_plane.config import REQUIRED_SECRET_FILES, Settings
from control_plane.docs_content import DOCUMENTATION_DIRECTORY, read_document

CONTROL_DIRECTORY = Path(__file__).resolve().parents[3]


def _secrets_page_body() -> str:
    document = read_document(
        DOCUMENTATION_DIRECTORY, "guides", "secrets.md", topic="machine-administration"
    )
    assert document is not None, "docs/guides/machine-administration/secrets.md is missing"
    return document.content


class TestSecretsPageContent:
    def test_it_names_every_secret_file(self) -> None:
        body = _secrets_page_body()
        for _, attribute in REQUIRED_SECRET_FILES:
            name = Path(Settings.model_fields[attribute].default).name
            assert f"`{name}`" in body

    def test_it_names_the_environment_variables(self) -> None:
        body = _secrets_page_body()
        for environment_variable, _ in REQUIRED_SECRET_FILES:
            assert f"`{environment_variable}`" in body

    def test_it_warns_that_rotating_the_session_key_logs_everyone_out(self) -> None:
        body = _secrets_page_body().lower()
        assert "signed out" in body

    def test_it_warns_that_the_configuration_encryption_key_must_not_change_lightly(self) -> None:
        body = _secrets_page_body()
        assert "unreadable" in body
        assert "license key" in body.lower()
        # The same key also protects the opt-in stored copies of API key secrets: the
        # page must say both what is lost (the copies) and what is not (the keys,
        # which the API gateway checks by digest), or an operator rotating the key
        # will believe every API key died with it.
        assert "stored copy of every API gateway key secret" in body
        assert "keep working" in body

    def test_it_documents_the_dev_helper(self) -> None:
        body = _secrets_page_body()
        assert "create-dev-secrets.sh" in body
        assert "run-dev.sh" in body

    def test_it_explains_why_there_is_no_control_plane_path(self) -> None:
        body = _secrets_page_body().lower()
        assert "no user interface" in body or "no page" in body.lower()

    def test_it_never_names_the_shipped_object_storage_by_name(self) -> None:
        """Operator-facing vocabulary says "object storage", never a product name."""
        assert "garage" not in _secrets_page_body().lower()
        assert "rustfs" not in _secrets_page_body().lower()


class TestReadmeDescribesTheSecretsMechanism:
    def test_it_does_not_claim_init_generates_keys(self) -> None:
        readme = (CONTROL_DIRECTORY / "README.md").read_text(encoding="utf-8")
        assert "generates missing keys" not in readme

    def test_it_points_developers_at_the_helper_script(self) -> None:
        readme = (CONTROL_DIRECTORY / "README.md").read_text(encoding="utf-8")
        assert "create-dev-secrets.sh" in readme
