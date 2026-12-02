"""Print the test files of one shard of a test directory, one path per line.

Usage: python dev/shard_tests.py <shard index> <shard count> [<test directory>]

The continuous integration runs the control plane backend's suite as several
parallel jobs (.github/workflows/component-tests.yml and publish.yml); each job
runs the files this prints for its index. Every test file lands in exactly one
shard, so the shards together are always the whole suite: a new file needs no
list to be added to, and no file can be left out.

Files are assigned by size, largest first, each to the shard with the fewest bytes
so far (a file's size follows its number of tests closely enough; the heaviest file
is about 6% of the suite). The assignment depends only on the files, so a shard
that failed reruns exactly the same files.
"""

import sys
from pathlib import Path


def shard_files(directory: Path, count: int) -> list[list[Path]]:
    files = sorted(directory.rglob("test_*.py"))
    shards: list[list[Path]] = [[] for _ in range(count)]
    loads = [0] * count
    for path in sorted(files, key=lambda p: (-p.stat().st_size, str(p))):
        target = loads.index(min(loads))
        shards[target].append(path)
        loads[target] += path.stat().st_size
    return [sorted(shard) for shard in shards]


def main(arguments: list[str]) -> int:
    if len(arguments) not in (2, 3):
        print(__doc__.strip().splitlines()[2], file=sys.stderr)
        return 2
    index, count = int(arguments[0]), int(arguments[1])
    directory = Path(arguments[2] if len(arguments) == 3 else "tests/control_plane")
    if not 0 <= index < count:
        print(f"shard index {index} is not between 0 and {count - 1}", file=sys.stderr)
        return 2
    shard = shard_files(directory, count)[index]
    if not shard:
        print(f"shard {index} of {count} has no test file in {directory}", file=sys.stderr)
        return 1
    print("\n".join(str(path) for path in shard))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
