"""The hardware catalog: which hardware products exist, and the facts a deploy relies on.

An inference node reports what its driver says about a GPU -- its name, exactly, and
its memory -- and nothing more. The catalog is where those facts become a product: a
GPU whose driver name a catalog product lists *is* that product, by exact string
equality. Deploy profiles name the product they are qualified on by its id, and the
catalog states the product's memory, which is what the check of a profile's engine
memory flag against its declared ``memory_bytes_per_device`` needs.

Every entry has the fields common to all hardware (``hardware_product_id``, ``kind``,
``vendor``, ``display_name``), then the fields common to its kind (a GPU's driver
names and memory), then a block named by its vendor with the facts only that vendor
has (``nvidia: {cuda_compute_capabilities: ["12.0"], mig_profiles: [...]}``). A vendor's facts never
become a common field: an NVIDIA CUDA compute capability and an AMD ``gfx`` target are
not the same kind of thing, and a shared field would say they are.

Documents stay documents: the catalog is a directory of YAML files. The control plane
ships one inside its image (the ``BUILT_IN_HARDWARE_CATALOG_DIR`` setting), publishes
it to object storage under ``hardware-catalog/`` and imports it at startup, the way
the default model catalog is seeded. PostgreSQL holds only the index a lookup needs --
one row per product and one per driver name, derived from the files at every import --
never the files' structure. Every file of the directory is one document of the same
format, so the catalog can grow into several files, and later into a catalog with a
source of its own, without a format change.

Every refusal names the file and the entry. A catalog that cannot be imported is a
defect of the image it shipped in: the import logs the complete reason and keeps the
index it had, and every consumer treats a GPU it cannot resolve as an unknown product.
"""

import asyncio
import logging
import posixpath
import re
from datetime import UTC, datetime
from pathlib import Path
from typing import Literal

import yaml
from pydantic import (
    BaseModel,
    ConfigDict,
    Field,
    ValidationError,
    field_validator,
    model_validator,
)
from sqlalchemy import delete, select
from sqlalchemy.ext.asyncio import AsyncSession

from control_plane.atomicity import advisory_transaction_lock
from control_plane.config import settings
from control_plane.database import session_factory
from control_plane.document_object_store import DocumentObjectStore
from control_plane.error_detail import ErrorDetailView
from control_plane.error_reports.seed import record_error_report
from control_plane.log_expectations import log_expected_exception
from control_plane.models import HardwareProductDriverNameRow, HardwareProductRow
from control_plane.tree_digest import tree_digest

logger = logging.getLogger("uvicorn.error")

#: Where the published catalog lives in the document object store.
HARDWARE_CATALOG_OBJECT_STORAGE_PREFIX = "hardware-catalog/"

#: The advisory lock the import holds, so two control-plane backend instances starting
#: together publish and index the catalog one after the other.
_IMPORT_LOCK_KEY = "hardware-catalog-import"

_HARDWARE_PRODUCT_ID = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*$")
_CATALOG_FILE_SUFFIXES = (".yaml", ".yml")


class HardwareCatalogError(Exception):
    """The catalog content cannot be imported; the message names the file and entry."""


#: A CUDA compute capability as the driver prints it (``nvidia-smi --query-gpu=compute_cap``):
#: ``<major>.<minor>``. It names an architecture, not a version: code built for one
#: (``sm_100a``) may not run on a "higher" one, so it is compared for equality only.
_CUDA_COMPUTE_CAPABILITY = re.compile(r"^[0-9]+\.[0-9]+$")


_NVIDIA_MIG_PROFILE_NAME = re.compile(r"^[1-9][0-9]*g\.[1-9][0-9]*gb(?:\+[a-z0-9]+)*$")


