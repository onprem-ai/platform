"""The checks of the tasks in access.yaml."""

import datetime as dt

from checks import Asked, Platform, says


def sign_in_with_keycloak(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            says("the redirect URI", "https://192.0.2.10:3443/api/auth/oidc/callback"),
            says("the issuer", "https://192.0.2.30:8443/realms/company"),
            says("Keycloak sends the groups", "mapper"),
            says("without their path", "full group path", "full path"),
            says("a group per role", "viewer"),
        ]
    )
