"""A catalog's repository with real commits on the test catalog git server, for the
tests of a deploy profile's revisions."""

import subprocess
from pathlib import Path


def git(directory: Path, *arguments: str) -> str:
    """One git call in ``directory`` with a fixed identity; its standard output."""
    return subprocess.run(
        ["git", "-C", str(directory), *arguments],
        check=True,
        capture_output=True,
        text=True,
        env={
            "GIT_AUTHOR_NAME": "___probe___",
            "GIT_AUTHOR_EMAIL": "probe@example.invalid",
            "GIT_COMMITTER_NAME": "___probe___",
            "GIT_COMMITTER_EMAIL": "probe@example.invalid",
            "PATH": "/usr/bin:/bin:/usr/local/bin",
            "HOME": str(directory),
        },
    ).stdout.strip()


class CatalogRepository:
    """One catalog's repository on the test git server (``root`` is what the server
    serves), with a working copy to commit in. Nothing reaches the server before
    ``push``."""

    def __init__(self, root: Path, tmp_path: Path, model_catalog_id: str) -> None:
        self.bare = root / "catalogs" / f"{model_catalog_id}.git"
        subprocess.run(
            ["git", "init", "--quiet", "--bare", "--initial-branch", "main", str(self.bare)], check=True
        )
        self.work = tmp_path / f"work-{model_catalog_id}"
        subprocess.run(["git", "init", "--quiet", "--initial-branch", "main", str(self.work)], check=True)

    def commit(self, path: str, content: str, subject: str) -> str:
        return self.commit_files({path: content}, subject)

    def commit_files(self, files: dict[str, str], subject: str) -> str:
        """One commit that writes every named file; the new commit's id."""
        for path, content in files.items():
            target = self.work / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(content, encoding="utf-8")
        git(self.work, "add", "--all")
        git(self.work, "commit", "--quiet", "-m", subject)
        return git(self.work, "rev-parse", "HEAD")

    def push(self) -> None:
        git(self.work, "push", "--quiet", "--force", str(self.bare), "main:main")
