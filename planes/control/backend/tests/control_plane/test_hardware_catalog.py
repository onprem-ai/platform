"""The hardware catalog: its format, its import, and resolving a GPU to its product.

A GPU is the catalog product whose driver names list the name its driver reports,
exactly. These tests pin the format's refusals (each naming the file and entry), the
import into object storage and the index, the startup seeding's error report, the
listing's per-profile GPU memory warnings, and the cross-check of a GPU's reported
memory against its product.
"""

import uuid
from pathlib import Path

import pytest
from sqlalchemy import select

from control_plane.document_object_store import MemoryDocumentObjectStore
from control_plane.gpu_memory_allocation import hardware_product_memory_mismatch
from control_plane.hardware_catalog import (
    HARDWARE_CATALOG_OBJECT_STORAGE_PREFIX,
    HardwareCatalogError,
    hardware_catalog_of,
    import_hardware_catalog,
    parse_hardware_catalog,
    read_hardware_catalog,
)
from control_plane.models import HardwareProductDriverNameRow, HardwareProductRow

from tests.control_plane.sqlite_test_engine import create_sqlite_sessions

GIB = 1 << 30
SHIPPED_DIRECTORY = Path(__file__).resolve().parents[2] / "hardware-catalog"


def _shipped_files() -> dict[str, bytes]:
    return {
        path.relative_to(SHIPPED_DIRECTORY).as_posix(): path.read_bytes()
        for path in SHIPPED_DIRECTORY.rglob("*")
        if path.is_file()
    }


def _entry(
    hardware_product_id: str,
    *driver_names: str,
    memory_bytes: int = 96 * GIB,
    vendor: str = "nvidia",
    vendor_block: str | None = '    nvidia:\n      cuda_compute_capabilities: ["12.0"]\n',
) -> str:
    names = ", ".join(f'"{name}"' for name in driver_names)
    return (
        f"  - hardware_product_id: {hardware_product_id}\n"
        "    kind: gpu\n"
        f"    vendor: {vendor}\n"
        f"    display_name: {hardware_product_id}\n"
        f"    driver_names: [{names}]\n"
        f"    memory_bytes: {memory_bytes}\n"
        + (vendor_block or "")
    )


def test_the_shipped_catalog_lists_the_rtx_pro_6000_by_every_edition_name() -> None:
    catalog = hardware_catalog_of(parse_hardware_catalog(_shipped_files()))
    product = catalog.product("nvidia-rtx-pro-6000-blackwell")
    assert product is not None
    # 97887 MiB, the memory the driver reports; never the marketing "96 GB".
    assert product.memory_bytes == 97887 * (1 << 20)
    assert product.kind == "gpu"
    assert product.vendor == "nvidia"
    # As the driver prints it: an architecture name, never a number to compare.
    assert product.nvidia is not None
    assert product.nvidia.cuda_compute_capabilities == ("12.0",)
    for edition in (
        "NVIDIA RTX PRO 6000 Blackwell Workstation Edition",
        "NVIDIA RTX PRO 6000 Blackwell Server Edition",
        "NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition",
    ):
        assert catalog.resolve(edition) == product


def test_the_shipped_catalog_lists_the_h200_by_its_sxm_and_nvl_names() -> None:
    catalog = hardware_catalog_of(parse_hardware_catalog(_shipped_files()))
    product = catalog.product("nvidia-h200")
    assert product is not None
    # 143771 MiB, the memory the driver reports; never the marketing "141 GB".
    assert product.memory_bytes == 143771 * (1 << 20)
    assert product.kind == "gpu"
    assert product.vendor == "nvidia"
    assert product.nvidia is not None
    assert product.nvidia.cuda_compute_capabilities == ("9.0",)
    for driver_name in ("NVIDIA H200", "NVIDIA H200 NVL"):
        assert catalog.resolve(driver_name) == product


