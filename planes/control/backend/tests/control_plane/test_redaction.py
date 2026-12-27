"""One redactor for this plane (docs/architecture/error-reports.md, "Redaction and access").

Secrets never reach a row, a package file, a log line or an operator's screen; everything
that is not a secret survives in full, because a redacted error that no longer says what
failed is the failure mode CLAUDE.md forbids.
"""

import pytest

from control_plane.license_keys import _sanitized_exception_detail
from control_plane.model_storage import sanitize_error_detail
from control_plane.redaction import (
    REDACTED,
    is_secret_key,
    redact_headers,
    redact_mapping,
    redact_text,
)

LICENSE_KEY = "ONPRM-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE"
BEARER = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.7Hs2Qk1vQF9nQ5nJ0d3zk8k1a2b3c4d5e6f7g8h9i0"
SIGNED_URL = (
    "https://storage.example/bucket/llama/model.safetensors"
    "?X-Amz-Credential=AKIAIOSFODNN7EXAMPLE&X-Amz-Signature=8fd4a1c0deadbeef&partNumber=3"
)
PRIVATE_KEY = (
    "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw\n-----END PRIVATE KEY-----"
)


def test_bearer_tokens_license_keys_and_pem_blocks_are_replaced() -> None:
    redacted = redact_text(
        f"Authorization: Bearer {BEARER} rejected for license {LICENSE_KEY}\n{PRIVATE_KEY}\n"
        "connecting to inference node gpu-1 timed out after 30s"
    )
    assert BEARER not in redacted
    assert LICENSE_KEY not in redacted
    assert "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcw" not in redacted
    # Everything that is not a secret survives, including the actionable sentence.
    assert "connecting to inference node gpu-1 timed out after 30s" in redacted
    assert "rejected for license" in redacted


def test_signed_url_parameters_are_replaced_and_the_rest_of_the_url_survives() -> None:
    redacted = redact_text(f"GET {SIGNED_URL} returned 403")
    assert "8fd4a1c0deadbeef" not in redacted
    assert "AKIAIOSFODNN7EXAMPLE" not in redacted
    assert "storage.example/bucket/llama/model.safetensors" in redacted
    assert "partNumber=3" in redacted
    assert "returned 403" in redacted


def test_a_secret_after_a_key_like_word_is_replaced() -> None:
    redacted = redact_text("api_key=Ab3dEf6hIj9kLm2nOp5qRs8tUv1wXy4zAb3dEf6h for catalog sync")
    assert "Ab3dEf6hIj9kLm2nOp5qRs8tUv1wXy4zAb3dEf6h" not in redacted
    assert "for catalog sync" in redacted


def test_user_information_in_a_url_is_replaced_and_the_address_survives() -> None:
    """A forward proxy's address carries its sign-in as user information
    (issue #348, decision E3): the whole user:password is replaced -- in the reason a
    failure names, in the stack trace locals of an error report, wherever a URL
    leaves this process -- and the address it signs in to survives."""
    redacted = redact_text(
        "the control plane failed to reach the license server through the proxy at "
        "http://user:secret@10.0.0.9:3128 (ProxyError: 407 Proxy Authentication Required)"
    )
    assert "user:secret" not in redacted
    assert "secret" not in redacted
    assert "http://[REDACTED]@10.0.0.9:3128" in redacted
    assert "407 Proxy Authentication Required" in redacted


def test_mapping_values_under_secret_keys_are_replaced_at_every_depth() -> None:
    redacted = redact_mapping(
        {
            "password": "hunter2",
            "Set-Cookie": "session=abc",
            "inference_node_id": "1b9d-4f2a",
            "nested": [{"API-Key": "k-123"}, {"deploy_profile_path": "rtx6k/model-a"}],
            "detail": f"Bearer {BEARER}",
        }
    )
    assert redacted["password"] == REDACTED
    assert redacted["Set-Cookie"] == REDACTED
    assert redacted["inference_node_id"] == "1b9d-4f2a"
    assert redacted["nested"][0]["API-Key"] == REDACTED
    assert redacted["nested"][1]["deploy_profile_path"] == "rtx6k/model-a"
    # A value that is not under a secret key is still scanned as text.
    assert BEARER not in redacted["detail"]


def test_a_mapping_key_is_matched_by_the_same_whole_word_rule_as_is_secret_key() -> None:
    """One secret-name matcher (CLAUDE.md naming consistency): no second copy of the list."""
    redacted = redact_mapping({"db_credential": "abc", "X-API-KEY": "xyz", "tokenizer": "q"})
    assert redacted["db_credential"] == REDACTED
    assert redacted["X-API-KEY"] == REDACTED
    assert redacted["tokenizer"] == "q"


def test_headers_drop_cookie_and_authorization_and_keep_the_rest() -> None:
    redacted = redact_headers(
        {"Authorization": f"Bearer {BEARER}", "cookie": "s=1", "content-type": "application/json"}
    )
    assert redacted["Authorization"] == REDACTED
    assert redacted["cookie"] == REDACTED
    assert redacted["content-type"] == "application/json"


def test_the_existing_sanitizers_now_run_through_the_redactor() -> None:
    # model_storage keeps its URL rule and its truncation; the bearer and license rules
    # are the shared ones now.
    sanitized = sanitize_error_detail(f"key {LICENSE_KEY} and Bearer {BEARER}")
    assert LICENSE_KEY not in sanitized
    assert BEARER not in sanitized
    assert len(sanitize_error_detail("x" * 5000)) == 1000

    detail = _sanitized_exception_detail(RuntimeError(f"stored {LICENSE_KEY}"), LICENSE_KEY)
    assert detail.startswith("RuntimeError: ")
    assert LICENSE_KEY not in detail
    assert "stored" in detail


