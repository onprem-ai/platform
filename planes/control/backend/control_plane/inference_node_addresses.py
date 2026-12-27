"""Where an inference node sits on the network, as the control plane can learn it.

Two facts, each observed rather than guessed:

- The observed LAN address: the management stream's source address when the
  control plane admits the stream. The control plane's edge proxy terminates the
  node's connection and forwards each call with the address the connection came
  from in the ``x-forwarded-for`` metadata (behind a shared router, the original
  client address the router passed on); the gRPC peer is the edge itself and is
  never read. Recorded on the session row, so it is exactly as current as the
  connection it came from.
- The observed public address: the node asks the license server which source
  address it saw, and reports the answer in its snapshot. The control plane only
  stores what the node reported.

Both are diagnostic. Nothing connects to either address: inference nodes dial
out, and API clients connect to the control plane.
"""

import ipaddress
import logging
from datetime import datetime

from pydantic import BaseModel, ConfigDict

from control_plane.protobuf_storage import timestamp_to_datetime
from onprem_ai.platform.v1 import inference_management_pb2 as pb

logger = logging.getLogger(__name__)


class ObservedPublicAddress(BaseModel):
    """One observed public address with the time the node received it."""

    model_config = ConfigDict(extra="forbid", strict=True)

    address: str
    observed_at: datetime


#: The gRPC metadata key the edge proxy sets to the address the node's connection came
#: from. The edge always overwrites it; contract vocabulary between the edge and the
#: services behind it.
FORWARDED_FOR_METADATA_KEY = "x-forwarded-for"


def observed_lan_address_from_forwarded_for(forwarded_for: str | None) -> str | None:
    """The IP address the edge proxy forwarded for a call, or None when it names none.

    ``forwarded_for`` is the first ``x-forwarded-for`` value of the call. Its first
    comma-separated entry is the client's address; the edge writes a plain IP address
    (``192.168.0.147`` or ``fe80::1``), and a bracketed IPv6 address or an IPv4-mapped
    IPv6 address is answered as the address the operator knows. Absent or unparsable
    is None, with a warning for unparsable: the column holds a real address or nothing.
    """
    if forwarded_for is None or not forwarded_for.strip():
        logger.warning(
            "The management stream carries no forwarded client address; no LAN address recorded"
        )
        return None
    host = forwarded_for.split(",", 1)[0].strip().removeprefix("[").removesuffix("]")
    # A zone index (fe80::1%eth0) names an interface of the machine that saw the
    # connection, not the node; the address is what identifies the machine.
    host = host.partition("%")[0]
    try:
        address = ipaddress.ip_address(host)
    except ValueError as error:
        logger.warning(
            "The management stream's forwarded client address %r is not an IP address "
            "(%s); no LAN address recorded",
            forwarded_for,
            error,
        )
        return None
    if isinstance(address, ipaddress.IPv6Address) and address.ipv4_mapped is not None:
        return str(address.ipv4_mapped)
    return str(address)


def observed_public_address_from_protobuf(
    snapshot: pb.NodeSnapshot,
) -> ObservedPublicAddress | None:
    """The snapshot's observed public address, validated, or None.

    Absent when the node has had no answer since it started; the caller then
    keeps the stored value, whose observation time already says how old it is.
    A value that is not an IP address or carries no usable observation time is
    refused with a warning naming the node rather than stored, because the
    column's meaning is "an address the license server saw".
    """
    if not snapshot.HasField("observed_public_address"):
        return None
    reported = snapshot.observed_public_address
    inference_node_id = snapshot.inference_node_id
    try:
        address = ipaddress.ip_address(reported.address.strip())
    except ValueError as error:
        logger.warning(
            "Inference node %s reported an observed public address that is not an IP "
            "address (%s); the previous value is kept",
            inference_node_id,
            error,
        )
        return None
    observed_at = timestamp_to_datetime(reported.observed_at)
    if observed_at is None:
        logger.warning(
            "Inference node %s reported the observed public address %s without a usable "
            "observation time; the previous value is kept",
            inference_node_id,
            address,
        )
        return None
    return ObservedPublicAddress(address=str(address), observed_at=observed_at)
