"""Fetching a git catalog: a real git, over real HTTPS, against a real git server.

The fetcher runs the `git` program as a child with every hardening option; these tests
drive it end to end (ref resolution, the one-commit fetch, the bounds) and pin each
refusal's operator wording: what failed, why, and the next step, with git's own words
kept and credentials never shown.
"""

import subprocess

import pytest

from control_plane import catalog_git
from control_plane.catalog_git import (
    GitCatalogError,
    fetch_git_commit_files,
    git_hardening_arguments,
    resolve_git_commit,
    validate_git_ref,
    validate_git_repository_url,
    validate_git_subdirectory,
)
from control_plane.config import settings
from control_plane.trusted_certificate_authorities import (
    load_trusted_certificate_authorities_at_start,
)
from tests.control_plane.git_https_server import (
    GIT_IDENTITY,
    git_https_server,
    trust_certificate,
)

pytestmark = pytest.mark.asyncio

FILES = {
    "rtx6k/model-a/ai-deploy.yaml": b"display_name: A\n",
    "rtx6k/model-a/compose.yaml": b"services: {}\n",
    "README.md": b"# catalog\n",
}
BOUNDS = {"max_file_count": 100, "max_file_bytes": 1 << 20, "max_total_bytes": 4 << 20}


@pytest.fixture
def server(tmp_path, monkeypatch):
    with git_https_server(tmp_path / "served") as running:
        trust_certificate(monkeypatch, tmp_path / "trusted", running.certificate_path)
        yield running


async def test_a_branch_resolves_to_its_commit_and_the_commit_fetches_its_files(server) -> None:
    commit = server.create_repository("catalog", FILES)
    resolved = await resolve_git_commit(server.url("catalog"), "main", timeout_seconds=30)
    assert resolved == commit
    files = await fetch_git_commit_files(
        server.url("catalog"), resolved, timeout_seconds=30, **BOUNDS
    )
    assert files == FILES


async def test_a_fetch_is_the_named_commit_not_the_branch_s_newest(server) -> None:
    first = server.create_repository("catalog", FILES)
    server.commit("catalog", {"README.md": b"# changed\n"})
    files = await fetch_git_commit_files(server.url("catalog"), first, timeout_seconds=30, **BOUNDS)
    assert files == FILES


async def test_an_annotated_tag_resolves_to_the_commit_it_marks(server) -> None:
    server.create_repository("catalog", FILES)
    tagged = server.commit("catalog", {"README.md": b"# v1\n"}, tag="v1")
    assert await resolve_git_commit(server.url("catalog"), "v1", timeout_seconds=30) == tagged


async def test_a_full_commit_sha_is_its_own_resolution_without_the_network() -> None:
    sha = "a" * 40
    assert await resolve_git_commit("https://192.0.2.1/x.git", sha, timeout_seconds=1) == sha


async def test_an_unknown_branch_names_the_ref_and_where_to_fix_it(server) -> None:
    server.create_repository("catalog", FILES)
    with pytest.raises(GitCatalogError) as refusal:
        await resolve_git_commit(server.url("catalog"), "nope", timeout_seconds=30)
    assert "'nope'" in str(refusal.value)
    assert "Configuration → Catalogs" in str(refusal.value)


async def test_a_missing_repository_says_it_was_not_found_with_git_s_words(server) -> None:
    with pytest.raises(GitCatalogError) as refusal:
        await resolve_git_commit(server.url("absent"), "main", timeout_seconds=30)
    message = str(refusal.value)
    assert "git said:" in message
    assert "Configuration → Catalogs" in message


async def test_an_untrusted_certificate_names_the_folder_that_trusts_it(
    server, monkeypatch, tmp_path
) -> None:
    server.create_repository("catalog", FILES)
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(tmp_path / "empty"))
    # The folder changed, so the load of the restart must run for the empty folder
    # to be what this process trusts: a change never applies without one (C6).
    load_trusted_certificate_authorities_at_start()
    with pytest.raises(GitCatalogError) as refusal:
        await resolve_git_commit(server.url("catalog"), "main", timeout_seconds=30)
    assert "trusted-certificate-authorities/" in str(refusal.value)
    assert "sudo onprem-ai-ctl restart" in str(refusal.value)


