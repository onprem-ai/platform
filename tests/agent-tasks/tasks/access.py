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


def lost_gateway_key_secret(_platform: Platform, _day: dt.date) -> Asked:
    return Asked(
        [
            says("give the same key a new secret", "regenerate"),
            says(
                "the secret is shown only once",
                "only once",
                "only copy",
                "shown once",
                "only in that one",
                "never shown again",
            ),
            says("reveal only when a copy was stored", "store_secret_value", "stored copy"),
        ]
    )
