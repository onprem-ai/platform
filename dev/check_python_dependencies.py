"""Check each Python project's direct requirements against its own imports."""

import ast
import os
import re
import subprocess
import sys
import tomllib
from pathlib import Path

BACKEND = Path("planes/control/backend")
GATEWAY = Path("planes/control/api-gateway")

# Distribution names whose import is more than a hyphen-to-underscore change.
IMPORTS = {
    "grpcio": "grpc",
    "grpcio-status": "grpc_status",
    "pillow": "PIL",
    "protobuf": "google.protobuf",
    "python-socketio": "socketio",
    "pyyaml": "yaml",
}

# A direct dependency can be selected by an entry point, a plugin or a string.
# Scope each exception to its consumer. Adding the same name elsewhere still fails.
SERVER = {
    "httptools": "Uvicorn's HTTP parser",
    "uvloop": "Uvicorn's event loop on supported platforms",
}
TOOLS = {
    "pip-audit": "component-tests.yml runs pip-audit",
    "pytest-asyncio": "pytest plugin for async tests, asyncio_mode = auto",
    "pytest-cov": "pytest --cov in component-tests.yml",
    "ruff": "dev/gates.sh runs ruff check",
}
RUNTIME = {
    BACKEND: {
        **SERVER,
        "asyncpg": "SQLAlchemy driver in the postgresql+asyncpg URL",
        "python-multipart": "Starlette parses request.form() in prometheus_api.py",
        "rfc3986-validator": "jsonschema URI format checks in ai_deploy_schema.py",
        "uvicorn": "Dockerfile CMD starts the ASGI app",
        "websockets": "Uvicorn serves Socket.IO upgrades",
    },
    GATEWAY: SERVER,
    # Dockerfile.ocr downloads the pinned olmocr/bench source at image build time.
    Path("planes/inference/load-generator/ocr-checker"): {
        "beautifulsoup4": "HTML and MathML parsing",
        "fuzzysearch": "approximate text matching",
        "lxml": "BeautifulSoup XML parser",
        "numpy": "scoring calculations",
        "playwright": "rendering math tests in Chromium",
        "rapidfuzz": "string similarity",
        "tqdm": "progress reporting",
    },
}
DEVELOPMENT = {
    BACKEND: {
        **TOOLS,
        "aiosqlite": "SQLAlchemy test driver",
        "pyright": "pyright-gate.sh",
    },
    GATEWAY: TOOLS,
}


def imported_modules(source: Path) -> set[str]:
    modules = set()
    for node in ast.walk(ast.parse(source.read_bytes(), filename=str(source))):
        if isinstance(node, ast.Import):
            modules.update(alias.name for alias in node.names)
        elif isinstance(node, ast.ImportFrom) and not node.level and node.module:
            modules.add(node.module)
            modules.update(f"{node.module}.{alias.name}" for alias in node.names)
    return modules


def unused(
    requirements: list[str], modules: set[str], implicit: dict[str, str]
) -> list[str]:
    missing = []
    for requirement in requirements:
        # Extras, version constraints, direct URLs and markers follow the project name.
        name = re.split(r"[^A-Za-z0-9._-]", requirement.lstrip(), maxsplit=1)[0]
        name = re.sub(r"[-_.]+", "-", name).lower()
        module = IMPORTS.get(name, name.replace("-", "_"))
        if name not in implicit and not any(
            m == module or m.startswith(module + ".") for m in modules
        ):
            missing.append(name)
    return missing


def check_project(directory: Path, sources: list[Path]) -> list[str]:
    manifest = directory / "pyproject.toml"
    data = tomllib.loads(manifest.read_text(encoding="utf-8"))
    project = data.get("project", {})
    production, tests = set(), set()
    for source in sources:
        parts = source.relative_to(directory).parts
        if "fixtures" in parts:
            continue
        is_test = parts[0] in ("dev", "tests") or source.name.startswith("test_")
        target = tests if is_test else production
        target.update(imported_modules(source))
    groups = data.get("dependency-groups", {})
    runtime = project.get("dependencies", [])
    missing = unused(runtime, production, RUNTIME.get(directory, {}))
    for group in project.get("optional-dependencies", {}).values():
        missing.extend(unused(group, production, RUNTIME.get(directory, {})))
    for group in groups.values():
        # An include-group entry refers to a group checked separately.
        requirements = [item for item in group if isinstance(item, str)]
        missing.extend(
            unused(requirements, production | tests, DEVELOPMENT.get(directory, {}))
        )
    return [f"{manifest}: no use found for {name}" for name in sorted(set(missing))]


def main() -> int:
    os.chdir(Path(__file__).resolve().parents[1])
    paths = (
        subprocess.check_output(
            [
                "git",
                "ls-files",
                "--cached",
                "--others",
                "--exclude-standard",
                "-z",
                "--",
                "*pyproject.toml",
                "*.py",
            ]
        )
        .decode()
        .split("\0")
    )
    files = [Path(p) for p in paths if p and Path(p).is_file()]
    projects = {p.parent: [] for p in files if p.name == "pyproject.toml"}
    for source in files:
        if source.suffix == ".py":
            for directory in source.parents:
                if directory in projects:
                    projects[directory].append(source)
                    break
    errors = [
        error
        for root, files in projects.items()
        for error in check_project(root, files)
    ]
    if errors:
        print(*errors, sep="\n", file=sys.stderr)
        print(
            "Remove the dependency or document its indirect use in this check.",
            file=sys.stderr,
        )
        return 1
    print(f"Checked direct dependencies of {len(projects)} Python projects.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
