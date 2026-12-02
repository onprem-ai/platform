"""A request a replica provably never took goes to another replica of the same model.

The API gateway chooses one replica for each request. When that replica never took the
request, sending it to another one is safe: no engine produced anything for it. The
proof is the inference node's own answer before any response head:

- ``inference-service-replica-not-routable``: the node refused the request for that
  replica (being removed, not routable any more) before forwarding it;
- ``inference-service-request-not-delivered``: the replica's engine refused or dropped
  the connection before it answered anything.

A request that failed in any other way (a timeout, the tunnel session ending, the engine
answering an error) is not sent again: the engine may have worked on it, and a streamed
generation would run twice. Nothing is retried after the response head arrived.

The settings are the administrator's (Configuration, Network tab; PUT
/api/config/api-gateway-retries), read from the control plane's settings row with the
gateway's other records once a second. Until the first read, and whenever a read fails,
the last values read (else the defaults) apply.
"""

from pydantic import BaseModel, ConfigDict

#: The node's refusals that prove the replica never took the request.
NEVER_TOOK_THE_REQUEST_REFUSALS = frozenset(
    {"inference-service-replica-not-routable", "inference-service-request-not-delivered"}
)

DEFAULT_RETRIES_ENABLED = True
DEFAULT_MAX_ATTEMPTS = 2
MAXIMUM_MAX_ATTEMPTS = 5
DEFAULT_BACKOFF_MILLISECONDS = 0
MAXIMUM_BACKOFF_MILLISECONDS = 5000

#: The response header naming each attempt of a retried request: the replica and why it
#: did not answer, in order, then the replica that answered.
ATTEMPTS_RESPONSE_HEADER = "X-Onprem-Ai-Inference-Attempts"

class ReplicaRetrySettings(BaseModel):
    """What the gateway applies, every value bounded."""

    model_config = ConfigDict(extra="forbid", frozen=True, strict=True)

    enabled: bool = DEFAULT_RETRIES_ENABLED
    max_attempts: int = DEFAULT_MAX_ATTEMPTS
    backoff_milliseconds: int = DEFAULT_BACKOFF_MILLISECONDS

    @classmethod
    def from_columns(
        cls, enabled: bool | None, max_attempts: int | None, backoff_milliseconds: int | None
    ) -> "ReplicaRetrySettings":
        """From the settings row: NULL is the default, and an out-of-range value (the
        control plane refuses one, so only a hand-edited row has it) is bounded."""
        attempts = DEFAULT_MAX_ATTEMPTS if max_attempts is None else max_attempts
        backoff = DEFAULT_BACKOFF_MILLISECONDS if backoff_milliseconds is None else backoff_milliseconds
        return cls(
            enabled=DEFAULT_RETRIES_ENABLED if enabled is None else enabled,
            max_attempts=min(max(attempts, 1), MAXIMUM_MAX_ATTEMPTS),
            backoff_milliseconds=min(max(backoff, 0), MAXIMUM_BACKOFF_MILLISECONDS),
        )


class ReplicaRetrySettingsSource:
    """The settings the gateway applies now; the membership refresh replaces them."""

    def __init__(self) -> None:
        self._settings = ReplicaRetrySettings()

    def current(self) -> ReplicaRetrySettings:
        return self._settings

    def replace(self, settings: ReplicaRetrySettings) -> None:
        self._settings = settings


def never_took_the_request(refusal_code: str | None) -> bool:
    """Whether the node's refusal proves the replica never took the request."""
    return refusal_code in NEVER_TOOK_THE_REQUEST_REFUSALS