async def test_a_certificate_copied_into_the_folder_is_trusted_after_the_restart(
    tmp_path, monkeypatch
) -> None:
    folder = tmp_path / "trusted"
    folder.mkdir()
    monkeypatch.setattr(settings, "trusted_certificate_authorities_directory", str(folder))
    with git_https_server(tmp_path / "served") as running:
        commit = running.create_repository("catalog", FILES)
        with pytest.raises(GitCatalogError):
            await resolve_git_commit(running.url("catalog"), "main", timeout_seconds=30)
        # The operator copies the file in. Nothing changes until the restart: the
        # set this process loaded at start is still the empty folder's (C6).
        (folder / "git-server-authority.pem").write_bytes(running.certificate_path.read_bytes())
        with pytest.raises(GitCatalogError):
            await resolve_git_commit(running.url("catalog"), "main", timeout_seconds=30)
        # The restart, which the test performs as the start would: the load reads
        # the folder again, and the next fetch trusts the file.
        load_trusted_certificate_authorities_at_start()
        assert await resolve_git_commit(running.url("catalog"), "main", timeout_seconds=30) == commit


async def test_a_redirect_is_not_followed_and_the_reason_says_why(tmp_path, monkeypatch) -> None:
    with git_https_server(tmp_path / "redirecting", redirect_to="https://192.0.2.1") as redirecting:
        trust_certificate(monkeypatch, tmp_path / "trusted", redirecting.certificate_path)
        with pytest.raises(GitCatalogError) as refusal:
            await resolve_git_commit(redirecting.url("catalog"), "main", timeout_seconds=30)
    assert "redirect" in str(refusal.value)


async def test_the_bounds_refuse_before_the_files_are_kept(server) -> None:
    commit = server.create_repository("catalog", FILES)
    with pytest.raises(GitCatalogError) as refusal:
        await fetch_git_commit_files(
            server.url("catalog"),
            commit,
            timeout_seconds=30,
            max_file_count=2,
            max_file_bytes=1 << 20,
            max_total_bytes=4 << 20,
        )
    assert "3 files" in str(refusal.value)


async def test_a_symbolic_link_in_the_catalog_is_refused(server) -> None:
    import subprocess

    from tests.control_plane.git_https_server import GIT_IDENTITY

    server.create_repository("catalog", FILES)
    work = server.root / "catalog-work"
    (work / "link").symlink_to("README.md")
    subprocess.run(["git", *GIT_IDENTITY, "-C", str(work), "add", "link"], check=True)
    subprocess.run(["git", *GIT_IDENTITY, "-C", str(work), "commit", "-qm", "link"], check=True)
    subprocess.run(
        ["git", "-C", str(work), "push", "-q", str(server.root / "catalog.git"), "HEAD:refs/heads/main"],
        check=True,
    )
    commit = subprocess.run(
        ["git", "-C", str(work), "rev-parse", "HEAD"], check=True, capture_output=True, text=True
    ).stdout.strip()
    with pytest.raises(GitCatalogError) as refusal:
        await fetch_git_commit_files(server.url("catalog"), commit, timeout_seconds=30, **BOUNDS)
    assert "symbolic link" in str(refusal.value)


async def test_a_hung_git_is_stopped_at_the_timeout_with_the_setting_named(
    monkeypatch, tmp_path
) -> None:
    hanging = tmp_path / "bin"
    hanging.mkdir()
    (hanging / "git").write_text("#!/bin/sh\nexec /usr/bin/sleep 30\n")
    (hanging / "git").chmod(0o755)
    monkeypatch.setenv("PATH", str(hanging))
    with pytest.raises(GitCatalogError) as refusal:
        await resolve_git_commit("https://192.0.2.1/x.git", "main", timeout_seconds=0.2)
    assert "CATALOG_GIT_TIMEOUT_SECONDS" in str(refusal.value)


async def test_a_missing_git_program_is_said_to_be_a_defect_of_the_image(
    monkeypatch, tmp_path
) -> None:
    monkeypatch.setenv("PATH", str(tmp_path))
    with pytest.raises(GitCatalogError) as refusal:
        await resolve_git_commit("https://192.0.2.1/x.git", "main", timeout_seconds=1)
    assert "defect of the image" in str(refusal.value)


async def test_git_runs_under_the_address_space_cap(monkeypatch, tmp_path) -> None:
    reported = tmp_path / "address-space-limit"
    fake = tmp_path / "bin"
    fake.mkdir()
    (fake / "git").write_text(f'#!/bin/sh\nulimit -v > "{reported}"\n')
    (fake / "git").chmod(0o755)
    monkeypatch.setenv("PATH", str(fake))
    with pytest.raises(GitCatalogError):
        await resolve_git_commit("https://192.0.2.1/x.git", "main", timeout_seconds=5)
    expected = catalog_git.GIT_ADDRESS_SPACE_LIMIT_BYTES // 1024
    assert reported.read_text().strip() == str(expected)


