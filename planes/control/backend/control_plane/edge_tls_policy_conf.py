"""The nginx directives for one port's lowest TLS version.

Standard library only, so the edge proxy's gate (``planes/control/frontend/edge/
test-edge.sh``) renders exactly the text the certificate writer writes, with the
machine's ``python3`` and no backend environment. The policy around it (which value
applies, where it is stored) is ``control_plane.edge_tls_policy``.
"""

from typing import Literal

MinimumTlsVersion = Literal["1.2", "1.3"]

#: TLS 1.2 suites when TLS 1.2 is allowed: forward secrecy (ECDHE) and AEAD only, the
#: ECDSA ones first because the edge's own certificates are ECDSA P-256, the RSA ones for
#: an uploaded RSA certificate. Mozilla's intermediate profile without its DHE suites.
#: TLS 1.3 suites are OpenSSL's fixed set and are not affected by this list.
TLS_1_2_CIPHERS = ":".join(
    (
        "ECDHE-ECDSA-AES128-GCM-SHA256",
        "ECDHE-ECDSA-AES256-GCM-SHA384",
        "ECDHE-ECDSA-CHACHA20-POLY1305",
        "ECDHE-RSA-AES128-GCM-SHA256",
        "ECDHE-RSA-AES256-GCM-SHA384",
        "ECDHE-RSA-CHACHA20-POLY1305",
    )
)


def edge_tls_policy_conf(minimum_tls_version: MinimumTlsVersion) -> str:
    """The content of one port's ``edge-tls-policy-*.conf``, included in that port's
    nginx server block."""
    if minimum_tls_version == "1.3":
        return "# Rendered by the certificate writer: TLS 1.3 only.\nssl_protocols TLSv1.3;\n"
    return (
        "# Rendered by the certificate writer: TLS 1.2 and 1.3; TLS 1.2 with\n"
        "# forward-secret AEAD suites only.\n"
        "ssl_protocols TLSv1.2 TLSv1.3;\n"
        f"ssl_ciphers {TLS_1_2_CIPHERS};\n"
        "ssl_prefer_server_ciphers off;\n"
    )
