"""This machine's addresses, as a test provides them.

The control plane reads them from the file the machine-address-detector service writes
(``control_plane.machine_addresses``, the path in ``MACHINE_ADDRESSES_FILE``). A test
writes that file itself through ``MachineAddressesFile`` (the ``machine_addresses_file``
fixture in ``conftest.py`` points every test at its own), or hands the edge certificate
writer a fixed list through ``fixed_machine_addresses``.
"""

import json
from collections.abc import Awaitable, Callable
from pathlib import Path


class MachineAddressesFile:
    """The machine-address-detector service's file, written by a test.

    ``write`` replaces the content the way the detector does at each pass, so a test
    can change this machine's addresses between two reads; ``remove`` stands in for a
    detector that has not run yet; ``write_raw`` writes content the detector never
    writes.
    """

    def __init__(self, path: Path) -> None:
        self.path = path

    def write(
        self,
        lan_address: str | None,
        machine_addresses: list[str],
        api_http_port: int | None = None,
    ) -> None:
        # The detector leaves the port out while plain HTTP is off.
        port = {"api_http_port": api_http_port} if api_http_port is not None else {}
        self.write_raw(
            json.dumps(
                {"lan_address": lan_address, "machine_addresses": machine_addresses, **port}
            )
        )

    def write_raw(self, content: str | bytes) -> None:
        if isinstance(content, bytes):
            self.path.write_bytes(content)
        else:
            self.path.write_text(content, encoding="utf-8")

    def remove(self) -> None:
        self.path.unlink(missing_ok=True)


def fixed_machine_addresses(addresses: list[str]) -> Callable[[], Awaitable[list[str]]]:
    """The edge certificate writer's address reader for a machine whose addresses never
    change."""

    async def read() -> list[str]:
        return list(addresses)

    return read


def this_machine_row(
    *,
    lan_address_detected: str | None = None,
    hostname: str = "cp-test-machine",
) -> "ControlPlaneNodeRow":
    """This control-plane machine's row, as it is after it registered with no address in
    its config file: the LAN address it reported. A test gives this machine an address of
    its config file through ``settings`` (``node_connect_address``, ``api_address``,
    ``admin_address``), where the control plane reads it."""
    from datetime import UTC, datetime

    from control_plane.config import settings
    from control_plane.models import ControlPlaneNodeRow

    now = datetime.now(UTC)
    return ControlPlaneNodeRow(
        control_plane_node_id=settings.control_plane_node_id,
        hostname=hostname,
        first_registered_at=now,
        last_registered_at=now,
        control_plane_address_mode="automatic",
        lan_address_detected=lan_address_detected,
        lan_address_detection_unavailable_reason=None,
        lan_address_reported_at=now,
    )
