"""The operator documentation for secrets exists and says what it must (CLAUDE.md
operator surface -- providing a secret has no control-plane path, so documentation is the
only operator path for this capability, and this is its regression guard).

These tests read the real documentation tree and the real `README.md`, not a synthetic
fixture: the value of the assertions is that the shipped page, the one the Documentation
UI actually serves, carries every fact an operator depends on -- the four secret names
and the two facts about what rotating one costs -- and that the README describes the same
mechanism the compose file implements.
"""

from pathlib import Path

from control_plane.docs_content import DOCUMENTATION_DIRECTORY, parse_frontmatter, read_document

CONTROL_DIRECTORY = Path(__file__).resolve().parents[3]
SECRET_NAMES = (
    "session_key",
    "config_encryption_key",
    "object_storage_access_key",
    "object_storage_secret_key",
)


def _secrets_page_body() -> str:
    document = read_document(
        DOCUMENTATION_DIRECTORY, "guides", "secrets.md", topic="machine-administration"
    )
    assert document is not None, "docs/guides/machine-administration/secrets.md is missing"
    return document.content


class TestSecretsPageFrontmatter:
    def test_the_file_exists_with_the_three_required_fields(self) -> None:
        page_path = DOCUMENTATION_DIRECTORY / "guides" / "machine-administration" / "secrets.md"
        assert page_path.is_file()
        fields, _body = parse_frontmatter(page_path.read_text(encoding="utf-8"))
        assert fields.get("title") == "Secrets"
        assert fields.get("order") == "36"
        assert "topic" not in fields
        assert fields.get("description", "") != ""

    def test_it_orders_after_data_directories_in_the_guides_group(self) -> None:
        data_directories_fields, _ = parse_frontmatter(
            (
                DOCUMENTATION_DIRECTORY / "guides" / "machine-administration" / "data-directories.md"
            ).read_text(encoding="utf-8")
        )
        secrets_fields, _ = parse_frontmatter(
            (
                DOCUMENTATION_DIRECTORY / "guides" / "machine-administration" / "secrets.md"
            ).read_text(encoding="utf-8")
        )
        assert int(secrets_fields["order"]) > int(data_directories_fields["order"])


class TestSecretsPageContent:
    def test_it_names_every_secret_file(self) -> None:
        body = _secrets_page_body()
        for name in SECRET_NAMES:
            assert name in body, f"{name} is not mentioned in guides/machine-administration/secrets.md"

    def test_it_names_the_four_environment_variables(self) -> None:
        body = _secrets_page_body()
        for environment_variable in (
            "SESSION_SECRET_FILE",
            "CONFIG_ENCRYPTION_KEY_FILE",
            "OBJECT_STORAGE_ACCESS_KEY_FILE",
            "OBJECT_STORAGE_SECRET_KEY_FILE",
        ):
            assert environment_variable in body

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

    def test_s3_compatible_appears_only_in_the_bring_your_own_sentence(self) -> None:
        body = _secrets_page_body()
        assert body.count("S3-compatible") == 1

    def test_every_bucket_mention_is_anchored_to_the_setting_name(self) -> None:
        """"bucket" alone provokes "which bucket, whose?" -- it must always sit next to
        the setting name that actually names it."""
        body = _secrets_page_body()
        bucket_lines = [line for line in body.splitlines() if "bucket" in line.lower()]
        assert bucket_lines, "expected at least one line naming the object storage bucket"
        for line in bucket_lines:
            assert "OBJECT_STORAGE_BUCKET" in line, line


class TestReadmeDescribesTheSecretsMechanism:
    def test_it_does_not_claim_init_generates_keys(self) -> None:
        readme = (CONTROL_DIRECTORY / "README.md").read_text(encoding="utf-8")
        assert "generates missing keys" not in readme

    def test_it_points_developers_at_the_helper_script(self) -> None:
        readme = (CONTROL_DIRECTORY / "README.md").read_text(encoding="utf-8")
        assert "create-dev-secrets.sh" in readme

    def test_it_names_the_compose_service_rather_than_the_bare_word_backend(self) -> None:
        """"the backend" unqualified reads as the control plane itself; the mount is a
        property of one compose service, and the service name says so precisely."""
        readme = (CONTROL_DIRECTORY / "README.md").read_text(encoding="utf-8")
        assert "`backend` compose service" in readme
