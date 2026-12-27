"""This machine's addresses, as the machine-address-detector service last detected them.

A process in a container on a bridge network cannot see the network interfaces of the
machine it runs on, and the control plane never guesses its own address from a request
(a browser may open the admin UI under any public name). So one small compose service,
``machine-address-detector`` (planes/control/ctl/cmd/machine-address-detector), runs
with the machine's own network, detects the addresses at start and then periodically,
and writes them to one file in the ``machine-addresses`` volume. The control-plane
backend instances and the edge certificate writer on the same machine mount that volume
read-only and read the file here (``MACHINE_ADDRESSES_FILE``).

The file is machine-local by nature: each control-plane machine runs its own detector,
and its file names its own addresses. Nothing here is stored in PostgreSQL; the file is
read at every use, so a changed address is seen at the detector's next pass.

The content::

    {"lan_address": "192.168.0.245", "machine_addresses": ["192.168.0.245", "10.20.0.5", "cp-1"]}

``lan_address`` is the machine's physical network address (the source address of its
default route, never a container bridge address), null when the machine has none.
``machine_addresses`` is every address the edge certificates name: the LAN address
first, then the machine's other interface addresses, and the hostname. Container bridge
addresses are never among them: they come and go with every container network, and a
change would replace the certificates.

``api_http_port`` is the API's plain HTTP port, and is in the file only while that port is
open (API_TLS_MODE=allow-http in the machine's config file). It comes this way because a
setting in this process's environment would restart it at every change, and an inference
node loses its connection for a moment at each restart.
"""

import asyncio
import json
import os
from pathlib import Path

from pydantic import BaseModel, ConfigDict, Field, ValidationError

#: Where the detector's file is mounted unless ``MACHINE_ADDRESSES_FILE`` names another
#: path: the same path in development and production.
DEFAULT_MACHINE_ADDRESSES_FILE = "/var/lib/onprem-ai/machine-addresses/machine-addresses.json"

#: The file is a few hundred bytes; anything far larger is not the detector's.
_MAXIMUM_FILE_BYTES = 64 * 1024


class MachineAddresses(BaseModel):
    """The detector's file, validated."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    lan_address: str | None
    machine_addresses: list[str] = Field(max_length=256)
    api_http_port: int | None = Field(default=None, ge=1, le=65535)


class MachineAddressesUnavailable(Exception):
    """The detector's file could not be read; the message says why and what to do."""


def machine_addresses_file() -> Path:
    return Path(os.environ.get("MACHINE_ADDRESSES_FILE") or DEFAULT_MACHINE_ADDRESSES_FILE)


def _read(path: Path) -> MachineAddresses:
    try:
        with path.open("rb") as handle:
            content = handle.read(_MAXIMUM_FILE_BYTES + 1)
    except FileNotFoundError as exc:
        raise MachineAddressesUnavailable(
            "This machine's network address has not been detected yet: the file "
            f"{path} does not exist. The machine-address-detector service writes it when "
            "it starts; check that this service runs (docker compose ps)."
        ) from exc
    except OSError as exc:
        raise MachineAddressesUnavailable(
            f"This machine's network address could not be read from {path} "
            f"({type(exc).__name__}): {exc}"
        ) from exc
    if len(content) > _MAXIMUM_FILE_BYTES:
        raise MachineAddressesUnavailable(
            f"{path} is larger than {_MAXIMUM_FILE_BYTES} bytes, so it is not the file the "
            "machine-address-detector service writes."
        )
    try:
        return MachineAddresses.model_validate(json.loads(content))
    except (ValueError, ValidationError) as exc:
        raise MachineAddressesUnavailable(
            f"{path} does not hold the machine addresses the machine-address-detector "
            f"service writes ({type(exc).__name__}): {exc}"
        ) from exc


async def read_machine_addresses() -> MachineAddresses:
    """The detector's latest answer, or ``MachineAddressesUnavailable`` with the reason.

    Offloaded: the file is on a Docker volume, real disk I/O."""
    return await asyncio.to_thread(_read, machine_addresses_file())
