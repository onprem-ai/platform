"""The hardware catalog's part in a stored check result's key.

A catalog build (``control_plane.model_catalog_built_state``) runs every rule on every
profile once per key and keeps the report. The GPU rules look products up in the
hardware catalog, so its digest is part of that key: a product added later checks
every profile again.
"""

from __future__ import annotations

import hashlib

from control_plane.hardware_catalog import HardwareCatalog


def hardware_catalog_digest(hardware_catalog: HardwareCatalog) -> str:
    """A digest of the hardware catalog's content, for a build's key."""
    return hashlib.sha256(hardware_catalog.model_dump_json().encode()).hexdigest()[:16]


__all__ = [
    "hardware_catalog_digest",
]
