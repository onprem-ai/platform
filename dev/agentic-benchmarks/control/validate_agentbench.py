"""validate_agentbench.py FILE... [--schema AGENTIC_SCHEMA] [--benchmark-schema BENCHMARK_SCHEMA]: validates
agentic benchmark files (YAML) against the agentic benchmark JSON schema, resolving its reference to the
benchmark schema from the local file instead of the network. Exit 0 when every file is valid.

Defaults are the control plane's schema files in this repository
(planes/control/backend/control_plane/json_schemas/ai-deploy-profiles/). Run it with
    uv run --with jsonschema --with pyyaml python control/validate_agentbench.py FILE...
"""
import argparse
import json
import os
import sys

import jsonschema
import yaml
from referencing import Registry, Resource

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "..")
SCHEMAS = os.path.join(ROOT, "planes", "control", "backend", "control_plane", "json_schemas", "ai-deploy-profiles")
BENCHMARK_ID = "https://schemas.onprem.ai/ai-deploy-profiles/v1.1.0/benchmark.schema.json"

ap = argparse.ArgumentParser(description="Validate agentic benchmark files.")
ap.add_argument("files", nargs="+")
ap.add_argument("--schema", default=os.path.join(SCHEMAS, "v1.0.0", "agentic-benchmark.schema.json"))
ap.add_argument("--benchmark-schema", default=os.path.join(SCHEMAS, "v1.1.0", "benchmark.schema.json"))
a = ap.parse_args()
for p in (a.schema, a.benchmark_schema):
    if not os.path.exists(p):
        raise SystemExit("validate_agentbench.py: schema file %s not found; pass it with --schema / --benchmark-schema" % p)
registry = Registry().with_resource(BENCHMARK_ID, Resource.from_contents(json.load(open(a.benchmark_schema))))
validator = jsonschema.Draft202012Validator(json.load(open(a.schema)), registry=registry)
invalid = 0
for f in a.files:
    errors = sorted(validator.iter_errors(yaml.safe_load(open(f))), key=lambda e: list(e.path))
    print(("VALID " if not errors else "INVALID ") + f)
    invalid += bool(errors)
    for e in errors[:10]:
        print("  ", list(e.path), e.message[:300])
sys.exit(1 if invalid else 0)
