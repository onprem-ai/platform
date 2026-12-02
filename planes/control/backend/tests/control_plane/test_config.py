"""The control plane's settings as it reads them from its environment."""

import pytest


def test_the_retired_default_download_address_reads_as_the_current_one(monkeypatch: pytest.MonkeyPatch) -> None:
    """A deployment whose environment still names the default before 5.0 downloads its
    releases from the current default, the same files; a mirror stays as given."""
    from control_plane.config import DEFAULT_DISTRIBUTION_BASE_URL, Settings

    for stored, expected in (
        ("https://license.api.onprem.ai", DEFAULT_DISTRIBUTION_BASE_URL),
        ("https://license.api.onprem.ai/", DEFAULT_DISTRIBUTION_BASE_URL),
        ("https://mirror.example.internal", "https://mirror.example.internal"),
    ):
        monkeypatch.setenv("DISTRIBUTION_BASE_URL", stored)
        assert Settings().distribution_base_url == expected
