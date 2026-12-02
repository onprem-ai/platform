"""Where the bytes of error report packages live (docs/architecture/error-reports.md, "Storage on the control plane").

PostgreSQL holds every record -- the row, its `package_files` index, the sizes and the
states. This package holds the bytes, in S3-compatible object storage, so that any
control-plane backend instance can serve any package and none of them owns one.
"""

from control_plane.package_store.memory import MemoryPackageStore
from control_plane.package_store.protocol import (
    ERROR_REPORTS_OBJECT_STORAGE_PREFIX,
    PackageFileNotFound,
    PackageStore,
    PackageStoreError,
    package_file_key,
    package_prefix,
)
from control_plane.package_store.s3 import S3PackageStore


def build_package_store() -> S3PackageStore:
    """The package store this process talks to, from the environment it was started with.

    Called twice in a deployment and never anywhere else: once by the lifespan of a
    control-plane backend instance, and once by each error report collector, which is a
    separate process and therefore builds its own client rather than inheriting one.
    Reading a credential file that is not there raises here, with the path in the reason,
    which is what fails startup with something an operator can fix.

    `settings` is imported here rather than at module scope so that importing this package
    does not construct `Settings()` -- reading this process's environment is the caller's
    business, and a test that only wants `MemoryPackageStore` should not pay for it.
    """
    from control_plane.config import settings

    return S3PackageStore(
        endpoint_url=settings.object_storage_endpoint_url,
        bucket=settings.object_storage_bucket,
        region=settings.object_storage_region,
        access_key=settings.object_storage_access_key,
        secret_key=settings.object_storage_secret_key,
    )


__all__ = [
    "ERROR_REPORTS_OBJECT_STORAGE_PREFIX",
    "MemoryPackageStore",
    "PackageFileNotFound",
    "PackageStore",
    "PackageStoreError",
    "S3PackageStore",
    "build_package_store",
    "package_file_key",
    "package_prefix",
]
