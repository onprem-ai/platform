"""An OpenID Connect identity provider in this process, for the single sign-on tests.

Serves discovery, the signing keys, and the token endpoint through an
``httpx2.MockTransport``, and signs real RS256 ID tokens: the control plane's sign-in
runs through Authlib exactly as it does against a real identity provider, with only
the network replaced. The test drives the browser side itself: it follows the
control plane's redirect to ``authorize``, reads the ``state``, ``nonce`` and PKCE
challenge from it, and calls the callback with a code this provider issued.

Every value it issues is unmistakably a test value (``___probe___``), and every
behavior a test needs to break is a switch on the instance: a wrong issuer, an expired
token, a foreign signing key, an unreachable discovery document, a refused client.
"""

import base64
import hashlib
import json
import secrets
import time
from typing import Any
from urllib.parse import parse_qs, urlsplit

import httpx2
from joserfc import jwt
from joserfc.jwk import RSAKey

ISSUER = "https://___probe___-idp.invalid/realms/probe"
CLIENT_ID = "___probe___-client"
CLIENT_SECRET = "___probe___-client-secret"


class Person:
    """One account at the identity provider."""

    def __init__(
        self,
        subject: str,
        *,
        preferred_username: str | None,
        email: str | None,
        groups: list[str],
    ) -> None:
        self.subject = subject
        self.preferred_username = preferred_username
        self.email = email
        self.groups = groups


class FakeIdentityProvider:
    def __init__(self, issuer: str = ISSUER) -> None:
        self.issuer = issuer
        self.signing_key = RSAKey.generate_key(
            2048, parameters={"kid": "___probe___-key-1", "use": "sig", "alg": "RS256"}
        )
        # A key the provider does not publish, for forged tokens.
        self.foreign_key = RSAKey.generate_key(
            2048, parameters={"kid": "___probe___-key-1", "use": "sig", "alg": "RS256"}
        )
        self._codes: dict[str, dict[str, Any]] = {}
        # Switches a test flips to make the provider misbehave.
        self.stated_issuer: str | None = None
        self.token_issuer: str | None = None
        self.token_audience: str | None = None
        self.token_lifetime_seconds = 300
        self.sign_with_foreign_key = False
        self.discovery_unreachable = False
        self.refuse_client = False
        self.omit_nonce = False
        #: The sign-out address the discovery document names; None names none (Dex).
        self.end_session_endpoint: str | None = None
        #: The scopes the discovery document lists; None lists none (the list is only
        #: recommended by OpenID Connect Discovery).
        self.scopes_supported: list[str] | None = None
        #: The scope of every authorization request, in order.
        self.requested_scopes: list[str] = []
        self.requests: list[httpx2.Request] = []

    @property
    def transport(self) -> httpx2.MockTransport:
        return httpx2.MockTransport(self._handle)

    @property
    def _base(self) -> str:
        return self.issuer.rstrip("/")

    def discovery_document(self) -> dict[str, Any]:
        return {
            "issuer": self.stated_issuer or self.issuer,
            "authorization_endpoint": f"{self._base}/authorize",
            "token_endpoint": f"{self._base}/token",
            "jwks_uri": f"{self._base}/keys",
            "response_types_supported": ["code"],
            "subject_types_supported": ["public"],
            "id_token_signing_alg_values_supported": ["RS256"],
            **(
                {"end_session_endpoint": self.end_session_endpoint}
                if self.end_session_endpoint is not None
                else {}
            ),
            **(
                {"scopes_supported": self.scopes_supported}
                if self.scopes_supported is not None
                else {}
            ),
        }

    def authorize(self, authorize_url: str, person: Person) -> str:
        """What the person's browser does at the identity provider: sign in, and come
        back with a code. Returns the callback query string."""
        query = parse_qs(urlsplit(authorize_url).query)
        assert query["client_id"] == [CLIENT_ID]
        assert query["response_type"] == ["code"]
        assert query["code_challenge_method"] == ["S256"]
        assert "openid" in query["scope"][0].split()
        self.requested_scopes.append(query["scope"][0])
        code = f"___probe___-code-{secrets.token_urlsafe(8)}"
        self._codes[code] = {
            "person": person,
            "nonce": query["nonce"][0],
            "code_challenge": query["code_challenge"][0],
            "redirect_uri": query["redirect_uri"][0],
        }
        return f"code={code}&state={query['state'][0]}"

    def _id_token(self, person: Person, nonce: str) -> str:
        now = int(time.time())
        claims: dict[str, Any] = {
            "iss": self.token_issuer or self.issuer,
            "sub": person.subject,
            "aud": self.token_audience or CLIENT_ID,
            "iat": now,
            "exp": now + self.token_lifetime_seconds,
            "groups": person.groups,
        }
        if not self.omit_nonce:
            claims["nonce"] = nonce
        if person.preferred_username is not None:
            claims["preferred_username"] = person.preferred_username
        if person.email is not None:
            claims["email"] = person.email
        key = self.foreign_key if self.sign_with_foreign_key else self.signing_key
        return jwt.encode({"alg": "RS256", "kid": "___probe___-key-1"}, claims, key)

    def _handle(self, request: httpx2.Request) -> httpx2.Response:
        self.requests.append(request)
        path = request.url.path
        base_path = urlsplit(self._base).path
        if path == f"{base_path}/.well-known/openid-configuration":
            if self.discovery_unreachable:
                raise httpx2.ConnectError("___probe___ connection refused", request=request)
            return httpx2.Response(200, json=self.discovery_document())
        if path == f"{base_path}/keys":
            return httpx2.Response(
                200, json={"keys": [self.signing_key.as_dict(private=False)]}
            )
        if path == f"{base_path}/token":
            return self._token(request)
        return httpx2.Response(404, json={"error": "not_found"})

    def _token(self, request: httpx2.Request) -> httpx2.Response:
        authorization = request.headers.get("authorization", "")
        expected = "Basic " + base64.b64encode(
            f"{CLIENT_ID}:{CLIENT_SECRET}".encode()
        ).decode()
        if self.refuse_client or authorization != expected:
            return httpx2.Response(
                401,
                json={"error": "invalid_client", "error_description": "client authentication failed"},
            )
        form = parse_qs(request.content.decode())
        code = form.get("code", [""])[0]
        issued = self._codes.pop(code, None)
        if issued is None:
            return httpx2.Response(
                400, json={"error": "invalid_grant", "error_description": "unknown code"}
            )
        verifier = form.get("code_verifier", [""])[0]
        challenge = (
            base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest())
            .rstrip(b"=")
            .decode()
        )
        if challenge != issued["code_challenge"]:
            return httpx2.Response(
                400, json={"error": "invalid_grant", "error_description": "PKCE verification failed"}
            )
        if form.get("redirect_uri", [""])[0] != issued["redirect_uri"]:
            return httpx2.Response(
                400, json={"error": "invalid_grant", "error_description": "redirect_uri mismatch"}
            )
        body = {
            "access_token": f"___probe___-access-{secrets.token_urlsafe(8)}",
            "token_type": "Bearer",
            "expires_in": 300,
            "id_token": self._id_token(issued["person"], issued["nonce"]),
        }
        return httpx2.Response(
            200, content=json.dumps(body), headers={"content-type": "application/json"}
        )
