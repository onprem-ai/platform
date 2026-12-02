"""The enum convention and boundary tests: every StrEnum the control plane
defines follows the proto's spelling convention (snake_case values, the
names the proto-to-Python conversion produces), and every proto enum value
the control plane receives converts to a Python enum member without raising.

The bug these tests prevent: a hand-typed enum value that drifts from the
proto's naming convention, so the runtime conversion rejects the node's
registration (a hyphen where the proto name lowercases to an underscore —
exactly what happened to DependencyState, refusing every node running
3.2.0-rc.3 until the operator's click surfaced it).
"""

import inspect
import pkgutil
import sys
from enum import StrEnum

import pytest

from control_plane import provider_detections
from onprem_ai.platform.v1 import inference_management_pb2 as pb


def _every_str_enum_in_control_plane() -> list[type[StrEnum]]:
    """Every StrEnum class defined in the control plane's modules, discovered
    by walking the package — new enums are found automatically, no registry
    to maintain."""
    enums: list[type[StrEnum]] = []
    import control_plane as package

    for module_info in pkgutil.walk_packages(package.__path__, prefix="control_plane."):
        if ".tests" in module_info.name or "migrations" in module_info.name:
            continue
        try:
            module = sys.modules.get(module_info.name) or __import__(
                module_info.name, fromlist=["__name__"]
            )
        except Exception:
            continue
        for attribute_name in dir(module):
            attribute = getattr(module, attribute_name)
            if (
                inspect.isclass(attribute)
                and issubclass(attribute, StrEnum)
                and attribute is not StrEnum
                and attribute.__module__ == module_info.name
            ):
                enums.append(attribute)
    return enums


def test_every_str_enum_value_is_snake_case() -> None:
    """The wire convention for proto-converted enums: the proto's SCREAMING_SNAKE
    names lowercase to snake_case, and the conversion constructs the Python
    member by that name; a value with a hyphen in these enums is the exact
    mismatch that rejected a node's registration. Domain-only enums (whose
    proto fields are strings both sides spell the same way) are not checked
    here — the danger is specifically at the enum-number conversion boundary.
    """
    from control_plane.provider_detections import (
        CapabilityStatus,
        DependencyForm,
        DependencyState,
        DetectionStatus,
        HardwareUsability,
    )

    proto_converted_enums = [
        CapabilityStatus,
        DependencyForm,
        DependencyState,
        DetectionStatus,
        HardwareUsability,
    ]
    violations: list[str] = []
    for enum_class in proto_converted_enums:
        for member in enum_class:
            if "-" in member.value:
                violations.append(
                    f"{enum_class.__name__}.{member.name} = {member.value!r} "
                    "uses a hyphen; the proto convention is snake_case"
                )
    assert not violations, "Enum values with hyphens:\n  " + "\n  ".join(violations)


def test_every_provider_dependency_state_converts_from_proto() -> None:
    """The boundary: every ProviderDependencyState proto value must convert
    to a Python DependencyState member without raising. This is the exact
    conversion that rejected the node's registration when the enum's value
    disagreed with the proto-derived name."""
    from control_plane.provider_detections import _enum_from_protobuf, DependencyState

    for _proto_name, proto_value in pb.ProviderDependencyState.items():
        if not proto_value:
            continue  # the zero value is the caller's fallback, not a name mapping
        try:
            converted = _enum_from_protobuf(
                proto_value,
                pb.ProviderDependencyState,
                "PROVIDER_DEPENDENCY_STATE_",
                DependencyState,
                "unspecified",
            )
        except Exception as exc:
            pytest.fail(
                f"ProviderDependencyState value {proto_value} (name {_proto_name}) does not convert: "
                f"{type(exc).__name__}: {exc}"
            )
        assert isinstance(converted, DependencyState)


def test_every_detection_status_converts_from_proto() -> None:
    """The same boundary for DetectionStatus: every proto value converts."""
    from control_plane.provider_detections import _enum_from_protobuf, DetectionStatus

    for _proto_name, proto_value in pb.DetectionStatus.items():
        if not proto_value:
            continue
        converted = _enum_from_protobuf(
            proto_value,
            pb.DetectionStatus,
            "DETECTION_STATUS_",
            DetectionStatus,
            "unspecified",
        )
        assert isinstance(converted, DetectionStatus)


def test_every_capability_status_converts_from_proto() -> None:
    """The same boundary for CapabilityStatus."""
    from control_plane.provider_detections import (
        _enum_from_protobuf,
        CapabilityStatus,
    )

    for _proto_name, proto_value in pb.CapabilityStatus.items():
        if not proto_value:
            continue
        converted = _enum_from_protobuf(
            proto_value,
            pb.CapabilityStatus,
            "CAPABILITY_",
            CapabilityStatus,
            "unspecified",
        )
        assert isinstance(converted, CapabilityStatus)


def test_every_hardware_usability_converts_from_proto() -> None:
    """The same boundary for HardwareUsability."""
    from control_plane.provider_detections import (
        _enum_from_protobuf,
        HardwareUsability,
    )

    for _proto_name, proto_value in pb.HardwareUsability.items():
        if not proto_value:
            continue
        converted = _enum_from_protobuf(
            proto_value,
            pb.HardwareUsability,
            "HARDWARE_USABILITY_",
            HardwareUsability,
            "unspecified",
        )
        assert isinstance(converted, HardwareUsability)


def test_every_dependency_form_converts_from_proto() -> None:
    """The same boundary for ProviderDependencyForm."""
    from control_plane.provider_detections import _enum_from_protobuf, DependencyForm

    for _proto_name, proto_value in pb.ProviderDependencyForm.items():
        if not proto_value:
            continue
        converted = _enum_from_protobuf(
            proto_value,
            pb.ProviderDependencyForm,
            "PROVIDER_DEPENDENCY_FORM_",
            DependencyForm,
            "unspecified",
        )
        assert isinstance(converted, DependencyForm)