def test_the_shipped_catalog_lists_the_b300_by_its_sxm6_name() -> None:
    catalog = hardware_catalog_of(parse_hardware_catalog(_shipped_files()))
    product = catalog.product("nvidia-b300")
    assert product is not None
    # 275040 MiB, the memory the driver reports; never the marketing "268 GB".
    assert product.memory_bytes == 275040 * (1 << 20)
    assert product.kind == "gpu"
    assert product.vendor == "nvidia"
    assert product.nvidia is not None
    assert product.nvidia.cuda_compute_capabilities == ("10.3",)
    # No MIG profile was measured on a B300, so the entry lists none.
    assert product.nvidia.mig_profile_names == ()
    assert catalog.resolve("NVIDIA B300 SXM6 PC") == product
    # The bare product name is not a driver name: a GPU resolves by exact name only.
    assert catalog.resolve("NVIDIA B300") is None


def test_a_gpu_resolves_by_exact_name_only() -> None:
    """No prefix, substring or case folding: a name the catalog does not list exactly is
    an unknown product, never a guess."""
    catalog = hardware_catalog_of(parse_hardware_catalog(_shipped_files()))
    assert catalog.resolve("NVIDIA RTX PRO 6000 Blackwell") is None
    assert catalog.resolve("nvidia rtx pro 6000 blackwell server edition") is None
    assert catalog.resolve("NVIDIA RTX PRO 6000 Blackwell Server Edition ") is None
    assert catalog.resolve(None) is None


def test_the_catalog_may_span_several_files() -> None:
    files = {
        "nvidia.yaml": ("hardware_products:\n" + _entry("nvidia-a", "NVIDIA A")).encode(),
        "more/other.yaml": ("hardware_products:\n" + _entry("nvidia-b", "NVIDIA B")).encode(),
        "README.md": b"not a catalog file",
    }
    catalog = hardware_catalog_of(parse_hardware_catalog(files))
    assert sorted(catalog.hardware_products_by_id) == ["nvidia-a", "nvidia-b"]


@pytest.mark.parametrize(
    ("files", "expected"),
    [
        ({"README.md": b"x"}, "holds no .yaml file"),
        ({"a.yaml": b"hardware_products: ["}, "a.yaml is not valid YAML"),
        (
            {"a.yaml": b"hardware_products:\n  - hardware_product_id: nvidia-a\n    colour: green\n"},
            "a.yaml does not match the catalog format",
        ),
        (
            {"a.yaml": ("hardware_products:\n" + _entry("Nvidia_A", "N")).encode()},
            "lowercase letters and digits separated by single hyphens",
        ),
        (
            {"a.yaml": ("hardware_products:\n" + _entry("nvidia-a", "N", memory_bytes=0)).encode()},
            "memory_bytes",
        ),
        (
            {
                "a.yaml": ("hardware_products:\n" + _entry("nvidia-a", "N1")).encode(),
                "b.yaml": ("hardware_products:\n" + _entry("nvidia-a", "N2")).encode(),
            },
            "is declared in a.yaml entry 1 (nvidia-a) and again in b.yaml entry 1",
        ),
        (
            {"a.yaml": ("hardware_products:\n" + _entry("nvidia-a", "N") + _entry("nvidia-b", "N")).encode()},
            "The driver name 'N' is listed by a.yaml entry 1 (nvidia-a) and again by a.yaml entry 2",
        ),
        (
            {"a.yaml": ("hardware_products:\n" + _entry("nvidia-a", "N", "N")).encode()},
            "names 'N' twice",
        ),
        # A vendor's facts live only in its own block.
        (
            {"a.yaml": ("hardware_products:\n" + _entry("nvidia-a", "N", vendor_block=None)).encode()},
            "an nvidia product needs its 'nvidia' block",
        ),
        (
            {"a.yaml": ("hardware_products:\n" + _entry("amd-a", "A", vendor="amd")).encode()},
            "the 'nvidia' block holds facts only an nvidia product has",
        ),
        # A capability is written as the driver prints it, quoted: an unquoted 12.10
        # would be the number 12.1.
        (
            {"a.yaml": ("hardware_products:\n" + _entry(
                "nvidia-a", "N", vendor_block="    nvidia:\n      cuda_compute_capabilities: [12.0]\n"
            )).encode()},
            "cuda_compute_capabilities",
        ),
        (
            {"a.yaml": ("hardware_products:\n" + _entry(
                "nvidia-a", "N", vendor_block='    nvidia:\n      cuda_compute_capabilities: ["sm_120"]\n'
            )).encode()},
            "is not a CUDA compute capability as the driver prints it",
        ),
        (
            {"a.yaml": ("hardware_products:\n" + _entry(
                "nvidia-a", "N", vendor_block="    nvidia:\n      cuda_compute_capabilities: []\n"
            )).encode()},
            "must list at least one CUDA compute capability",
        ),
        (
            {"a.yaml": ("hardware_products:\n" + _entry("nvidia-a", "N").replace("kind: gpu", "kind: system")).encode()},
            "kind",
        ),
    ],
)
def test_every_refusal_names_the_file_and_the_entry(files: dict[str, bytes], expected: str) -> None:
    with pytest.raises(HardwareCatalogError) as refused:
        parse_hardware_catalog(files)
    assert expected in str(refused.value)


