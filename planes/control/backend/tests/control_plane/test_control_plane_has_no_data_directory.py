"""The control plane has no data directory -- in the stack, and on the page an operator reads.

Two checked-in files are all an operator ever sees of this: the compose file, which no
longer carries a volume for packages that are in object storage, and
`docs/guides/machine-administration/data-directories.md`, which has to say plainly that a control-plane
backend instance keeps no files of its own. An operator who reads otherwise goes looking
for a folder to back up, and finds one belonging to an inference node.

These are read-as-data assertions on files, so they need neither Docker nor a store. What
Docker does with the compose file is proved by running the stack; what this module
prevents is an edit that stops describing it.
"""

import re
from pathlib import Path

import pytest
import yaml

CONTROL_PLANE_DIRECTORY = Path(__file__).resolve().parents[3]
COMPOSE_FILE = CONTROL_PLANE_DIRECTORY / "compose.yaml"
DEVELOPMENT_DOCKERFILE = CONTROL_PLANE_DIRECTORY / "backend/Dockerfile.dev"
ENVIRONMENT_EXAMPLE_FILE = CONTROL_PLANE_DIRECTORY / ".env.example"
DATA_DIRECTORIES_GUIDE = CONTROL_PLANE_DIRECTORY.parents[1] / "docs/guides/machine-administration/data-directories.md"

#: The path the removed volume was mounted at, in both services and in both image stages.
REMOVED_DATA_DIRECTORY = "/var/lib/onprem-ai/platform/control-plane"
REMOVED_VOLUME = "control-data"
REMOVED_SETTING = "CONTROL_PLANE_DATA_DIRECTORY"
#: The machine-address-detector service's volume, mounted read-only.
MACHINE_ADDRESSES_MOUNT = "machine-addresses:/var/lib/onprem-ai/machine-addresses:ro"
#: Where the backend writes the Alertmanager configuration for the Alertmanager beside
#: it: a file derived from PostgreSQL and rebuilt at every start, never a record.
ALERTMANAGER_CONFIG_MOUNT = "alertmanager-config:/etc/alertmanager/generated"
TRUSTED_CERTIFICATE_AUTHORITIES_BUNDLE_MOUNT = (
    "trusted-certificate-authorities-bundle:/var/lib/onprem-ai/trusted-certificate-authorities-bundle:ro"
)
#: The machine's own certificate authorities folder, read-only, as the release mounts it:
#: the operator's files, never a record of the control plane's.
MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_MOUNT = (
    "/etc/onprem-ai/trusted-certificate-authorities:/var/lib/onprem-ai/trusted-certificate-authorities:ro"
)


@pytest.fixture(scope="module")
def compose() -> dict:
    return yaml.safe_load(COMPOSE_FILE.read_text(encoding="utf-8"))


@pytest.fixture(scope="module")
def guide() -> str:
    return DATA_DIRECTORIES_GUIDE.read_text(encoding="utf-8")


@pytest.mark.parametrize("service_name", ["init", "backend"])
def test_no_service_is_told_where_the_control_planes_data_directory_is(
    compose: dict, service_name: str
) -> None:
    """Nothing reads the setting any more, and a stack that still set it would describe a
    directory no code opens."""
    service = compose["services"][service_name]

    volumes = service.get("volumes", [])

    assert REMOVED_SETTING not in service["environment"]
    assert not [volume for volume in volumes if REMOVED_VOLUME in volume]
    assert not [volume for volume in volumes if REMOVED_DATA_DIRECTORY in volume]


def test_the_stack_has_no_volume_for_the_control_planes_files(compose: dict) -> None:
    """The point of the whole package: no control-plane backend instance owns a disk."""
    assert REMOVED_VOLUME not in compose["volumes"]
    assert REMOVED_SETTING not in COMPOSE_FILE.read_text(encoding="utf-8")


def test_no_control_plane_service_mounts_a_named_volume(compose: dict) -> None:
    """The point of the whole work package, seen from the other side: the packages are in
    object storage and the secrets are files the orchestrator mounts, so no control-plane
    backend instance and no init step owns a volume at all. The only bind mount left is
    the source tree a developer edits.

    Two named volumes a backend instance mounts hold no record of the control plane's
    own: the machine-address-detector service's, read-only (this machine's detected
    addresses, control_plane.machine_addresses), and the Alertmanager configuration the
    instance writes for the Alertmanager beside it, derived from PostgreSQL and rebuilt
    at every start (control_plane.alertmanager_delivery). The shared trust bundle,
    read-only, is the third: rebuilt from the operator's folder at every start
    (control_plane.trusted_certificate_authorities_bundle), and the init step reads it
    too. Losing any of them costs nothing. Besides the source tree, one bind mount is
    accepted: the machine's own certificate authorities folder, read-only, which holds
    the operator's files and no record of the control plane's."""
    declared_volumes = set(compose["volumes"])
    for volume in compose["services"]["backend"].get("volumes", []):
        if volume in (
            MACHINE_ADDRESSES_MOUNT,
            ALERTMANAGER_CONFIG_MOUNT,
            TRUSTED_CERTIFICATE_AUTHORITIES_BUNDLE_MOUNT,
            MACHINE_TRUSTED_CERTIFICATE_AUTHORITIES_MOUNT,
        ):
            continue
        source = volume.split(":")[0] if isinstance(volume, str) else volume["source"]
        assert source not in declared_volumes, volume
        assert source.startswith("."), volume
    assert compose["services"]["init"].get("volumes") == [
        TRUSTED_CERTIFICATE_AUTHORITIES_BUNDLE_MOUNT
    ]


