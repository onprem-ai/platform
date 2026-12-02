"""A deploy profile's logo: which files can be shown, and the URL the browser loads."""


import pytest

from control_plane.deploy_profile_logos import (
    MAX_LOGO_BYTES,
    deploy_profile_logo_url,
    logo_media_type,
    logo_problem,
    shown_logo_path,
)
from tests.control_plane.catalog_test_support import DEPLOY_PROFILE_FIXTURES

CATALOG_DIRECTORY = DEPLOY_PROFILE_FIXTURES


@pytest.mark.parametrize(
    ("content", "media_type"),
    [
        (b'<svg xmlns="http://www.w3.org/2000/svg"/>', "image/svg+xml"),
        (b'\xef\xbb\xbf<?xml version="1.0"?>\n<!-- a comment -->\n<svg/>', "image/svg+xml"),
        (b"\x89PNG\r\n\x1a\n___probe___", "image/png"),
        (b"RIFF\x00\x00\x00\x00WEBPVP8 ", "image/webp"),
        (b"<html><svg/></html>", None),
        (b'<?xml version="1.0"?><html/>', None),
        (b"GIF89a", None),
        (b"", None),
    ],
)
def test_the_type_is_read_from_the_bytes(content: bytes, media_type: str | None) -> None:
    assert logo_media_type(content) == media_type


def test_every_shipped_logo_is_an_svg_the_control_plane_serves() -> None:
    logos = sorted(CATALOG_DIRECTORY.rglob("assets/logo.svg"))
    assert logos
    for logo in logos:
        assert logo_problem("assets/logo.svg", logo.read_bytes()) is None, logo


def test_a_logo_at_the_limit_is_shown_and_one_byte_more_is_not() -> None:
    at_limit = b"<svg>" + b" " * (MAX_LOGO_BYTES - len(b"<svg>"))
    assert logo_problem("assets/logo.svg", at_limit) is None
    assert "more than the" in (logo_problem("assets/logo.svg", at_limit + b" ") or "")


def test_the_listing_records_a_logo_only_when_its_file_can_be_shown() -> None:
    files = {"assets/logo.svg": b"<svg/>", "assets/chart.txt": b"not an image"}
    assert shown_logo_path("assets/logo.svg", files) == "assets/logo.svg"
    assert shown_logo_path("assets/chart.txt", files) is None
    assert shown_logo_path("assets/missing.svg", files) is None
    assert shown_logo_path(None, files) is None


def test_the_url_names_the_revision_so_a_new_revision_is_a_new_url() -> None:
    url = deploy_profile_logo_url("catalog a", "rtx6k/model", "0123abcd", "assets/logo.svg")
    assert url == (
        "/api/v1/model-catalog/deploy-profiles/read-logo?model_catalog_id=catalog+a"
        "&deploy_profile_path=rtx6k%2Fmodel&model_catalog_revision_id=0123abcd"
    )
    assert deploy_profile_logo_url("catalog", "profile", "0123abcd", None) is None
    assert deploy_profile_logo_url("catalog", "profile", None, "assets/logo.svg") is None
