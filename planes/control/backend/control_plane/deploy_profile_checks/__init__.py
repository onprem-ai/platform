"""The deploy profile checker (#186): every rule about a deploy profile, in one place.

``check_profile`` runs every rule of one ordered registry against one profile's files and
answers a ``CheckReport``: errors, warnings and hints, the rules that passed, and the
rules that could not run. Every caller -- the catalog import, the model listing,
the deploy, the check route -- runs the same registry. Nothing it finds blocks a deploy.
The report is computed when it is needed and never stored.
"""

from control_plane.deploy_profile_checks.catalog import (
    ProfileCheck,
    check_catalog,
    files_of_loaded_profile,
    files_of_profile,
    profile_directories,
)
from control_plane.deploy_profile_checks.profile_files import (
    ReadableProfile,
    UnreadableProfileError,
    readable_profile,
)
from control_plane.deploy_profile_checks.registry import (
    DeployContext,
    RuleScope,
    check_profile,
    registered_rules,
)
from control_plane.deploy_profile_checks.report import CheckReport, Problem, RuleResult, Severity

__all__ = [
    "CheckReport",
    "DeployContext",
    "Problem",
    "ProfileCheck",
    "ReadableProfile",
    "RuleResult",
    "RuleScope",
    "Severity",
    "UnreadableProfileError",
    "check_catalog",
    "check_profile",
    "files_of_loaded_profile",
    "files_of_profile",
    "profile_directories",
    "readable_profile",
    "registered_rules",
]
