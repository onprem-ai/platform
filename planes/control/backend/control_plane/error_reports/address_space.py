"""The address space limit stage 2 runs under, and nothing else.

Its own module because ``__main__`` must apply the limit before it imports the
collector and everything only the collector pulls in -- the HTTP client, the database
engine -- so a defect that allocates while importing hits the limit like any other.
Importing this costs one standard-library module and nothing else.
"""

import resource

COLLECTOR_ADDRESS_SPACE_LIMIT_BYTES = 512 * (1 << 20)


def limit_address_space() -> None:
    """Cap this process at 512 MiB so a collector defect cannot exhaust the machine."""
    resource.setrlimit(
        resource.RLIMIT_AS,
        (COLLECTOR_ADDRESS_SPACE_LIMIT_BYTES, COLLECTOR_ADDRESS_SPACE_LIMIT_BYTES),
    )
