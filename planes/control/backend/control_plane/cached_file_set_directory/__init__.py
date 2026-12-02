"""Changing where an inference node keeps its cached file sets, from the control plane.

The node owns the change and every rule behind it, in one implementation shared with its
local CLI; this package carries the operator's request to it and translates its answer.
"""

from control_plane.cached_file_set_directory.api import router
from control_plane.cached_file_set_directory.broker import CachedFileSetDirectoryBroker

__all__ = ["CachedFileSetDirectoryBroker", "router"]
