#!/usr/bin/env python3
"""
Lint script to ensure environment variables are only accessed via
control_plane/config.py.

Direct os.environ access outside the settings module leads to:
- Inconsistent env var names
- Missing defaults
- No validation
- Hard to test (can't mock centrally)

Usage:
    python dev/lint_env_access.py

Returns exit code 1 if violations found.
"""

import subprocess
import sys
from pathlib import Path

# Files allowed to access os.environ directly
ALLOWED_FILES = {
    "control_plane/config.py",
}

# Patterns that indicate direct env var access
PATTERNS = [
    r"os\.environ\.get\(",
    r"os\.environ\[",
    r"os\.getenv\(",
]


def main() -> int:
    package_dir = Path(__file__).parent.parent / "control_plane"

    violations = []

    for pattern in PATTERNS:
        result = subprocess.run(
            ["grep", "-rn", "-E", pattern, str(package_dir)],
            capture_output=True,
            text=True,
        )

        for line in result.stdout.strip().split("\n"):
            if not line:
                continue

            # Extract relative path
            filepath = line.split(":")[0]
            rel_path = str(Path(filepath).relative_to(package_dir.parent))

            if rel_path not in ALLOWED_FILES:
                violations.append(line)

    if violations:
        print("ERROR: Direct environment variable access found outside config.py")
        print("Import control_plane.config.settings and read the field there.")
        print()
        for v in violations:
            print(f"  {v}")
        print()
        print(f"Allowed files: {ALLOWED_FILES}")
        return 1

    print("OK: No direct env var access outside control_plane/config.py")
    return 0


if __name__ == "__main__":
    sys.exit(main())
