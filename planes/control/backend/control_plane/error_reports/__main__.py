"""``python -m control_plane.error_reports`` -- what this package is run as.

``collect <error_report_id>`` is stage 2 of a collection, started by the control-plane
backend instance that seeded the report.

It is a module, not a console script, so the parent can start it with this interpreter and
this environment and nothing has to be installed.

The address space limit is applied first, before the subcommand and the machinery only it
needs are imported, so what those imports allocate is inside the limit too. That machinery
includes ``aiobotocore`` and the package store the collector builds for itself:
``control_plane.error_reports.seed`` names ``PackageStore`` in annotations only, under
``TYPE_CHECKING``, so importing it costs nothing here.

The interpreter loads ``control_plane.error_reports.__init__`` before any ``-m`` module of
the package runs, and that much -- the same code the parent already holds -- is the one
thing outside the limit.
"""

import sys

from control_plane.error_reports.address_space import limit_address_space

limit_address_space()

USAGE = "usage: python -m control_plane.error_reports collect <error_report_id>"


def main(argv: list[str]) -> int:
    if len(argv) == 3 and argv[1] == "collect":
        return _collect(argv[2])
    print(USAGE, file=sys.stderr)
    return 2


def _collect(error_report_id: str) -> int:
    import asyncio

    from control_plane.error_reports.collector import collect

    try:
        asyncio.run(collect(error_report_id))
    except BaseException as exc:
        # The parent reads this and puts it in package_state_reason, so it must be the
        # complete reason and nothing less.
        print(f"{type(exc).__name__}: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
