# Control plane

The control plane receives deployment requests, stores desired state, and shows status to users.

## Development

```sh
cp planes/control/.env.example planes/control/.env
docker compose --env-file planes/control/.env -f planes/control/compose.yaml up --build
```

Open `https://localhost:3443` (the edge proxy's control plane port; the Vite dev server answers behind it with hot module replacement). The browser warns about the certificate until the dev root is installed (Configuration, Root CA). The first visit creates the initial administrator through `/setup`.

Before the first `up`, create the four development secrets:

```sh
planes/control/dev/create-dev-secrets.sh
```

It writes `planes/control/.secrets/{session_key,config_encryption_key,object_storage_access_key,object_storage_secret_key}` (git-ignored, mode 600) and never replaces a value that is already there, so it is safe to run again. `dev/run-dev.sh` runs the script for you.

The compose file declares those four files as `secrets:`, and Docker mounts each at `/run/secrets/<name>` in the `backend` compose service, read-only. Nothing in the platform ever writes a secret; a deployment provides the same four paths from its own orchestrator. A control-plane backend instance that cannot read one of them refuses to start and names the variable, the path and the reason.

The one-shot `init` service runs `python -m control_plane.initialize` and exits: it brings the database to the newest schema revision under a PostgreSQL advisory lock (two init steps never migrate at once), refuses a database a newer release migrated and changes nothing, and logs what it applied. Then it makes the control plane's root certificate when none exists (`docs/architecture/certificate-management.md`). On first installation, Alembic creates the schema from the baseline revision. On later releases, it applies only newer revisions. PostgreSQL uses the `postgres-data` volume.

### Checking that the stack survives restarts

```sh
dev/check-dev-stack.sh
```

Against a running dev stack (`dev/run-dev.sh`), it restarts the `backend` compose service twice (with the compose project `dev/run-dev.sh` uses), waits for the API after each restart, and then checks through the control plane's API: the certificates per endpoint and per inference node did not grow and there is at most one per party (`GET /api/certificates/list`), no error report occurred during the restarts (`POST /api/v1/error-reports/list` with `occurred_after` set to the first restart, and a report from the list taken before whose `last_occurred_at` moved past it), and no certificate the control plane renews itself is shown expiring. It exits 1 naming each finding. It authenticates with `CONTROL_PLANE_API_KEY` when set, and otherwise with the key `dev/run-dev.sh` made on the machine (`python -m control_plane.recovery api-key create --bypass-sign-in`, acting as the first active administrator) and wrote to `.dev-runtime/tmp/control-plane-api-key`, mode 0600; a stack whose first setup is not done yet has no such key until its next start. The script never stores a key. `CONTROL_PLANE_URL` (default `https://127.0.0.1:3443`) and `BACKEND_RESTARTS` (default 2) override the defaults.

A change to the database models needs the `init` service rebuilt and run (`docker compose ... build init && docker compose ... up -d init`) before the backend serves it: the backend reloads Python code on save, but the schema moves only with `init`. No manual step is needed while the stack runs under `dev/run-dev.sh`: the dev backend's source-mounted `--reload` makes a `git pull` that adds a migration run the new code against the old schema, so the launcher watches `planes/control/backend/migrations/versions` (the sorted file list, polled every 2 seconds), and when the set of migration files changes it logs the changed files, re-runs `init` rebuilt from the new source (`docker compose ... run --rm --build init`), and restarts the `backend` container on success so it starts against the new schema and its start-up schema check passes. A failed re-run leaves the session running the previous schema and logs the output's tail and the next step; the watcher never stops the session.

## Deployment

`deploy/` holds the deployed control plane's compose file: `compose.template.yaml`, rendered per release by `deploy/render-compose.sh` from the images the release pushed, every image by digest. The release pipeline publishes the rendering as `platform/components/control-plane/vX.Y.Z/compose.yaml`. The gate is `dev/gates.sh control-plane-compose`.

`install.sh control-plane` installs it with the release's own program, `onprem-ai-ctl install` (`ctl/`), which generates the secrets and settings once and places itself in the install directory. The control plane updates itself from its Updates page: the control plane asks the `update-sidecar` (`update-sidecar/`), which asks the control-plane configuration of the `container-admission-control` to start the release's `update-job` (`update-job/`, an image of `onprem-ai-ctl`), which runs the same update `onprem-ai-ctl update` runs on the machine: it replaces the stack from outside it, replaces the program, and goes back to the previous release when the new one does not become healthy. It saves the database (`state/database-dumps/<update request id>.dump`, named in `state/update-status.json`) before its migrations, and every way back puts that save back before the previous release starts, because the previous release refuses a database a newer one migrated: the update's own rollback, and the recovery of an update that stopped without its outcome (`RecoverInterruptedUpdate`, run by `onprem-ai-ctl run`, `start` and the next update). `release/e2e/run-machine-e2e.sh` installs both planes on a clean Ubuntu machine and runs the updates end to end on every release candidate, with a broken release that migrates the database and never becomes healthy: once ended after its switch, once rolled back.

Every stack, development and deployed, has one entry point, the edge proxy (`frontend/edge/nginx.conf`; the production image bakes it in, the dev stack mounts it) with two published ports and nothing else (`docs/architecture/network-requirements.md`):

- **443, the inference port:** nginx terminates TLS for every connection, whatever server name the client sent or none, with one certificate (`edge-inference-api`), and routes by path. The inference nodes' gRPC calls go over plain HTTP/2 on the compose network: joining (`/onprem_ai.platform.v1.InferenceNodeEnrollmentService/EnrollInferenceNode`) to the backend's 8453 with no client certificate; leaving, the management stream (`/onprem_ai.platform.v1.InferenceManagementService/`) and file transfer (`/google.bytestream.ByteStream/`) to the backend's 8451, and the inference API tunnel (`/onprem_ai.platform.v1.InferenceTunnelService/`) to the API gateway's 8452, each requiring an inference node certificate from the trust bundle (refused otherwise with gRPC status UNAUTHENTICATED). nginx passes the verified certificate in the `X-Inference-Node-Certificate` header, which it always replaces, and the client's address in `X-Forwarded-For`. `POST /inference-node/metrics/api/v1/write` goes to VictoriaMetrics' `/api/v1/write` and requires an inference node certificate that is not revoked. Every other path is the inference API, passed to the API gateway's 8450, with no client certificate. Behind a shared router that forwards connections still encrypted, one setting per port in `.env` (empty by default) names the router's IP addresses or CIDR networks: `TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT` for this port and `TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT` for 3443. A port with its setting expects the PROXY protocol header from the router and takes the client's address from it.
- **3443, the control plane port:** the UI and the control plane's `/api/`, `/mcp`, `/mcp/flat` and `/socket.io/` over HTTPS. In development `/` goes to the Vite dev server instead of the built files (`frontend/edge/control-plane-ui.development.conf`).

The `machine-address-detector` service (`ctl/cmd/machine-address-detector`, image `machine-address-detector/Dockerfile`, built from the repository root) detects this machine's LAN address and all its addresses at runtime, at start and every 30 seconds, and writes them to the `machine-addresses` volume (`machine-addresses.json`: `lan_address`, null when the machine has none, and `machine_addresses`) when they change. It is the one service with the machine's network (`network_mode: host`), because a container on a bridge network sees only its own interfaces; it runs hardened (user 1000:1000, read-only root file system, no capabilities, no new privileges, no port), and the render gate refuses host networking for any other service and for this one without that hardening. The backend and the certificate writer mount the volume read-only and read the file named by `MACHINE_ADDRESSES_FILE`.

The `edge-certificate-writer` service (`python -m control_plane.edge_certificate_writer`, the backend image) issues the edge's server certificates from the control plane's root for this machine's addresses (followed when they change), renews them, and writes them with the trust bundle and the serials of revoked inference node certificates (`revoked-inference-node-serials.map`) into the `edge-certificates` volume; the edge reloads when they change. The gate is `dev/gates.sh control-plane-edge`: it runs the real configuration in the pinned image against stub services, and checks that development and production share the routing file.

### Object storage

Error report packages live in S3-compatible object storage, not on a control-plane backend instance's disk. Two of the four secrets created above are its access key and secret key. `docker compose up` starts the `object-storage` service (RustFS) with that key pair, read from `/run/secrets/object_storage_access_key` and `/run/secrets/object_storage_secret_key`, and the one-shot `object-storage-init` step (`object-storage/initialize-object-storage.sh`) creates the bucket and checks that the pair reaches it. Nothing in the stack generates a credential. It is idempotent: starting the stack again changes nothing.

A control plane started by hand, without the compose stack, fails its startup reachability check — that is the intended behaviour, and this stack is what it is for.

To run the object storage tests against it rather than against the in-process fake:

```sh
cd planes/control/backend
ONPREMAI_RUN_OBJECT_STORAGE_TESTS=1 \
  OBJECT_STORAGE_ENDPOINT_URL=http://127.0.0.1:9000 \
  OBJECT_STORAGE_ACCESS_KEY_FILE=../.secrets/object_storage_access_key \
  OBJECT_STORAGE_SECRET_KEY_FILE=../.secrets/object_storage_secret_key \
  uv run pytest tests/control_plane/test_package_store_s3.py -q
```

The `object-storage` service publishes `9000:9000` for exactly this, so the command works from the host; inside the backend container `http://object-storage:9000` and `/run/secrets/object_storage_access_key` resolve instead.

The `api-gateway` service accepts inference requests on port `8450` and inference API tunnels from inference nodes as plain gRPC on port `8452`, both behind the edge proxy, which terminates TLS and checks the inference node certificate. Each control-plane machine has its own control-plane address for inference nodes (detected on the machine, or an operator's choice stored in the machine's `control_plane_nodes` row and edited on the Configuration page; the `CONTROL_PLANE_ADDRESS` environment variable is an installation-time seed). The topology announces every machine's address on its inference port, and the desired state switches the inference API tunnel on; inference nodes open the tunnel to the machine their connection to the control plane uses, and the API gateway never connects to an inference node.

Redis is an internal, non-authoritative notification bus. Control-plane backend instances publish small invalidation events after PostgreSQL commits. Backend instances will forward relevant events through the existing Socket.IO/WebSocket layer; Redis is not exposed to browsers or on a host port. VictoriaMetrics publishes no host port either; inference nodes write to it through the edge proxy.

The imported application still contains Kubernetes-specific screens and code. These features will be replaced incrementally.