def test_an_authorization_header_of_any_scheme_keeps_its_scheme_and_loses_its_credential() -> None:
    """Basic, Digest, Negotiate: the scheme is diagnostic, the credential is the secret."""
    redacted = redact_text(
        "Authorization: Basic dXNlcjpwYXNzd29yZA== was refused while calling the catalog"
    )
    assert "dXNlcjpwYXNzd29yZA==" not in redacted
    assert "Authorization: Basic [REDACTED]" in redacted
    assert "was refused while calling the catalog" in redacted

    # The credential is one token, so the sentence around it survives in full.
    negotiate = redact_text("authorization: Negotiate YIIZdeadbeefcafe was refused by the gateway")
    assert "YIIZdeadbeefcafe" not in negotiate
    assert "Negotiate [REDACTED]" in negotiate
    assert "was refused by the gateway" in negotiate


def test_an_authorization_header_without_a_recognised_scheme_is_left_as_a_sentence() -> None:
    """The word after ``Authorization:`` is not a scheme just because it comes first."""
    sentence = "Authorization: required before this endpoint can be called"
    assert redact_text(sentence) == sentence


def test_an_authorization_header_of_a_single_token_is_fully_redacted() -> None:
    """Nothing after it and no recognised scheme: the whole value is the credential."""
    end_of_string = redact_text("received Authorization: abc123opaque")
    assert "abc123opaque" not in end_of_string
    assert end_of_string == "received Authorization: [REDACTED]"

    end_of_line = redact_text("Authorization: abc123opaque\n")
    assert "abc123opaque" not in end_of_line
    assert end_of_line == "Authorization: [REDACTED]\n"


def test_a_name_that_names_a_secret_is_recognised_by_whole_word() -> None:
    """The matcher a stack trace's locals are filtered by: the name, not the value."""
    assert is_secret_key("password")
    assert is_secret_key("api_key")
    assert is_secret_key("X-API-KEY")
    assert is_secret_key("authorization")
    assert is_secret_key("db_credential")
    assert is_secret_key("license-key")
    assert is_secret_key("access_token")
    # A name that merely contains the letters of one is not a secret.
    assert not is_secret_key("tokenizer")
    assert not is_secret_key("inference_node_id")
    assert not is_secret_key("")


@pytest.mark.parametrize("scheme", ["http", "HTTP", "Https", "socks5"])
def test_a_sign_in_in_a_url_is_redacted_up_to_its_last_at_sign(scheme: str) -> None:
    text = f"could not reach {scheme}://user:p@@ss@word@10.0.0.9:3128 (mail ops@example.test)"
    assert redact_text(text) == (
        f"could not reach {scheme}://[REDACTED]@10.0.0.9:3128 (mail ops@example.test)"
    )
    assert redact_text(f"{scheme}://registry.example.test/@scope/package") == (
        f"{scheme}://registry.example.test/@scope/package"
    )


JOIN_TOKEN = "___probe___SeCrEtJoInToKeN0123456789abcdefghijk"


def test_the_join_token_is_redacted_in_every_spelling_it_is_written_in() -> None:
    for text in (
        f"curl -fsSL https://get.onprem.ai/node | sh -s -- "
        f"--control-plane-addresses 10.0.0.1:8451 "
        f"--control-plane-root-certificate-sha256 ab --join-token {JOIN_TOKEN}",
        f"sudo onprem-ai-node connect --control-plane-addresses 10.0.0.1 "
        f"--control-plane-root-certificate-sha256 ab --join-token {JOIN_TOKEN}",
        f"sudo onprem-ai-node connect --join-token={JOIN_TOKEN}",
        f"JOIN_TOKEN={JOIN_TOKEN}",
        f"join-token: {JOIN_TOKEN}",
        f"CreatedJoinToken(join_token='{JOIN_TOKEN}', ca_sha256='ab')",
        f"{{'join_token': '{JOIN_TOKEN}'}}",
    ):
        redacted = redact_text(text)
        assert JOIN_TOKEN not in redacted, text
        assert REDACTED in redacted, text


def test_join_token_vocabulary_that_is_not_a_secret_survives() -> None:
    for text in (
        "onprem-ai-node connect --join-token-file /tmp/onprem-ai.x/join-token",
        "join-token-used: This join token was already used at 2026-10-01 14:20 UTC",
    ):
        assert redact_text(text) == text


def test_a_name_holding_the_join_token_is_a_secret_name() -> None:
    assert is_secret_key("join_token")
    assert is_secret_key("JOIN_TOKEN")
    assert is_secret_key("join-token")


def test_the_password_commands_fields_are_secrets() -> None:
    """The bodies of set-password and change-own-password: a refused request's report
    keeps the account it named, never a password."""
    redacted = redact_mapping(
        {
            "user_id": "1b9d-4f2a",
            "current_password": "hunter2-current",
            "new_password": "hunter2-new-password",
        }
    )
    assert redacted == {
        "user_id": "1b9d-4f2a",
        "current_password": REDACTED,
        "new_password": REDACTED,
    }


def test_a_hugging_face_access_token_is_replaced_wherever_it_stands() -> None:
    """The token an administrator stores under Configuration → Providers. It can stand
    alone in a message, with no header or assignment in front of it to go by, so it is
    recognised by its own shape; a name that merely starts the same way is kept."""
    access_token = "hf_" + "probe0" * 6
    redacted = redact_text(
        f"Hugging Face refused the token {access_token} for repository org/model: HTTP 403; "
        "hf_hub_download and hf_transfer are not tokens"
    )
    assert access_token not in redacted
    assert "for repository org/model: HTTP 403" in redacted
    assert "hf_hub_download and hf_transfer are not tokens" in redacted
