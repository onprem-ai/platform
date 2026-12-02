"""The certificate authority model weight signatures are checked against.

The inference node verifies every model weight signature against the OnPrem AI
trusted root its release carries (``opaimodels/trust/onprem-ai-trusted-root.json``
in the lifecycle manager). The control plane carries the same file, byte for byte,
in ``control_plane/trust/`` (a test keeps the two identical), only to tell the
operator what the check trusts: the signing policy dialog names the certificate
authority and how long it is valid. Nothing here verifies a signature.
"""

import base64
import json
from datetime import datetime
from importlib import resources

from cryptography import x509
from cryptography.hazmat.primitives import hashes
from cryptography.x509.oid import NameOID
from pydantic import BaseModel, ConfigDict, Field

#: The trusted root the inference node carries, inside this package.
TRUSTED_ROOT_RESOURCE = "trust/onprem-ai-trusted-root.json"


class ModelSigningCertificateAuthority(BaseModel):
    """One certificate authority a model weight signature may chain to."""

    model_config = ConfigDict(extra="forbid", strict=True)

    common_name: str = Field(description="The certificate authority's common name.")
    organization: str | None = Field(
        description="The certificate authority's organization; null when it names none."
    )
    valid_from: datetime = Field(description="When the certificate authority's certificate starts.")
    valid_until: datetime = Field(description="When the certificate authority's certificate expires.")
    sha256_fingerprint: str = Field(
        description="The SHA-256 fingerprint of its certificate, colon-separated hex."
    )


class ModelSigningTrust(BaseModel):
    """What model weight signatures are checked against on every inference node."""

    model_config = ConfigDict(extra="forbid", strict=True)

    certificate_authorities: list[ModelSigningCertificateAuthority] = Field(
        description=(
            "The certificate authorities a signing certificate must chain to. They are "
            "built into the inference node's release; a new release brings a change."
        )
    )


def _attribute(name: x509.Name, oid: x509.ObjectIdentifier) -> str | None:
    values = name.get_attributes_for_oid(oid)
    return str(values[0].value) if values else None


def model_signing_trust() -> ModelSigningTrust:
    """The certificate authorities of the trusted root this release carries.

    Raises ``ValueError`` with the complete reason when the file does not parse: it
    ships with the release, so that is a defect, never an operator's error.
    """
    try:
        raw = resources.files("control_plane").joinpath(TRUSTED_ROOT_RESOURCE).read_bytes()
        document = json.loads(raw)
        authorities = []
        for authority in document["certificateAuthorities"]:
            leaf_der = base64.b64decode(authority["certChain"]["certificates"][-1]["rawBytes"])
            certificate = x509.load_der_x509_certificate(leaf_der)
            common_name = _attribute(certificate.subject, NameOID.COMMON_NAME)
            if common_name is None:
                raise ValueError("a certificate authority in it has no common name")
            authorities.append(
                ModelSigningCertificateAuthority(
                    common_name=common_name,
                    organization=_attribute(certificate.subject, NameOID.ORGANIZATION_NAME),
                    valid_from=certificate.not_valid_before_utc,
                    valid_until=certificate.not_valid_after_utc,
                    sha256_fingerprint=certificate.fingerprint(hashes.SHA256()).hex(":").upper(),
                )
            )
    except (OSError, KeyError, IndexError, TypeError, ValueError) as error:
        raise ValueError(
            f"The model signing trusted root this release carries ({TRUSTED_ROOT_RESOURCE}) "
            f"does not parse ({type(error).__name__}): {error}"
        ) from error
    return ModelSigningTrust(certificate_authorities=authorities)

