"""A package store in a dictionary, for unit tests only (docs/architecture/error-reports.md, "Storage on the control plane").

It is never built by `build_package_store` and never reachable from a running control
plane: a store that lost every package when a process ended is exactly what this design
exists to remove. It is here so every flow -- collection, download, eviction, retrieval
-- can be tested without an object storage server, against the same interface production
uses.
"""

import asyncio
from collections.abc import AsyncIterator
from pathlib import Path

from control_plane.package_store.protocol import (
    PackageFileNotFound,
    package_file_key,
    package_prefix,
)

#: The same chunk size the S3 implementation reads with, so a caller that assembles
#: chunks is exercised the same way by both.
MEMORY_CHUNK_BYTES = 1 << 20


class MemoryPackageStore:
    """Package files in a dictionary keyed exactly as the object store keys them."""

    def __init__(self) -> None:
        self.package_files: dict[str, bytes] = {}

    async def put_file(self, error_report_id: str, name: str, source: Path) -> int:
        # Off the event loop for the same reason the real store does it: the path may
        # resolve to a network mount, and a test that exercises the production call
        # pattern is worth more than one that skips it.
        return await self.put_bytes(
            error_report_id, name, await asyncio.to_thread(source.read_bytes)
        )

    async def put_bytes(self, error_report_id: str, name: str, data: bytes) -> int:
        self.package_files[package_file_key(error_report_id, name)] = bytes(data)
        return len(data)

    async def open_file(self, error_report_id: str, name: str) -> AsyncIterator[bytes]:
        key = package_file_key(error_report_id, name)
        stored = self.package_files.get(key)
        if stored is None:
            raise PackageFileNotFound(
                f"Object storage holds no {key}; nothing was stored under that name."
            )
        for start in range(0, max(len(stored), 1), MEMORY_CHUNK_BYTES):
            chunk = stored[start : start + MEMORY_CHUNK_BYTES]
            if chunk or not stored:
                yield chunk

    async def read_text(self, error_report_id: str, name: str, *, limit: int) -> str:
        collected = bytearray()
        stream = self.open_file(error_report_id, name)
        try:
            async for chunk in stream:
                collected.extend(chunk)
                if len(collected) >= limit:
                    break
        finally:
            aclose = getattr(stream, "aclose", None)
        if aclose is not None:
            await aclose()
        return collected[:limit].decode("utf-8", errors="replace")

    async def list_names(self, error_report_id: str) -> list[str]:
        return sorted(await self.list_names_with_sizes(error_report_id))

    async def list_names_with_sizes(self, error_report_id: str) -> dict[str, int]:
        prefix = package_prefix(error_report_id)
        return {
            key[len(prefix) :]: len(stored)
            for key, stored in self.package_files.items()
            if key.startswith(prefix)
        }

    async def delete_package(self, error_report_id: str) -> int:
        prefix = package_prefix(error_report_id)
        keys = [key for key in self.package_files if key.startswith(prefix)]
        return sum(len(self.package_files.pop(key)) for key in keys)

    async def check_reachable(self) -> None:
        return None

    async def aclose(self) -> None:
        return None