def test_the_object_storage_of_the_stack_is_left_exactly_as_it_was(compose: dict) -> None:
    """Work package 1 owns these; removing a volume must not take one of them with it."""
    assert "object-storage" in compose["services"]
    assert "object-storage-init" in compose["services"]
    assert {"object_storage_access_key", "object_storage_secret_key"} <= set(
        compose["secrets"]
    )


def test_the_development_image_creates_no_directory_for_the_control_planes_files() -> None:
    """No stage needs a directory for the control plane's own files: the packages are in
    object storage and the secrets are mounted by the orchestrator at a path Docker
    creates."""
    dockerfile = DEVELOPMENT_DOCKERFILE.read_text(encoding="utf-8")

    assert REMOVED_DATA_DIRECTORY not in dockerfile
    assert re.findall(r"^RUN mkdir -p (/var/lib/onprem-ai\S*)", dockerfile, re.M) == []


def test_the_environment_example_no_longer_offers_the_setting() -> None:
    """An operator who copies it would set a variable nothing reads."""
    example = ENVIRONMENT_EXAMPLE_FILE.read_text(encoding="utf-8")

    assert REMOVED_SETTING not in example
    assert REMOVED_VOLUME not in example


def test_the_guide_keeps_its_frontmatter(guide: str) -> None:
    """The page is served from its frontmatter: without it, it leaves the navigation."""
    assert guide.startswith("---\n")
    frontmatter = guide.split("---\n")[1]
    assert "title: Data directories" in frontmatter
    assert "order: 35" in frontmatter
    assert "topic:" not in frontmatter
    assert re.search(r"^description: \S", frontmatter, re.M)


def test_the_guide_says_the_control_plane_has_no_data_directory(guide: str) -> None:
    assert "The control plane has no data directory" in guide
    assert REMOVED_SETTING not in guide
    assert REMOVED_VOLUME not in guide


def test_the_guide_names_the_five_object_storage_settings(guide: str) -> None:
    """An operator standing up a store has to know all five, and there is nowhere else
    on the operator surface that lists them."""
    assert "## Where the control plane keeps error report packages" in guide
    for setting_name in (
        "OBJECT_STORAGE_ENDPOINT_URL",
        "OBJECT_STORAGE_BUCKET",
        "OBJECT_STORAGE_REGION",
        "OBJECT_STORAGE_ACCESS_KEY_FILE",
        "OBJECT_STORAGE_SECRET_KEY_FILE",
    ):
        assert setting_name in guide


def test_the_guide_says_no_instance_writes_a_package_to_its_own_disk(guide: str) -> None:
    """The whole of what an operator has to do about control-plane files: nothing. A page
    that left this implicit would send them looking for a folder to back up."""
    assert "no control-plane backend instance writes an error report package to its own disk" in (
        guide.lower()
    )
    assert "no folder to move" in guide


def test_the_guide_keeps_the_inference_node_half(guide: str) -> None:
    """An inference node still has a data directory, and this page is still where an
    operator reads what it holds and which variables set it."""
    for setting_name in (
        "INFERENCE_NODE_DATA_DIRECTORY",
        "INFERENCE_NODE_DATABASE_PATH",
    ):
        assert setting_name in guide
    assert "CACHED_FILE_SET_DIRECTORY" not in guide
    assert "<data directory>/cached-file-sets" in guide
    assert "inference-node.sqlite" in guide


def test_the_guide_speaks_to_an_operator(guide: str) -> None:
    """`docs/guides/devops-agent/debug-guides-overview.md` is the authority: an operator
    is told "object storage", never the name of a product we ship or an engineering word
    for one of our own components. "S3-compatible" is said once, because it is what an
    operator has to buy or install, and "bucket" only where the setting is named.
    """
    for product in ("Garage", "RustFS"):
        assert product not in guide
    assert guide.count("S3") == 1
    assert "S3-compatible" in guide
    for internal_word in ("lifecycle manager", "management stream", "compute device"):
        assert internal_word not in guide
    for line in guide.splitlines():
        if "bucket" in line.lower():
            assert "OBJECT_STORAGE_BUCKET" in line, line