@pytest.mark.asyncio
async def test_the_import_publishes_the_files_and_rebuilds_the_index(tmp_path: Path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "catalog.sqlite")
    object_store = MemoryDocumentObjectStore()
    await object_store.write_object(HARDWARE_CATALOG_OBJECT_STORAGE_PREFIX + "stale.yaml", b"x")
    async with sessions() as session:
        first = {"a.yaml": ("hardware_products:\n" + _entry("nvidia-a", "NVIDIA A")).encode()}
        await import_hardware_catalog(session, object_store, first)
        await session.commit()
        second = {"b.yaml": ("hardware_products:\n" + _entry("nvidia-b", "NVIDIA B", "NVIDIA B2")).encode()}
        await import_hardware_catalog(session, object_store, second)
        await session.commit()
    async with sessions() as session:
        catalog = await read_hardware_catalog(session)
        products = (await session.scalars(select(HardwareProductRow))).all()
        names = (await session.scalars(select(HardwareProductDriverNameRow))).all()
    # The index is the latest import's, whole: the first import's product is gone.
    assert [product.hardware_product_id for product in products] == ["nvidia-b"]
    assert sorted(name.driver_name for name in names) == ["NVIDIA B", "NVIDIA B2"]
    assert catalog.resolve("NVIDIA B2") is not None
    assert catalog.resolve("NVIDIA A") is None
    # The document is published byte for byte, and nothing else stays under the prefix.
    assert await object_store.list_keys_with_sizes(HARDWARE_CATALOG_OBJECT_STORAGE_PREFIX) == {
        "b.yaml": len(second["b.yaml"])
    }
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_catalog_that_cannot_be_imported_leaves_the_previous_one(tmp_path: Path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "catalog.sqlite")
    object_store = MemoryDocumentObjectStore()
    async with sessions() as session:
        await import_hardware_catalog(session, object_store, _shipped_files())
        await session.commit()
        with pytest.raises(HardwareCatalogError):
            await import_hardware_catalog(session, object_store, {"a.yaml": b"hardware_products: ["})
        await session.rollback()
    async with sessions() as session:
        catalog = await read_hardware_catalog(session)
    assert catalog.product("nvidia-rtx-pro-6000-blackwell") is not None
    assert await object_store.list_keys_with_sizes(HARDWARE_CATALOG_OBJECT_STORAGE_PREFIX) != {}
    await engine.dispose()


