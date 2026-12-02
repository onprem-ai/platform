"""Reading one log of the machine an inference node runs on, on request.

The node reads its own service's log, the kernel log or the out-of-memory daemon's log
from the system journal and redacts it; this package carries the request to it and
translates its answer. ``logs/read`` is the operation that offers it.
"""

from control_plane.host_log_read.broker import HostLogReadBroker

__all__ = ["HostLogReadBroker"]
