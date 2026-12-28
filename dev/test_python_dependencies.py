"""Exercise project boundaries and the distinction between imports and mentions."""

import tempfile
import unittest
from pathlib import Path

from check_python_dependencies import check_project


class DependencyTest(unittest.TestCase):
    def test_runtime_needs_a_production_import(self):
        with tempfile.TemporaryDirectory() as temp:
            project = Path(temp)
            (project / "pyproject.toml").write_text(
                '[project]\ndependencies = ["example-lib[fast]>=1", "protobuf", "unused", '
                '"only-in-tests", "httptools", "fixture"]\n'
                '[dependency-groups]\ndev = ["only_in_tests", {include-group = "lint"}]\n'
                'lint = ["unused-tool"]\n'
            )
            (project / "app.py").write_text(
                "import example_lib.client as client\nfrom google import protobuf\n"
                "from . import unused\n# import unused\n"
            )
            (project / "tests").mkdir()
            (project / "tests/test_app.py").write_text("import only_in_tests\n")
            (project / "tests/fixtures").mkdir()
            (project / "tests/fixtures/example.py").write_text("import fixture\n")
            errors = check_project(project, list(project.rglob("*.py")))
            self.assertEqual(
                [error.split()[-1] for error in errors],
                ["fixture", "httptools", "only-in-tests", "unused", "unused-tool"],
            )