@pytest.mark.asyncio
async def test_a_failed_startup_import_writes_an_error_report(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The catalog ships inside the image, so no operator action fixes a failed import:
    it is a defect, and it is reported."""
    from control_plane import hardware_catalog
    from control_plane.config import settings

    reported: list[dict] = []

    async def recording_error_report(**kwargs) -> str:
        reported.append(kwargs)
        return "___probe___-report"

    monkeypatch.setattr(hardware_catalog, "record_error_report", recording_error_report)
    monkeypatch.setattr(settings, "built_in_hardware_catalog_dir", str(tmp_path / "missing"))

    await hardware_catalog.seed_hardware_catalog(MemoryDocumentObjectStore())

    (report,) = reported
    assert report["domain"] == "hardware-catalog"
    assert report["error"].code == "hardware-catalog-import-failed"
    assert "does not exist or is not a directory" in report["error"].message
    assert "build defect" in report["error"].message


def test_an_amd_product_needs_no_vendor_block() -> None:
    files = {"a.yaml": ("hardware_products:\n" + _entry("amd-a", "A", vendor="amd", vendor_block=None)).encode()}
    (product,) = parse_hardware_catalog(files)
    assert product.nvidia is None


def test_a_gpu_reporting_a_compute_capability_its_product_does_not_list_is_flagged() -> None:
    """A compute capability names an architecture: the check is "one of the product's",
    never "this or higher"."""
    from control_plane.gpu_memory_allocation import (
        hardware_product_nvidia_cuda_compute_capability_mismatch,
    )

    capabilities = ("12.0", "12.1")
    assert hardware_product_nvidia_cuda_compute_capability_mismatch("GPU-1", "12.0", "RTX", capabilities) is None
    assert hardware_product_nvidia_cuda_compute_capability_mismatch("GPU-1", "12.1", "RTX", capabilities) is None
    assert hardware_product_nvidia_cuda_compute_capability_mismatch("GPU-1", None, "RTX", capabilities) is None
    assert hardware_product_nvidia_cuda_compute_capability_mismatch("GPU-1", "12.1", "RTX", None) is None
    # "Higher" is no match: 12.2 is another architecture, not a newer 12.0.
    mismatch = hardware_product_nvidia_cuda_compute_capability_mismatch("GPU-1", "12.2", "RTX", capabilities)
    assert mismatch is not None
    assert "reports CUDA compute capability 12.2" in mismatch
    assert "lists 12.0, 12.1 for a RTX" in mismatch
    # A value that is not one is stated as reported, never guessed at.
    odd = hardware_product_nvidia_cuda_compute_capability_mismatch("GPU-1", "sm_120", "RTX", capabilities)
    assert odd is not None and "sm_120" in odd


def test_a_gpu_reporting_other_memory_than_its_product_is_flagged() -> None:
    gpu_uuid = f"GPU-{uuid.UUID(int=1)}"
    assert hardware_product_memory_mismatch(gpu_uuid, 97887 * (1 << 20), "RTX", 97887 * (1 << 20)) is None
    assert hardware_product_memory_mismatch(gpu_uuid, None, "RTX", 97887 * (1 << 20)) is None
    mismatch = hardware_product_memory_mismatch(gpu_uuid, 48 * GIB, "RTX", 97887 * (1 << 20))
    assert mismatch is not None
    assert gpu_uuid in mismatch
    assert "reports 48 GiB of memory" in mismatch
    assert "says a RTX has 95.6 GiB" in mismatch


# --------------------------------------------------------------------------------------
# MIG profiles: the slices a product supports, and a deploy profile that names one
# --------------------------------------------------------------------------------------

#: A ___probe___ slice size: not a measured value, never one a real product reports.
PROBE_SLICE_BYTES = 22 * GIB + 123

_MIG_BLOCK = (
    "    nvidia:\n"
    '      cuda_compute_capabilities: ["12.0"]\n'
    "      mig_profiles:\n"
    f"        - {{name: 1g.24gb, memory_bytes: {PROBE_SLICE_BYTES}, compute_slices: 1, maximum_per_gpu: 4}}\n"
    f"        - {{name: 2g.48gb, memory_bytes: {2 * PROBE_SLICE_BYTES}, compute_slices: 2, maximum_per_gpu: 2}}\n"
)


def _mig_catalog():
    files = {"nvidia.yaml": ("hardware_products:\n" + _entry("nvidia-a", "NVIDIA A", vendor_block=_MIG_BLOCK)).encode()}
    return hardware_catalog_of(parse_hardware_catalog(files))


def test_a_product_lists_its_mig_profiles_by_nvidias_name() -> None:
    product = _mig_catalog().product("nvidia-a")
    assert product is not None and product.nvidia is not None
    assert product.nvidia.mig_profile_names == ("1g.24gb", "2g.48gb")


def test_the_catalog_file_states_each_mig_profile_s_sizes() -> None:
    from control_plane.hardware_catalog import HardwareCatalogFile
    import yaml

    document = yaml.safe_load("hardware_products:\n" + _entry("nvidia-a", "NVIDIA A", vendor_block=_MIG_BLOCK))
    (entry,) = HardwareCatalogFile.model_validate(document).hardware_products
    assert entry.nvidia is not None
    slice_profile = entry.nvidia.mig_profile("1g.24gb")
    assert slice_profile is not None
    assert (slice_profile.memory_bytes, slice_profile.compute_slices, slice_profile.maximum_per_gpu) == (
        PROBE_SLICE_BYTES, 1, 4,
    )
    assert entry.nvidia.mig_profile("7g.141gb") is None


def test_a_product_without_mig_profiles_lists_none() -> None:
    catalog = hardware_catalog_of(parse_hardware_catalog(_shipped_files()))
    for product in catalog.hardware_products_by_id.values():
        # The shipped catalog adds a slice only from a measurement on a GPU in MIG mode.
        assert product.nvidia is not None and product.nvidia.mig_profile_names == ()


@pytest.mark.parametrize(
    ("mig_profiles", "expected"),
    [
        ("        - {name: 1g24gb, memory_bytes: 1, compute_slices: 1, maximum_per_gpu: 1}\n", "MIG profile name"),
        ("        - {name: 2g.48gb, memory_bytes: 1, compute_slices: 1, maximum_per_gpu: 1}\n", "says 2 compute slice(s)"),
        ("        - {name: 1g.24gb, memory_bytes: 0, compute_slices: 1, maximum_per_gpu: 1}\n", "memory_bytes"),
        (
            "        - {name: 1g.24gb, memory_bytes: 1, compute_slices: 1, maximum_per_gpu: 1}\n" * 2,
            "lists MIG profiles '1g.24gb' twice",
        ),
    ],
)
def test_a_malformed_mig_profile_is_refused_naming_the_entry(mig_profiles: str, expected: str) -> None:
    block = '    nvidia:\n      cuda_compute_capabilities: ["12.0"]\n      mig_profiles:\n' + mig_profiles
    files = {"a.yaml": ("hardware_products:\n" + _entry("nvidia-a", "N", vendor_block=block)).encode()}
    with pytest.raises(HardwareCatalogError) as refused:
        parse_hardware_catalog(files)
    assert "a.yaml does not match the catalog format" in str(refused.value)
    assert expected in str(refused.value)


@pytest.mark.asyncio
async def test_the_index_carries_compute_capabilities_and_mig_profile_names(tmp_path: Path) -> None:
    engine, sessions = await create_sqlite_sessions(tmp_path / "catalog.sqlite")
    files = {"nvidia.yaml": ("hardware_products:\n" + _entry("nvidia-a", "NVIDIA A", vendor_block=_MIG_BLOCK)).encode()}
    async with sessions() as session:
        await import_hardware_catalog(session, MemoryDocumentObjectStore(), files)
        await session.commit()
    async with sessions() as session:
        product = (await read_hardware_catalog(session)).product("nvidia-a")
        row = await session.get(HardwareProductRow, "nvidia-a")
    await engine.dispose()
    assert product is not None and product.nvidia is not None
    assert product.nvidia.cuda_compute_capabilities == ("12.0",)
    assert product.nvidia.mig_profile_names == ("1g.24gb", "2g.48gb")
    assert row is not None
    assert row.nvidia_cuda_compute_capabilities == ["12.0"]
    assert row.nvidia_mig_profiles == ["1g.24gb", "2g.48gb"]