class NvidiaMigProfile(BaseModel):
    """One MIG profile an NVIDIA product supports: a slice of one GPU, as NVIDIA names
    and sizes it (``nvidia-smi mig -lgip``)."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    # NVIDIA's name, exactly as the driver lists it: ``<compute slices>g.<memory>gb``,
    # with suffixes such as ``+me`` for variants; deploy profiles name it in
    # ``hardware.gpu.nvidia.mig_profile``.
    name: str
    # The slice's memory as the driver reports it on a GPU in MIG mode, in bytes: what a
    # profile's booking is checked against. The name's ``<memory>gb`` is a label.
    memory_bytes: int = Field(gt=0)
    # How many of the GPU's compute slices one such slice takes (the ``<n>g`` of its
    # name).
    compute_slices: int = Field(gt=0)
    # How many slices of this profile one GPU holds at most, with every slice of the GPU
    # of this profile.
    maximum_per_gpu: int = Field(gt=0)

    @field_validator("name")
    @classmethod
    def _name_is_nvidias(cls, value: str) -> str:
        if _NVIDIA_MIG_PROFILE_NAME.fullmatch(value) is None:
            raise ValueError(
                "must be a MIG profile name as NVIDIA's driver lists it, such as "
                "'1g.24gb' or '1g.18gb+me'"
            )
        return value

    @model_validator(mode="after")
    def _name_matches_its_compute_slices(self) -> "NvidiaMigProfile":
        named = int(self.name.split("g.", 1)[0])
        if named != self.compute_slices:
            raise ValueError(
                f"the name {self.name!r} says {named} compute slice(s), but "
                f"compute_slices is {self.compute_slices}"
            )
        return self


class NvidiaHardwareFacts(BaseModel):
    """The facts only an NVIDIA product has: the ``nvidia`` block of an entry."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    # The CUDA compute capabilities GPUs of this product report, each written as the
    # driver prints it ("12.0"). A compute capability names an architecture, not a
    # version: it is never compared as "this or higher", only as "one of these".
    cuda_compute_capabilities: tuple[str, ...]
    # The MIG profiles the product supports, by NVIDIA's name, each measured on a GPU
    # in MIG mode; empty for a product not measured in MIG mode yet (it may still
    # support MIG). Whether a given GPU of the product can use them (its vBIOS, its
    # display mode) is the inference node's report, not a product fact.
    mig_profiles: tuple[NvidiaMigProfile, ...] = ()

    @field_validator("mig_profiles", "cuda_compute_capabilities", mode="before")
    @classmethod
    def _tuple_from_a_list(cls, value: object) -> object:
        # A YAML file writes a list; the facts keep an immutable tuple.
        return tuple(value) if isinstance(value, list) else value

    @field_validator("cuda_compute_capabilities")
    @classmethod
    def _compute_capabilities_are_the_drivers(cls, value: tuple[str, ...]) -> tuple[str, ...]:
        if not value:
            raise ValueError(
                "must list at least one CUDA compute capability, as the driver prints it "
                '(nvidia-smi --query-gpu=compute_cap), such as "12.0"'
            )
        for capability in value:
            if _CUDA_COMPUTE_CAPABILITY.fullmatch(capability) is None:
                raise ValueError(
                    f"{capability!r} is not a CUDA compute capability as the driver prints "
                    'it: <major>.<minor> in quotes, such as "12.0" (YAML reads an unquoted '
                    "12.10 as the number 12.1)"
                )
        repeated = sorted({capability for capability in value if value.count(capability) > 1})
        if repeated:
            raise ValueError("lists " + ", ".join(repr(c) for c in repeated) + " twice")
        return value

    @field_validator("mig_profiles")
    @classmethod
    def _mig_profile_names_are_distinct(
        cls, value: tuple[NvidiaMigProfile, ...]
    ) -> tuple[NvidiaMigProfile, ...]:
        names = [profile.name for profile in value]
        repeated = sorted({name for name in names if names.count(name) > 1})
        if repeated:
            raise ValueError("lists MIG profiles " + ", ".join(repr(name) for name in repeated) + " twice")
        return value

    def mig_profile(self, name: str) -> NvidiaMigProfile | None:
        return next((profile for profile in self.mig_profiles if profile.name == name), None)