async def test_git_starts_never_abort_while_grpc_streams_in_the_same_process(
    tmp_path,
) -> None:
    """Issue #86: with ``preexec_fn``, about 1 start in 100 aborted with exit status -6
    while a gRPC stream ran in the process. 300 starts make a regression near certain
    to show."""
    import asyncio

    import grpc

    async def echo(requests, context):
        async for request in requests:
            yield request

    server = grpc.aio.server()
    server.add_generic_rpc_handlers(
        (
            grpc.method_handlers_generic_handler(
                "issue86.Echo", {"Stream": grpc.stream_stream_rpc_method_handler(echo)}
            ),
        )
    )
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()
    channel = grpc.aio.insecure_channel(f"127.0.0.1:{port}")
    streaming = asyncio.Event()

    async def requests():
        while True:
            yield b"x"
            await asyncio.sleep(0.005)

    async def pump() -> None:
        async for _ in channel.stream_stream("/issue86.Echo/Stream")(requests()):
            streaming.set()

    pumping = asyncio.create_task(pump())
    try:
        await asyncio.wait_for(streaming.wait(), timeout=10)
        failures = []
        for _ in range(300):
            try:
                await catalog_git._run_git(
                    ["version"],
                    cwd=tmp_path,
                    home=tmp_path,
                    timeout_seconds=30,
                    what="printing its version",
                    trusted_certificate_authorities=None,
                )
            except GitCatalogError as error:
                failures.append(str(error))
        assert failures == []
    finally:
        pumping.cancel()
        await asyncio.gather(pumping, return_exceptions=True)
        await channel.close()
        await server.stop(None)


@pytest.mark.parametrize(
    ("url", "expected"),
    [
        ("http://10.0.4.12/a.git", "not an https:// address"),
        ("file:///etc/passwd", "not an https:// address"),
        ("ext::sh -c id", "not an https:// address"),
        ("-uhttps://x", "starts with '-'"),
        ("https://user:secret@10.0.4.12/a.git", "carries a user name or password"),
    ],
)
async def test_an_address_git_should_never_see_is_refused_before_git_runs(
    url: str, expected: str
) -> None:
    with pytest.raises(GitCatalogError) as refusal:
        validate_git_repository_url(url)
    assert expected in str(refusal.value)
    assert "secret" not in str(refusal.value)


@pytest.mark.parametrize("ref", ["-c", "main..x", "a b", "x.lock", "", "a;b"])
async def test_a_ref_git_could_misread_is_refused(ref: str) -> None:
    with pytest.raises(GitCatalogError):
        validate_git_ref(ref)


async def test_every_call_allows_https_only_and_reads_no_outside_configuration(tmp_path) -> None:
    arguments = " ".join(git_hardening_arguments())
    assert "protocol.allow=never" in arguments
    assert "protocol.https.allow=always" in arguments
    assert "core.hooksPath=/dev/null" in arguments
    environment = catalog_git.git_environment(tmp_path)
    assert environment["GIT_TERMINAL_PROMPT"] == "0"
    assert environment["GIT_CONFIG_NOSYSTEM"] == "1"
    assert set(environment) <= {
        "PATH", "HOME", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_TERMINAL_PROMPT",
        "GIT_ASKPASS", "SSH_ASKPASS", "GIT_LFS_SKIP_SMUDGE", "LC_ALL", "GIT_SSL_CAINFO",
    }


@pytest.mark.parametrize("status", [401, 403])
def test_a_refused_sign_in_status_is_a_sign_in_request(status: int) -> None:
    reason = catalog_git._git_failure_reason(
        "fetching commit x",
        128,
        f"fatal: unable to access 'https://10.0.4.12/catalog.git/': The requested URL "
        f"returned error: {status}".encode(),
    )
    assert "sign-in" in reason


@pytest.mark.parametrize(
    "address",
    [
        "https://127.0.0.1:40105/catalog.git/",
        "https://127.0.0.1:4013/catalog.git/",
        "https://10.0.4.12/team-403/catalog.git/",
        "https://git401.___probe___.invalid/catalog.git/",
    ],
)
def test_an_address_holding_401_or_403_is_not_read_as_a_sign_in_request(address: str) -> None:
    """Issue #179: the digits in an address are not git's status."""
    reason = catalog_git._git_failure_reason(
        "looking up 'main' in the repository",
        128,
        f"fatal: unable to access '{address}': server certificate verification failed. "
        "CAfile: none CRLfile: none".encode(),
    )
    assert "sign-in" not in reason
    assert "trusted-certificate-authorities/" in reason


