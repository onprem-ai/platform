"""A certificate authority of the operator's own, for the uploaded and provisioned
certificate tests: a root, an intermediate, and server certificates from it, every
name under reserved documentation ranges and domains."""

import ipaddress
from datetime import UTC, datetime, timedelta

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, rsa
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID


def _name(common_name: str) -> x509.Name:
    return x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, common_name)])


def _pem(certificate: x509.Certificate) -> str:
    return certificate.public_bytes(serialization.Encoding.PEM).decode("ascii")


def key_pem(key: ec.EllipticCurvePrivateKey | rsa.RSAPrivateKey) -> str:
    return key.private_bytes(
        serialization.Encoding.PEM,
        serialization.PrivateFormat.PKCS8,
        serialization.NoEncryption(),
    ).decode("ascii")


class OperatorCertificateAuthority:
    """``___probe___ operator root`` signing ``___probe___ operator intermediate``."""

    def __init__(self) -> None:
        now = datetime.now(UTC)
        self.root_key = ec.generate_private_key(ec.SECP256R1())
        self.root = self._authority(
            "___probe___ operator root", self.root_key, self.root_key, None, now
        )
        self.intermediate_key = ec.generate_private_key(ec.SECP256R1())
        self.intermediate = self._authority(
            "___probe___ operator intermediate",
            self.intermediate_key,
            self.root_key,
            self.root,
            now,
        )

    @staticmethod
    def _authority(common_name, key, signing_key, issuer, now) -> x509.Certificate:
        return (
            x509.CertificateBuilder()
            .subject_name(_name(common_name))
            .issuer_name(issuer.subject if issuer is not None else _name(common_name))
            .public_key(key.public_key())
            .serial_number(x509.random_serial_number())
            .not_valid_before(now - timedelta(days=1))
            .not_valid_after(now + timedelta(days=3650))
            .add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True)
            .sign(signing_key, hashes.SHA256())
        )

    @property
    def root_pem(self) -> str:
        return _pem(self.root)

    def server_certificate(
        self,
        names: list[str],
        *,
        valid_for: timedelta = timedelta(days=200),
        key: ec.EllipticCurvePrivateKey | rsa.RSAPrivateKey | None = None,
        server_auth: bool = True,
    ) -> tuple[str, str, str]:
        """(the leaf alone, the full chain leaf + intermediate + root, the key)."""
        key = key or ec.generate_private_key(ec.SECP256R1())
        now = datetime.now(UTC)
        general_names: list[x509.GeneralName] = []
        for name in names:
            try:
                general_names.append(x509.IPAddress(ipaddress.ip_address(name)))
            except ValueError:
                general_names.append(x509.DNSName(name))
        usages = [ExtendedKeyUsageOID.SERVER_AUTH if server_auth else ExtendedKeyUsageOID.CLIENT_AUTH]
        leaf = (
            x509.CertificateBuilder()
            .subject_name(_name(names[0] if names else "___probe___"))
            .issuer_name(self.intermediate.subject)
            .public_key(key.public_key())
            .serial_number(x509.random_serial_number())
            .not_valid_before(now - timedelta(hours=1))
            .not_valid_after(now + valid_for)
            .add_extension(x509.BasicConstraints(ca=False, path_length=None), critical=True)
            .add_extension(x509.ExtendedKeyUsage(usages), critical=False)
            .add_extension(x509.SubjectAlternativeName(general_names), critical=False)
            .sign(self.intermediate_key, hashes.SHA256())
        )
        leaf_pem = _pem(leaf)
        return leaf_pem, leaf_pem + _pem(self.intermediate) + _pem(self.root), key_pem(key)

    def intermediate_pem(self) -> str:
        return _pem(self.intermediate)