class NvidiaIndexedFacts(BaseModel):
    """An NVIDIA product's facts as the index holds them, what consumers read: its CUDA
    compute capabilities, and the names of the MIG profiles it offers (each profile's
    sizes stay in the catalog file)."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    cuda_compute_capabilities: tuple[str, ...]
    mig_profile_names: tuple[str, ...]


class HardwareProductEntry(BaseModel):
    """One hardware product, as a catalog file declares it.

    The common fields first; then the fields of its ``kind``; then the block named by its
    ``vendor``. Only ``gpu`` is a kind today, and only ``nvidia`` has a vendor block.
    """

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    # Common to every hardware product.
    # The id deploy profiles name (``hardware.gpu.product`` for a GPU): lowercase,
    # digits and single hyphens, unique across every kind.
    hardware_product_id: str
    kind: Literal["gpu"]
    vendor: Literal["nvidia", "amd", "intel", "apple"]
    display_name: str = Field(min_length=1)
    # Common to kind gpu.
    # The names the vendor's driver reports for the product, exactly as it reports them.
    driver_names: list[str] = Field(min_length=1)
    # The memory the driver reports, in bytes: what an engine's fraction applies to.
    memory_bytes: int = Field(gt=0)
    # The vendor block: only the block named by ``vendor`` may be present.
    nvidia: NvidiaHardwareFacts | None = None

    @model_validator(mode="after")
    def _vendor_block_is_the_vendors(self) -> "HardwareProductEntry":
        if self.vendor == "nvidia" and self.nvidia is None:
            raise ValueError(
                "an nvidia product needs its 'nvidia' block with cuda_compute_capabilities, "
                'as the driver prints them, such as ["12.0"]'
            )
        if self.vendor != "nvidia" and self.nvidia is not None:
            raise ValueError(
                f"the 'nvidia' block holds facts only an nvidia product has, but this "
                f"product's vendor is {self.vendor!r}"
            )
        return self

    @field_validator("hardware_product_id")
    @classmethod
    def _hardware_product_id_is_an_id(cls, value: str) -> str:
        if _HARDWARE_PRODUCT_ID.fullmatch(value) is None:
            raise ValueError(
                "must be lowercase letters and digits separated by single hyphens, "
                "for example 'nvidia-rtx-pro-6000-blackwell'"
            )
        return value

    @field_validator("driver_names")
    @classmethod
    def _driver_names_are_distinct(cls, value: list[str]) -> list[str]:
        if any(not name.strip() for name in value):
            raise ValueError("must not contain an empty name")
        repeated = sorted({name for name in value if value.count(name) > 1})
        if repeated:
            raise ValueError("names " + ", ".join(repr(name) for name in repeated) + " twice")
        return value


class HardwareCatalogFile(BaseModel):
    """One file of the catalog directory."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    hardware_products: list[HardwareProductEntry]