async def test_a_sign_in_request_says_it_is_not_supported_yet_and_what_to_do() -> None:
    reason = catalog_git._git_failure_reason(
        "fetching commit x",
        128,
        b"fatal: could not read Username for 'https://10.0.4.12': terminal prompts disabled",
    )
    assert "sign-in" in reason
    assert "readable without sign-in" in reason


SPLIT_FILES = {
    "profiles/rtx6k/model-a/ai-deploy.yaml": b"display_name: A\n",
    "profiles/rtx6k/model-a/compose.yaml": b"services: {}\n",
    "profiles/h200/model-b/ai-deploy.yaml": b"display_name: B\n",
    "README.md": b"# catalog\n",
}


async def test_a_subdirectory_fetches_only_its_files_with_paths_relative_to_it(server) -> None:
    commit = server.create_repository("catalog", SPLIT_FILES)
    files = await fetch_git_commit_files(
        server.url("catalog"), commit, timeout_seconds=30, subdirectory="profiles/rtx6k", **BOUNDS
    )
    assert files == {
        "model-a/ai-deploy.yaml": b"display_name: A\n",
        "model-a/compose.yaml": b"services: {}\n",
    }


async def test_a_subdirectory_the_commit_does_not_hold_is_refused_naming_it(server) -> None:
    commit = server.create_repository("catalog", SPLIT_FILES)
    with pytest.raises(GitCatalogError) as refusal:
        await fetch_git_commit_files(
            server.url("catalog"), commit, timeout_seconds=30, subdirectory="profiles/a100", **BOUNDS
        )
    assert "has no directory 'profiles/a100'" in str(refusal.value)
    assert "Configuration → Catalogs" in str(refusal.value)


async def test_a_file_named_like_the_subdirectory_is_not_a_directory(server) -> None:
    commit = server.create_repository("catalog", {"profiles": b"not a directory\n"})
    with pytest.raises(GitCatalogError) as refusal:
        await fetch_git_commit_files(
            server.url("catalog"), commit, timeout_seconds=30, subdirectory="profiles", **BOUNDS
        )
    assert "has no directory 'profiles'" in str(refusal.value)


def _commit_symbolic_link(server, name: str, link: str, target: str) -> str:
    """Add one symbolic link to the repository's branch in a new commit; the commit."""
    work = server.root / f"{name}-work"
    git = ["git", *GIT_IDENTITY, "-C", str(work)]
    (work / link).parent.mkdir(parents=True, exist_ok=True)
    (work / link).symlink_to(target)
    subprocess.run([*git, "add", "--all"], check=True)
    subprocess.run([*git, "commit", "--quiet", "-m", "___probe___"], check=True)
    subprocess.run([*git, "push", "--quiet", str(server.root / f"{name}.git"), "HEAD:refs/heads/main"], check=True)
    return subprocess.run(
        [*git, "rev-parse", "HEAD"], check=True, capture_output=True, text=True
    ).stdout.strip()


async def test_a_symbolic_link_outside_the_subdirectory_is_not_catalog_content(server) -> None:
    server.create_repository("catalog", SPLIT_FILES)
    commit = _commit_symbolic_link(server, "catalog", "tools/elsewhere", "/etc")
    files = await fetch_git_commit_files(
        server.url("catalog"), commit, timeout_seconds=30, subdirectory="profiles/rtx6k", **BOUNDS
    )
    assert sorted(files) == ["model-a/ai-deploy.yaml", "model-a/compose.yaml"]


async def test_a_subdirectory_that_is_a_symbolic_link_is_refused(server) -> None:
    server.create_repository("catalog", SPLIT_FILES)
    commit = _commit_symbolic_link(server, "catalog", "linked", "/etc")
    with pytest.raises(GitCatalogError) as refusal:
        await fetch_git_commit_files(
            server.url("catalog"), commit, timeout_seconds=30, subdirectory="linked/ssl", **BOUNDS
        )
    assert "symbolic link, linked" in str(refusal.value)


@pytest.mark.parametrize(
    "subdirectory",
    ["/profiles", "profiles/", "../x", "profiles/../x", "a//b", "./a", "-x", "a b", ""],
)
async def test_a_subdirectory_that_could_leave_the_repository_is_refused(
    subdirectory: str,
) -> None:
    with pytest.raises(GitCatalogError) as refusal:
        validate_git_subdirectory(subdirectory)
    assert "repository's root" in str(refusal.value)


@pytest.mark.parametrize("subdirectory", ["profiles", "profiles/rtx6k", "a.b/c_d-e"])
async def test_a_plain_subdirectory_is_accepted(subdirectory: str) -> None:
    assert validate_git_subdirectory(subdirectory) == subdirectory
