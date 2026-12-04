"""The tree digest: one content address for a directory of files.

A model catalog's revision id and a deployment plan's digest are both this digest, so
the same files always yield the same address and any changed byte or path yields a new
one. The inference node computes it in Go over the files it received
(``DeploymentPlanReference.deployment_plan_digest``); the two must agree byte for byte.
"""

import hashlib


def tree_digest(files: dict[str, bytes]) -> str:
    """``tree-<sha256>`` over every file's path and content digest, sorted by path.

    Per file, in byte order of the paths: the UTF-8 path, a NUL byte, the lowercase hex
    SHA-256 of the file's bytes, and a newline.
    """
    return tree_digest_of_checksums({path: hashlib.sha256(data).hexdigest() for path, data in files.items()})


def tree_digest_of_checksums(checksums: dict[str, str]) -> str:
    """``tree_digest`` of files known by their lowercase hex SHA-256 alone (a revision's
    SHA256SUMS), without reading them."""
    digest = hashlib.sha256()
    for path in sorted(checksums):
        digest.update(path.encode("utf-8"))
        digest.update(b"\0")
        digest.update(checksums[path].encode("ascii"))
        digest.update(b"\n")
    return f"tree-{digest.hexdigest()}"


__all__ = ["tree_digest", "tree_digest_of_checksums"]
