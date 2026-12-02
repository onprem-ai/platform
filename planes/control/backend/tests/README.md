# Backend Tests

## Running tests

Install the development dependencies, then run the unit suite:

```bash
uv sync --extra dev
uv run pytest
```

Run a focused module while developing:

```bash
uv run pytest tests/unit/services/test_model_weights_downloader.py -v
```

The error report acceptance test starts a real collector subprocess:

```bash
uv run pytest tests/control_plane/test_error_report_acceptance.py -v
```

Integration tests live under `tests/integration/` and are not part of the default
unit-test selection:

```bash
uv run pytest tests/integration/ -v
```

Model-weight downloader tests mock the License Server and object-storage boundary.
They must not download large model artifacts on the host.