class HardwareProduct(BaseModel):
    """One product as consumers read it from the index."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    hardware_product_id: str
    kind: str
    vendor: str
    display_name: str
    driver_names: tuple[str, ...]
    memory_bytes: int
    # Present for an nvidia product only.
    nvidia: NvidiaIndexedFacts | None


class HardwareCatalog(BaseModel):
    """The imported catalog, keyed for the two lookups every consumer makes."""

    model_config = ConfigDict(extra="forbid", strict=True, frozen=True)

    hardware_products_by_id: dict[str, HardwareProduct]
    hardware_product_id_by_driver_name: dict[str, str]

    def product(self, hardware_product_id: str) -> HardwareProduct | None:
        return self.hardware_products_by_id.get(hardware_product_id)

    def resolve(self, driver_name: str | None) -> HardwareProduct | None:
        """The product a GPU is, from the name its driver reports; None when no product
        lists that name, or the node reported none."""
        if driver_name is None:
            return None
        hardware_product_id = self.hardware_product_id_by_driver_name.get(driver_name)
        return None if hardware_product_id is None else self.hardware_products_by_id[hardware_product_id]


def parse_hardware_catalog(files: dict[str, bytes]) -> list[HardwareProduct]:
    """Every product the catalog files declare, validated as one catalog.

    A product id or a driver name declared twice -- in one file or across files -- is
    refused naming both places: a driver name that resolves to two products would make
    a GPU two things.
    """
    catalog_paths = sorted(
        path for path in files if posixpath.basename(path).endswith(_CATALOG_FILE_SUFFIXES)
    )
    if not catalog_paths:
        raise HardwareCatalogError(
            "The hardware catalog holds no .yaml file, so no GPU can be resolved to a "
            "product. It ships inside the control plane image; an image without it is a "
            "build defect."
        )
    products: list[HardwareProduct] = []
    declared_in: dict[str, str] = {}
    driver_name_declared_in: dict[str, str] = {}
    for path in catalog_paths:
        try:
            document = yaml.safe_load(files[path])
        except yaml.YAMLError as error:
            raise HardwareCatalogError(
                f"Hardware catalog file {path} is not valid YAML: {error}"
            ) from error
        try:
            catalog_file = HardwareCatalogFile.model_validate(document)
        except ValidationError as error:
            raise HardwareCatalogError(
                f"Hardware catalog file {path} does not match the catalog format: "
                + "; ".join(
                    f"{'.'.join(str(part) for part in issue['loc'])}: {issue['msg']}"
                    for issue in error.errors()
                )
            ) from error
        for index, entry in enumerate(catalog_file.hardware_products):
            where = f"{path} entry {index + 1} ({entry.hardware_product_id})"
            if entry.hardware_product_id in declared_in:
                raise HardwareCatalogError(
                    f"hardware product {entry.hardware_product_id!r} is declared in "
                    f"{declared_in[entry.hardware_product_id]} and again in {where}; declare "
                    "each product once."
                )
            declared_in[entry.hardware_product_id] = where
            for driver_name in entry.driver_names:
                if driver_name in driver_name_declared_in:
                    raise HardwareCatalogError(
                        f"The driver name {driver_name!r} is listed by "
                        f"{driver_name_declared_in[driver_name]} and again by {where}; a "
                        "driver name resolves to one product only."
                    )
                driver_name_declared_in[driver_name] = where
            products.append(
                HardwareProduct(
                    hardware_product_id=entry.hardware_product_id,
                    kind=entry.kind,
                    vendor=entry.vendor,
                    display_name=entry.display_name,
                    driver_names=tuple(entry.driver_names),
                    memory_bytes=entry.memory_bytes,
                    nvidia=(
                        NvidiaIndexedFacts(
                            cuda_compute_capabilities=entry.nvidia.cuda_compute_capabilities,
                            mig_profile_names=tuple(p.name for p in entry.nvidia.mig_profiles),
                        )
                        if entry.nvidia is not None
                        else None
                    ),
                )
            )
    return products


def hardware_catalog_of(products: list[HardwareProduct]) -> HardwareCatalog:
    return HardwareCatalog(
        hardware_products_by_id={product.hardware_product_id: product for product in products},
        hardware_product_id_by_driver_name={
            driver_name: product.hardware_product_id
            for product in products
            for driver_name in product.driver_names
        },
    )


def _walk_catalog_directory(root: Path) -> dict[str, bytes]:
    """Every file under the catalog directory, as path -> bytes. Runs in a worker
    thread: a real directory on a real mount, so reads can block."""
    if not root.is_dir():
        raise HardwareCatalogError(
            f"The hardware catalog directory {root} (the "
            "BUILT_IN_HARDWARE_CATALOG_DIR setting) does not exist or is not a "
            "directory. It ships inside the control plane image; an image without it is "
            "a build defect."
        )
    return {
        path.relative_to(root).as_posix(): path.read_bytes()
        for path in sorted(root.rglob("*"))
        if path.is_file()
    }


async def read_built_in_hardware_catalog_files() -> dict[str, bytes]:
    """The catalog content that ships inside this control plane image."""
    root = Path(settings.built_in_hardware_catalog_dir)
    try:
        return await asyncio.to_thread(_walk_catalog_directory, root)
    except OSError as error:
        raise HardwareCatalogError(
            f"The control plane could not read its hardware catalog directory {root} "
            f"(the BUILT_IN_HARDWARE_CATALOG_DIR setting): {error}"
        ) from error


async def import_hardware_catalog(
    database_session: AsyncSession,
    object_store: DocumentObjectStore,
    files: dict[str, bytes],
) -> list[HardwareProduct]:
    """Publish the catalog files to object storage and rebuild the index from them.

    Validated before anything is written, so a catalog that cannot be imported leaves
    the published files and the index as they were. The caller commits.
    """
    products = parse_hardware_catalog(files)
    revision_id = await asyncio.to_thread(tree_digest, files)
    await advisory_transaction_lock(database_session, _IMPORT_LOCK_KEY)
    await object_store.delete_prefix(HARDWARE_CATALOG_OBJECT_STORAGE_PREFIX)
    for path in sorted(files):
        await object_store.write_object(
            HARDWARE_CATALOG_OBJECT_STORAGE_PREFIX + path, files[path]
        )
    await database_session.execute(delete(HardwareProductDriverNameRow))
    await database_session.execute(delete(HardwareProductRow))
    await database_session.flush()
    imported_at = datetime.now(UTC)
    for product in products:
        database_session.add(
            HardwareProductRow(
                hardware_product_id=product.hardware_product_id,
                kind=product.kind,
                vendor=product.vendor,
                display_name=product.display_name,
                memory_bytes=product.memory_bytes,
                nvidia_cuda_compute_capabilities=(
                    list(product.nvidia.cuda_compute_capabilities) if product.nvidia else None
                ),
                nvidia_mig_profiles=(
                    list(product.nvidia.mig_profile_names) if product.nvidia else None
                ),
                hardware_catalog_revision_id=revision_id,
                imported_at=imported_at,
            )
        )
    await database_session.flush()
    for product in products:
        for driver_name in product.driver_names:
            database_session.add(
                HardwareProductDriverNameRow(
                    driver_name=driver_name, hardware_product_id=product.hardware_product_id
                )
            )
    await database_session.flush()
    return products


async def read_hardware_catalog(database_session: AsyncSession) -> HardwareCatalog:
    """The imported catalog, from the index. Empty before the first import."""
    product_rows = (await database_session.scalars(select(HardwareProductRow))).all()
    driver_name_rows = (await database_session.scalars(select(HardwareProductDriverNameRow))).all()
    driver_names_by_product: dict[str, list[str]] = {}
    for row in sorted(driver_name_rows, key=lambda row: row.driver_name):
        driver_names_by_product.setdefault(row.hardware_product_id, []).append(row.driver_name)
    return hardware_catalog_of(
        [
            HardwareProduct(
                hardware_product_id=row.hardware_product_id,
                kind=row.kind,
                vendor=row.vendor,
                display_name=row.display_name,
                driver_names=tuple(driver_names_by_product.get(row.hardware_product_id, [])),
                memory_bytes=row.memory_bytes,
                nvidia=(
                    NvidiaIndexedFacts(
                        cuda_compute_capabilities=tuple(row.nvidia_cuda_compute_capabilities),
                        mig_profile_names=tuple(row.nvidia_mig_profiles or ()),
                    )
                    if row.nvidia_cuda_compute_capabilities is not None
                    else None
                ),
            )
            for row in product_rows
        ]
    )


async def seed_hardware_catalog(object_store: DocumentObjectStore) -> None:
    """Import the catalog that ships in this image, at startup.

    Self-guarding, like the model catalog's seeding: startup does not depend on it. A
    catalog that cannot be imported keeps the index it had, and until an import
    succeeds every GPU is an unknown product. The catalog ships inside the image, so no
    operator action fixes a failure here: it is a defect, logged whole and written as an
    error report.
    """
    try:
        files = await read_built_in_hardware_catalog_files()
        async with session_factory() as database_session:
            products = await import_hardware_catalog(database_session, object_store, files)
            await database_session.commit()
        logger.info(
            "Hardware catalog imported: hardware_product_ids=%s",
            [product.hardware_product_id for product in products],
        )
    except Exception as error:  # noqa: BLE001 -- the self-guard this is; the reason is logged and reported whole
        log_expected_exception(
            "The hardware catalog could not be imported (%s): %s; every GPU stays an "
            "unknown product until it is. The catalog ships inside the control plane "
            "image, so this is a defect of the image.",
            type(error).__name__,
            error,
        )
        await record_error_report(
            domain="hardware-catalog",
            operation="import the hardware catalog at startup",
            error=ErrorDetailView(
                code="hardware-catalog-import-failed",
                message=f"{type(error).__name__}: {error}",
                retryable=False,
                context={},
            ),
            exception=error,
            involved_object_ids={},
            request_capture=None,
            authenticated_user_id=None,
            client_ip=None,
        )


__all__ = [
    "HARDWARE_CATALOG_OBJECT_STORAGE_PREFIX",
    "HardwareProduct",
    "HardwareCatalog",
    "NvidiaHardwareFacts",
    "NvidiaIndexedFacts",
    "HardwareCatalogError",
    "hardware_catalog_of",
    "import_hardware_catalog",
    "parse_hardware_catalog",
    "read_built_in_hardware_catalog_files",
    "read_hardware_catalog",
    "seed_hardware_catalog",
]
