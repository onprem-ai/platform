#!/usr/bin/env bash
# Test a release candidate on a clean Ubuntu machine, end to end, the two ways
# a customer reaches its release (docs/architecture/updates.md, "Release
# candidates"): by a fresh install, and by an update from the newest promoted
# release; and a fresh install on machines that reach the internet only through
# an outbound proxy. Each is a run of its own:
#
#   release/e2e/run-machine-e2e.sh fresh-install                 (the default)
#   release/e2e/run-machine-e2e.sh update-from-promoted-release
#   release/e2e/run-machine-e2e.sh behind-an-outbound-proxy
#   release/e2e/run-machine-e2e.sh on-rocky-linux-with-podman
#
# The machine of the first two is the one this runs on, which must be a disposable Ubuntu
# machine with systemd, Docker Engine with its compose plugin, root through
# sudo without a password, and nothing of onprem.ai installed (a GitHub
# Actions ubuntu-24.04 runner: .github/workflows/machine-e2e.yml). It installs
# into /opt and /etc and runs systemd units: never run it on a machine you
# keep. behind-an-outbound-proxy makes its two machines itself, as privileged
# containers, needs no root and leaves nothing behind but Docker images.
#
# --- update-from-promoted-release ---------------------------------------------
#
# Tests a candidate that is published and not yet promoted. Nothing is built
# and nothing is redirected: the starting release is installed exactly as
# published (its own install script and programs from https://get.onprem.ai,
# its images from the registry by the digests in its manifest), its control
# plane asks the release server customers ask, and that server names the next
# step. The test never names the update's target to the control plane: it
# asserts that the offered release is the candidate, and confirms the offer.
#
#   E2E_CANDIDATE            the published release the release server must
#                            offer as the next step (for example 5.9.0-rc.1);
#                            required
#   E2E_CHANNEL              the control plane's software update channel: rc
#                            (the default) or stable
#   E2E_STARTING_RELEASE     the published release to install first. Empty (the
#                            default): the newest promoted release, which the
#                            release server names. It exists only so that this
#                            test can be developed and checked without a new
#                            candidate (5.8.0 to 5.8.1 in the stable channel);
#                            it does not choose the update's target
#   E2E_UPDATE_STARTED_WITH  api (the default): the update is requested through
#                            the control plane's API, and its update job
#                            carries it out. command: sudo onprem-ai-ctl update
#                            on the machine; only with E2E_CHANNEL=stable,
#                            because the command asks in the channel of the
#                            installed release
#   E2E_WAIT_FOR_PUBLICATION_MINUTES
#                            0 or empty (the default): the candidate is
#                            published before the run starts. A number: the
#                            run may start while the candidate is still being
#                            uploaded; it installs the starting release, which
#                            does not need the candidate, and then waits up to
#                            this many minutes for the release server to name
#                            the candidate as the newest release of the
#                            channel before step 2. The publish workflow starts
#                            it beside the upload this way, so the install is
#                            not on the release's critical path
#
# Steps, each one failing the run with its reason:
#   1. the starting release's published install script, piped into sudo sh,
#      installs it for both planes, on ports other than the defaults; the
#      machine runs its published compose file and images; the first
#      administrator is created through the API, and the inference node connects;
#   2. the control plane offers the candidate, and the update is taken;
#   3. the machine runs the candidate as published (the release record, the
#      compose file, the images, onprem-ai-ctl), onprem-ai-ctl doctor finds
#      nothing wrong, no service is unhealthy, the generated settings name the
#      data folder, the keeper of the starting release did not start the
#      control plane during the update, the update wrote no error report (api
#      only), and a file the starting release stored downloads intact;
#   4. the inference node updates to the candidate through the control plane
#      and reconnects; its root programs are the candidate's published ones;
#   5. the control plane is kept running: Docker restarts and it comes back
#      without a person, a removed container comes back, and after
#      onprem-ai-ctl stop it stays stopped across a restart of Docker until
#      onprem-ai-ctl start.
#
# --- fresh-install --------------------------------------------------------------
#
# Tests the working tree before anything of it is published. Releases are built
# from this working tree and published on a scratch release server (a file
# server with the release server's download paths and its update API,
# release/e2e/fake-release-server.py) and a scratch registry, both on this
# machine:
#
#   A  9.9.0-rc.1  the tree as it is
#   B  9.9.0-rc.2  the tree as it is; its inference node and root programs are
#                  byte-identical to A's (only the release number differs)
#   C  9.9.0-rc.3  the tree with the container admission control's start message and its
#                  unit's description changed: its root programs differ from B's
#   D  9.9.0-rc.4  the tree with a schema revision of its own (a table its
#                  init step adds to the database) and a backend that runs but
#                  never answers its health check: its control plane never
#                  becomes healthy, after its database update ran
#
# The updates between these builds test what only a scratch release server can
# offer: a release with unchanged or changed root programs, and a release that
# fails and goes back. They do not test the update a customer takes: that is
# the other way.
#
# Steps, each one failing the run with its reason:
#   1. install A for both planes with install.sh piped into sudo sh, on ports
#      other than the defaults; the control plane serves A, the inference node
#      joins it and stays connected;
#      b. the control plane detects the machine's LAN address and follows a
#         change;
#   2. update the control plane to B through its own API; it serves B;
#   3. update the inference node to B through the control plane; it reconnects
#      on B, and its root programs were not reinstalled (same bytes);
#   4. update both planes to C; the machine keeps B's and C's control plane
#      images and no longer A's; the inference node's root programs were
#      reinstalled by root (the record names C), the container admission control's unit
#      is C's own (the unit change arrives in the update that carries it),
#      and the node runs C;
#   5. update the control plane to D, twice:
#      a. the update is ended while it waits for D to become healthy (its
#         update job is killed after the switch and D's database update); the
#         keeper finds it, goes back to C, puts the database back from the
#         save the update took, and starts C, which serves again on C's schema
#         revision; the attempt is recorded failed with an error report;
#      b. the update runs to its end: D never becomes healthy, so it goes back
#         to C with the database as it was before D's database update (C's
#         schema revision), C serves again, and the attempt is recorded
#         rolled-back with an error report; the inference node stays connected;
#   6. the control plane is kept running: Docker restarts and it comes back
#      without a person, a removed container comes back, and after
#      onprem-ai-ctl stop it stays stopped across a restart of Docker until
#      onprem-ai-ctl start;
#   7. a catalog is pushed and cloned with git.
#
# A is built first; B, C and D are then built at the same time. They share one
# Go module and build cache and Docker's build cache, which A filled, so B, C
# and D rebuild only what differs from A.
#
# The built-once images the compose file names (release/built-once-images.txt)
# are the same in every release built here. Each is the image a release shipped:
# pulled without credentials from PUBLISHED_REGISTRY (publish.yml builds it there
# once per source and Dockerfile), by the same tag
# (release/built-once-images.sh tag). One no release has built yet (a changed pin
# or Dockerfile) is built from its pinned commit (the catalog git server's image
# takes about 25 minutes). The on-demand ones (the load generators) are in no
# compose file, so this test neither copies nor builds them.
#
# --- behind-an-outbound-proxy ---------------------------------------------------
#
# Two machines without internet access, behind a proxy that inspects TLS and
# asks for a sign-in: the control plane and an inference node, installed with
# the commands a customer runs and the three steps of the guide "Outbound
# proxy", then updated from A to B. release/e2e/outbound-proxy/steps.sh.
#
#   E2E_KEEP_MACHINES        1: keep the machines and the proxy after a failure
#
# --- on-rocky-linux-with-podman -------------------------------------------------
#
# A virtual machine of Rocky Linux 10.3 (KVM, from Rocky Linux's own cloud image)
# with SELinux enforcing, firewalld on and Podman as the container engine: both
# planes installed with the one-line install, a firewalld reload, a relabel of the
# machine with every container restarted, an update of both planes from A to B, a
# broken D that goes back to B, and no SELinux denial at any step.
# release/e2e/rocky-linux/steps.sh.
#
#   E2E_KEEP_MACHINES        1: keep the machine after a failure
#
# Needs: bash, curl, jq, docker; for fresh-install also docker buildx, go (the
# version go.mod pins), gcc, and about 20 GB of disk; for on-rocky-linux-with-podman
# also /dev/kvm, ssh and the same builds.

set -Eeuo pipefail

# Which of the two ways this run tests.
WAY="${1:-fresh-install}"
case "$WAY" in
  fresh-install | update-from-promoted-release | behind-an-outbound-proxy | on-rocky-linux-with-podman) ;;
  *)
    printf 'Usage: run-machine-e2e.sh [fresh-install | update-from-promoted-release | behind-an-outbound-proxy | on-rocky-linux-with-podman]\n' >&2
    exit 2
    ;;
esac

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK="$(mktemp -d)"
# The scratch services listen on the machine's own address, as the real ones
# are reached by an address every container on the machine can dial: 127.0.0.1
# inside a container is the container itself.
MACHINE_ADDRESS="$(hostname -I | awk '{print $1}')"
REGISTRY_PORT=5000
# The registry by 127.0.0.1 on the machine (Docker pulls from a loopback
# registry over plain HTTP without configuration); only the machine's Docker
# daemon pulls, never a container.
REGISTRY_HOST="127.0.0.1:$REGISTRY_PORT"
# The registry as the releases built here name it. Behind the outbound proxy it is
# the published one's name, for which the proxy answers with the scratch registry.
NAMED_REGISTRY="$REGISTRY_HOST"
# Where the releases' images are published (publish.yml's REGISTRY), the
# control plane's image path in it. Its images are pulled without credentials.
PUBLISHED_REGISTRY="platform.registry.onprem.ai/platform/control-plane"
# The release server customers install from and ask for their next update.
PUBLISHED_RELEASE_SERVER="https://get.onprem.ai"
DISTRIBUTION_PORT=8099
DISTRIBUTION_URL="http://$MACHINE_ADDRESS:$DISTRIBUTION_PORT"
INSTALL_DIRECTORY=/opt/onprem-ai/control-plane
# The data folder: the generated settings, secrets, certificate files and
# state, and the compose project's directory.
DATA_DIRECTORY=/var/lib/onprem-ai/control-plane
# Other ports than the defaults: this tests the settings, and some of GitHub's runners have
# a program of their own on port 443 (https://github.com/actions/runner-images/issues/15496).
# behind-an-outbound-proxy installs with the default ports.
API_PORT=8443
NODE_CONNECT_PORT=9443
ADMIN_PORT=4443
PORT_OPTIONS=(--api-https-port "$API_PORT" --node-connect-https-port "$NODE_CONNECT_PORT" --admin-https-port "$ADMIN_PORT")
CONTROL_PLANE_URL="https://127.0.0.1:$ADMIN_PORT"
COOKIES="$WORK/cookies"

RELEASE_A="9.9.0-rc.1"
RELEASE_B="9.9.0-rc.2"
RELEASE_C="9.9.0-rc.3"
RELEASE_D="9.9.0-rc.4"
# The schema revision and the table release D's database update adds.
E2E_BROKEN_REVISION="9999_e2e_broken_release"
E2E_BROKEN_TABLE="e2e_broken_release_probe"
if [[ "$WAY" == behind-an-outbound-proxy ]]; then
  NAMED_REGISTRY="${PUBLISHED_REGISTRY%%/*}"
  API_PORT=443
  NODE_CONNECT_PORT=443
  CONTROL_PLANE_URL="https://198.51.100.10:3443"
fi

log() { printf '\n==> %s\n' "$*"; }

# What a failure leaves for the reader: every unit's and service's log that
# could say why.
diagnose() {
  printf '\n---- diagnostics ----\n' >&2
  printf '\n---- who starts containers: the onprem-ai-ctl processes and the container events ----\n' >&2
  ps -eo pid,ppid,lstart,args 2>/dev/null | grep -E '[o]nprem-ai-ctl|[d]ocker compose|[d]ocker-compose' >&2 || true
  sudo docker events --since 20m --until 0s --filter type=container --filter event=create --filter event=destroy \
    --format '{{.Time}} {{.Action}} {{.Actor.Attributes.name}} hash={{index .Actor.Attributes "com.docker.compose.config-hash"}}' 2>&1 | tail -n 80 >&2 || true
  printf '\n---- the backend definitions that differ, last two starts ----\n' >&2
  jq -s -c '[.[] | select(.service == "backend")] | .[-2:]' "$WORK/container-definitions.jsonl" 2>/dev/null |
    jq -r 'if length == 2 then
      (.[0] | to_entries) as $a | (.[1]) as $b |
      [$a[] | select(.key != "started" and .value != $b[.key]) | "\(.key):\n  before: \(.value)\n  after:  \($b[.key])"] | join("\n")
    else "fewer than two backend starts recorded" end' >&2 2>/dev/null || true
  printf '\n---- the update API: the last requests and the release server log ----\n' >&2
  tail -n 5 "$WORK/distribution/update-api-requests.jsonl" >&2 2>/dev/null || true
  tail -n 20 "$WORK/release-server.log" >&2 2>/dev/null || true
  sudo docker compose --project-name onprem-ai-control-plane --project-directory "$DATA_DIRECTORY" --file "$INSTALL_DIRECTORY/compose.yaml" --env-file "$DATA_DIRECTORY/config.generated.env" ps >&2 2>&1 || true
  sudo docker compose --project-name onprem-ai-control-plane --project-directory "$DATA_DIRECTORY" --file "$INSTALL_DIRECTORY/compose.yaml" --env-file "$DATA_DIRECTORY/config.generated.env" ps --all >&2 2>&1 || true
  sudo docker compose --project-name onprem-ai-control-plane --project-directory "$DATA_DIRECTORY" --file "$INSTALL_DIRECTORY/compose.yaml" --env-file "$DATA_DIRECTORY/config.generated.env" \
    logs --tail 60 backend api-gateway update-sidecar trusted-certificate-authorities-bundle-writer edge-certificate-writer \
    machine-address-detector inference-node-transport-endpoint edge >&2 2>&1 || true
  # Why a container is not healthy, in its own health check's words: Docker
  # keeps the last answers of each check.
  printf '\n---- health checks that do not pass ----\n' >&2
  local container
  for container in $(sudo docker ps --all --filter label=com.docker.compose.project=onprem-ai-control-plane --format '{{.Names}}'); do
    sudo docker inspect "$container" --format '{{if .State.Health}}{{if ne .State.Health.Status "healthy"}}{{.Name}}: {{.State.Health.Status}}{{range .State.Health.Log}}
  exit {{.ExitCode}} at {{.End}}: {{.Output}}{{end}}{{end}}{{end}}' >&2 2>&1 || true
  done
  # Each container's configuration hash and creation time: a container the
  # keeper's start recreated after an update has a new one.
  printf '\n---- containers: created, configuration hash ----\n' >&2
  sudo docker ps --all --filter label=com.docker.compose.project=onprem-ai-control-plane \
    --format '{{.Names}} {{.CreatedAt}} {{.Label "com.docker.compose.config-hash"}}' >&2 2>&1 || true
  sudo journalctl -u onprem-ai-inference-node -u onprem-ai-container-admission-control -u onprem-ai-root-programs \
    --no-pager -n 120 >&2 2>&1 || true
  sudo curl -s --unix-socket /var/lib/onprem-ai/inference-node/diagnostics.sock http://inference-node/readyz >&2 || true
  # The control plane's own side of an update or a restart: the newest update's
  # log, its status file, and the unit that keeps the control plane running (it
  # starts and repairs services, and starts the new program after an update).
  printf '\n---- the newest control plane update ----\n' >&2
  sudo sh -c "latest=\$(ls -t $DATA_DIRECTORY/state/updates/*.log 2>/dev/null | head -1); [ -n \"\$latest\" ] && { echo \"\$latest\"; tail -n 80 \"\$latest\"; }; cat $DATA_DIRECTORY/state/update-status.json" >&2 2>&1 || true
  # What each service said when a start of an update did not become healthy,
  # kept before the rollback replaced its container: the list of the services
  # (it names the ones that were not healthy) and the end of each of their logs.
  printf '\n---- services of updates that did not become healthy ----\n' >&2
  sudo sh -c "for kept in $DATA_DIRECTORY/state/updates/*/failed-start*; do
    [ -f \"\$kept/services.txt\" ] || continue
    echo \"== \$kept\"; cat \"\$kept/services.txt\"
    for service in \$(sed -n 's/^---- \\(.*\\): the engine.s record of its container ----\$/\\1/p' \"\$kept/services.txt\"); do
      echo \"== \$kept/service-\$service.log\"; tail -n 80 \"\$kept/service-\$service.log\"
    done
  done" >&2 2>&1 || true
  printf '\n---- onprem-ai-control-plane.service ----\n' >&2
  sudo journalctl -u onprem-ai-control-plane.service --no-pager -n 120 >&2 2>&1 || true
}
fail() {
  printf '\nE2E FAILED: %s\n' "$*" >&2
  diagnose
  exit 1
}
trap 'fail "line $LINENO: $BASH_COMMAND exited $?"' ERR
if [[ "$WAY" == behind-an-outbound-proxy ]]; then
  # shellcheck source=release/e2e/outbound-proxy/steps.sh
  . "$REPO_ROOT/release/e2e/outbound-proxy/steps.sh"
  diagnose() { outbound_proxy_diagnose; }
  clean_up() {
    local status=$?
    trap - ERR
    if ((status != 0)) && [[ "${E2E_KEEP_MACHINES:-}" == 1 ]]; then
      printf 'Kept: the containers machine-e2e-* and %s\n' "$WORK" >&2
      return
    fi
    remove_company_network
    docker rm --force --volumes machine-e2e-registry >/dev/null 2>&1 || true
    [[ -z "${RELEASE_SERVER_PID:-}" ]] || kill "$RELEASE_SERVER_PID" 2>/dev/null || true
    # The proxy and the machines write as users of their own.
    docker run --rm --user 0 --entrypoint rm -v "$WORK:/work" "$MITMPROXY_IMAGE" -rf /work/proxy >/dev/null 2>&1 || true
    rm -rf "$WORK"
  }
  trap clean_up EXIT
fi
if [[ "$WAY" == on-rocky-linux-with-podman ]]; then
  # shellcheck source=release/e2e/rocky-linux/steps.sh
  . "$REPO_ROOT/release/e2e/rocky-linux/steps.sh"
  diagnose() { rocky_diagnose; }
  clean_up() {
    local status=$?
    trap - ERR
    if ((status != 0)) && [[ "${E2E_KEEP_MACHINES:-}" == 1 ]]; then
      printf 'Kept: the container %s (ssh -i %s -p %s administrator@127.0.0.1) and %s\n' "$ROCKY_CONTAINER" "$ROCKY_KEY" "$ROCKY_SSH_PORT" "$WORK" >&2
      return
    fi
    stop_rocky_machine
    docker rm --force --volumes machine-e2e-registry >/dev/null 2>&1 || true
    [[ -z "${RELEASE_SERVER_PID:-}" ]] || kill "$RELEASE_SERVER_PID" 2>/dev/null || true
    # The machine's disk was written by its container's root.
    docker run --rm --user 0 --entrypoint rm -v "$WORK:/work" machine-e2e-rocky-linux-vm -rf /work/rocky-linux >/dev/null 2>&1 || true
    rm -rf "$WORK"
  }
  trap clean_up EXIT
fi

# --- What both ways share: the control plane's API, as a browser and an operator use it ---

# Every call has a time limit. Without one, a call whose connection is taken
# but never answered (the control plane's port while Docker restarts, say)
# waits up to curl's own connection limit of 300 s, and a poll (wait_until)
# then waits far past its own deadline with nothing in the log. With the limit,
# the poll gives up on that call and asks again.
api() {
  curl -sS --insecure --connect-timeout 10 --max-time 60 -b "$COOKIES" -c "$COOKIES" \
    -H 'Content-Type: application/json' -H "Origin: $CONTROL_PLANE_URL" "$@"
}
control_plane_version() { api "$CONTROL_PLANE_URL/api/version" | jq -r .control_plane_version; }

# The inference node as the control plane lists it: its version and connection.
node_field() {
  api "$CONTROL_PLANE_URL/api/v1/inference-nodes/list" | jq -r --arg f "$1" '.inference_nodes[0][$f] // empty'
}

# wait_until <seconds> <description> <command...>: the one sanctioned poll,
# for a completion outside this process (a service the machine runs). It asks
# every 2 seconds: each question is one local API call or file read, and a
# longer pause only adds its average half to every step's time. It says how
# long the wait took, so the run's log shows where its minutes went.
wait_until() {
  local seconds="$1" description="$2"
  shift 2
  local started=$SECONDS deadline=$((SECONDS + seconds))
  until "$@"; do
    ((SECONDS < deadline)) || fail "waited $seconds s for $description"
    sleep 2
  done
  printf '    %s s for %s\n' "$((SECONDS - started))" "$description"
}

# On the release, and through the port for inference nodes; all of it from one answer.
node_connected_on() {
  api "$CONTROL_PLANE_URL/api/v1/inference-nodes/list" |
    jq -e --arg release "$1" --arg port ":$NODE_CONNECT_PORT" '.inference_nodes[0] | .connection_status == "connected" and
      .lifecycle_manager_version == $release and (.management_connection.endpoint // "" | endswith($port))' >/dev/null
}
# A request without a key is refused with 401: the API answers on its port.
api_answers() {
  local status
  status="$(curl -sSk --max-time 20 -o /dev/null -w '%{http_code}' "${CONTROL_PLANE_URL%:*}:$API_PORT/v1/models")" && [[ "$status" == 401 ]]
}

compose_on_machine() {
  sudo docker compose --project-name onprem-ai-control-plane --project-directory "$DATA_DIRECTORY" --file "$INSTALL_DIRECTORY/compose.yaml" --env-file "$DATA_DIRECTORY/config.generated.env" "$@"
}

# The control plane's images this machine holds, each as repository@digest.
images_on_machine() {
  sudo docker image ls --digests --format '{{.Repository}}@{{.Digest}}' | grep -F /platform/control-plane/ | sort -u
}

# first_administrator <release> <channel>: the first administrator is created
# and signs in, the control plane reports the release, and its offer follows
# the channel. Every answer is checked: a setup step that was refused fails
# here with the control plane's own reason, not three steps later.
first_administrator() {
  local release="$1" channel="$2" answer
  answer="$(api -X POST "$CONTROL_PLANE_URL/api/auth/setup" -w '\n%{http_code}' \
    -d '{"username":"___probe___admin","password":"___probe___Passw0rd!long"}')"
  [[ "${answer##*$'\n'}" == 201 ]] || fail "creating the first administrator answered: $answer"
  answer="$(api -X POST "$CONTROL_PLANE_URL/api/auth/login" -w '\n%{http_code}' \
    -d '{"username":"___probe___admin","password":"___probe___Passw0rd!long"}')"
  [[ "${answer##*$'\n'}" == 200 ]] || fail "signing in answered: $answer"
  [[ "$(control_plane_version)" == "$release" ]] || fail "the control plane reports $(control_plane_version), not $release"
  answer="$(api -X PUT "$CONTROL_PLANE_URL/api/config/system" \
    -d "$(jq -cn --arg channel "$channel" '{timezone: "UTC", software_update_channel: $channel}')")"
  jq -e --arg channel "$channel" '.software_update_channel == $channel' >/dev/null <<<"$answer" ||
    fail "setting the software update channel to $channel answered: $answer"
}

# take_offered_update <release> [<outcome> <serving release>]: the control plane
# must offer exactly this release as its next step, which is the release
# server's answer. The request then confirms the offered release; it is the
# only way a release is named to the control plane. Waits until the attempt
# ends with the outcome (healthy by default) and the control plane serves the
# release named (the offered one by default). Sets LAST_REQUEST_ID.
take_offered_update() {
  local release="$1" want_outcome="${2:-healthy}" want_serving="${3:-$1}"
  local offer request_id
  offer="$(api "$CONTROL_PLANE_URL/api/v1/control-plane/software-updates/status")"
  [[ "$(jq -r .offered.version <<<"$offer")" == "$release" ]] ||
    fail "the control plane offers $(jq -c .offered <<<"$offer"), not $release; why: $(jq -r '.offer_unavailable_reason // .detail // .' <<<"$offer")"
  request_id="$(api -X POST "$CONTROL_PLANE_URL/api/v1/control-plane/request-software-update" \
    -d "$(jq -c '{version: .offered.version, manifest_sha256: .offered.manifest_sha256}' <<<"$offer")" |
    jq -r '.control_plane_software_update_request_id // error("the request was refused: \(.)")')"
  control_plane_ended() {
    local outcome
    outcome="$(api "$CONTROL_PLANE_URL/api/v1/control-plane/software-updates/status" 2>/dev/null |
      jq -r --arg id "$request_id" '.attempts[]? | select(.control_plane_software_update_request_id == $id) | .outcome // empty')" || return 1
    [[ -n "$outcome" ]] || return 1
    [[ "$outcome" == "$want_outcome" ]] || fail "the update to $release ended $outcome, not $want_outcome"
    [[ "$(control_plane_version)" == "$want_serving" ]]
  }
  wait_until 900 "the update to $release to end $want_outcome with $want_serving serving" control_plane_ended
  LAST_REQUEST_ID="$request_id"
}

update_node() {
  local release="$1" offer manifest_sha
  offer="$(api "$CONTROL_PLANE_URL/api/v1/inference-nodes/software-updates/available?inference_node_id=$(node_field inference_node_id)")"
  [[ "$(jq -r .version <<<"$offer")" == "$release" ]] ||
    fail "the inference nodes are offered $(jq -c . <<<"$offer"), not $release"
  manifest_sha="$(jq -r .manifest_sha256 <<<"$offer")"
  api -X POST "$CONTROL_PLANE_URL/api/v1/inference-nodes/request-software-update" \
    -d "$(jq -cn --arg id "$(node_field inference_node_id)" --arg v "$release" --arg m "$manifest_sha" \
      '{inference_node_id: $id, version: $v, manifest_sha256: $m}')" >/dev/null
  wait_until 600 "the inference node to reconnect on $release through port $NODE_CONNECT_PORT" node_connected_on "$release"
  wait_until 60 "the API to answer on port $API_PORT" api_answers
}

root_record() { sudo jq -r '.release // empty' /var/lib/onprem-ai/root-programs.json 2>/dev/null || true; }
proxy_digest() { sudo sha256sum /opt/onprem-ai/libexec/container-admission-control | cut -d' ' -f1; }

# store_error_report <release>: a stored file an update must carry: an error
# report with a file of its own, whose package lives in the object storage of
# the release that wrote it. Sets STORED_REPORT_ID and STORED_REPORT_TEXT.
store_error_report() {
  local answer
  STORED_REPORT_ID="$(python3 -c 'import uuid; print(uuid.uuid4())')"
  STORED_REPORT_TEXT="___probe___ written by $1, $(date -u +%FT%TZ)"
  answer="$(api -X POST "$CONTROL_PLANE_URL/api/v1/error-reports/submit" -w '\n%{http_code}' -d "$(jq -cn \
    --arg id "$STORED_REPORT_ID" --arg text "$STORED_REPORT_TEXT" --arg at "$(date -u +%FT%TZ)" '{
      error_report_id: $id, plane: "ERROR_REPORT_PLANE_CLI_CTL", occurred_at: $at, last_occurred_at: $at,
      occurrence_count: 1, domain: "___probe___", operation: "___probe___ e2e", error_code: "___probe___-stored-file",
      error_message: "___probe___ a stored file the update must carry", error_context: {},
      exception_class_name: "", source_file: "", source_function: "", source_line: 0, involved_object_ids: {},
      files: [{name: "stored-file.txt", description: "___probe___", text: $text}]}')")"
  [[ "${answer##*$'\n'}" == 200 || "${answer##*$'\n'}" == 201 ]] || fail "storing an error report with a file answered: $answer"
}
# stored_error_report_is_intact <release that stored it> <release updated to>
stored_error_report_is_intact() {
  local package="$WORK/stored-report.zip"
  api -o "$package" "$CONTROL_PLANE_URL/api/v1/error-reports/download-package?error_report_id=$STORED_REPORT_ID" ||
    fail "the error report $1 stored cannot be downloaded after the update to $2"
  [[ "$(unzip -p "$package" stored-file.txt 2>/dev/null)" == "$STORED_REPORT_TEXT" ]] ||
    fail "the error report's file did not survive the update from $1 to $2; the package holds: $(unzip -l "$package" 2>&1 | tail -n +2 | head -20)"
}
catalog_profiles() {
  api "$CONTROL_PLANE_URL/api/v1/model-catalog/catalogs/list" | jq '[.model_catalogs[]? | .deploy_profile_count // 0] | add // 0'
}

# keeper_keeps_running <release>: the control plane is kept running, on Docker.
# A runner cannot reboot itself, so the parts a reboot exercises are tested one
# by one: the container engine stops and starts again (the keeper must survive
# it, and the control plane must come back without a person), a removed
# container comes back, and onprem-ai-ctl stop holds across the engine's
# restart until onprem-ai-ctl start.
keeper_keeps_running() {
  local release="$1" stopped_at stopped_status
  log "The control plane is kept running: an engine restart, a removed container, stop and start"
  systemctl is-enabled --quiet onprem-ai-control-plane.service && systemctl is-active --quiet onprem-ai-control-plane.service ||
    fail "the unit that keeps the control plane running is not enabled and running after the install: $(systemctl status onprem-ai-control-plane.service --no-pager 2>&1 | tail -5)"
  control_plane_serves() { [[ "$(control_plane_version 2>/dev/null)" == "$release" ]]; }
  local restart_started=$SECONDS
  sudo systemctl restart docker
  printf '    %s s for Docker to restart\n' "$((SECONDS - restart_started))"
  wait_until 300 "the control plane to serve again after Docker restarted" control_plane_serves
  systemctl is-active --quiet onprem-ai-control-plane.service ||
    fail "the unit that keeps the control plane running stopped with Docker and did not come back: $(journalctl -u onprem-ai-control-plane.service --no-pager | tail -10)"
  compose_on_machine rm -fsv edge >/dev/null 2>&1 || sudo docker rm -f onprem-ai-control-plane-edge-1 >/dev/null
  wait_until 180 "the removed edge container to be started again" control_plane_serves
  sudo onprem-ai-ctl stop || fail "onprem-ai-ctl stop failed"
  stopped_at="$(date +%s)"
  restart_started=$SECONDS
  sudo systemctl restart docker
  printf '    %s s for Docker to restart\n' "$((SECONDS - restart_started))"
  # The keeper's record names each round it made; one round after Docker came
  # back that found the operator's stop is what this waits for, then the control
  # plane must still be down.
  keeper_round_after_stop() {
    local round
    round="$(sudo jq -r '.last_round // empty' "$DATA_DIRECTORY/state/keeper.json" 2>/dev/null)" || return 1
    [[ -n "$round" ]] && (($(date -d "$round" +%s) > stopped_at + 5)) &&
      [[ "$(sudo jq -r .activity "$DATA_DIRECTORY/state/keeper.json")" == "stopped by an operator" ]]
  }
  wait_until 180 "a keeper round after the restart of Docker that found the operator's stop" keeper_round_after_stop
  ! control_plane_serves || fail "the control plane started again after onprem-ai-ctl stop and a restart of Docker"
  # status exits 1 while the plane is stopped, and the whole output is read
  # before it is searched (grep -q closing the pipe early would end status
  # with SIGPIPE).
  stopped_status="$(sudo onprem-ai-ctl status 2>&1 || true)"
  grep -q "stopped by onprem-ai-ctl stop" <<<"$stopped_status" || fail "status does not name the operator's stop: $stopped_status"
  sudo onprem-ai-ctl start || fail "onprem-ai-ctl start failed"
  control_plane_serves || fail "the control plane does not serve after onprem-ai-ctl start"
}

# --- The update from the newest promoted release to the published candidate ----

# published_file <release> <component> <file>: one file of a published release,
# downloaded from the release server and checked against the sha256 its
# manifest names. Prints where it is.
published_file() {
  local release="$1" component="$2" file="$3" sha
  local path="$WORK/published-$release/$component/$file"
  mkdir -p "$(dirname "$path")"
  sha="$(jq -r --arg c "$component" --arg f "$file" '.files[] | select(.component == $c and .file == $f) | .sha256' "$WORK/published-$release/manifest.json")"
  [[ -n "$sha" ]] || fail "the manifest of $release names no file $file of $component"
  curl -fsSL -o "$path" "$PUBLISHED_RELEASE_SERVER/v1/downloads/platform/components/$component/v$release/$file" ||
    fail "$file of $component $release could not be downloaded from $PUBLISHED_RELEASE_SERVER"
  [[ "$(sha256sum "$path" | cut -d' ' -f1)" == "$sha" ]] ||
    fail "$file of $component $release from $PUBLISHED_RELEASE_SERVER does not have the sha256 its manifest names ($sha)"
  printf '%s' "$path"
}

# machine_runs_published_release <release>: what runs is what was published.
# The compose file has the bytes the release's manifest names, and each image
# that file names is on the machine under the published registry's name with
# the manifest's digest. The update-job's image is left out: no service runs
# it, and a machine pulls it only for an update started from the control plane.
machine_runs_published_release() {
  local release="$1" manifest="$WORK/published-$1/manifest.json" compose_sha checked=0 component reference digest
  mkdir -p "$WORK/published-$release"
  curl -fsSL -o "$manifest" "$PUBLISHED_RELEASE_SERVER/v1/downloads/platform/releases/v$release/manifest.json" ||
    fail "the manifest of $release could not be read from $PUBLISHED_RELEASE_SERVER"
  [[ "$(jq -r .release "$manifest")" == "$release" ]] ||
    fail "the manifest $PUBLISHED_RELEASE_SERVER serves for $release names the release $(jq -r .release "$manifest")"
  compose_sha="$(jq -r '.files[] | select(.component == "control-plane" and .file == "compose.yaml") | .sha256' "$manifest")"
  [[ "$(sudo sha256sum "$INSTALL_DIRECTORY/compose.yaml" | cut -d' ' -f1)" == "$compose_sha" ]] ||
    fail "the compose file in $INSTALL_DIRECTORY is not the one $release published (sha256 $compose_sha)"
  while IFS=$'\t' read -r component reference digest; do
    sudo grep -qF "@$digest" "$INSTALL_DIRECTORY/compose.yaml" || continue
    [[ "$reference" == "$PUBLISHED_REGISTRY/"* ]] ||
      fail "the manifest of $release names the $component image as $reference, which is not in $PUBLISHED_REGISTRY"
    images_on_machine | grep -qxF "${reference%:*}@$digest" ||
      fail "the machine does not hold the published $component image of $release, ${reference%:*}@$digest. It holds: $(images_on_machine | tr '\n' ' ')"
    checked=$((checked + 1))
  done < <(jq -r '.images[] | select(.component != "update-job") | [.component, .reference, .digest] | @tsv' "$manifest")
  ((checked > 0)) || fail "the compose file of $release names no image of its manifest"
  printf '    the machine runs the published compose file of %s and %s of its published images\n' "$release" "$checked"
}

# wait_for_publication <candidate> <channel> <minutes>: with 0 minutes, nothing
# to wait for (the candidate was published before the run started). Otherwise
# waits until the release server names the candidate as the newest release of
# the channel, asked the way a fresh install asks (its update API, with no
# installed release). The publish workflow uploads a release's pointers last,
# so that answer means every file of the candidate is published. It only
# decides when step 2 starts: what the control plane is offered is asserted
# there, as before, and an offer of another release still fails the run.
wait_for_publication() {
  local candidate="$1" channel="$2" minutes="$3" answer="" newest="" started=$SECONDS
  [[ "$minutes" =~ ^[0-9]+$ ]] ||
    fail "E2E_WAIT_FOR_PUBLICATION_MINUTES is '$minutes': write a whole number of minutes, or 0 when the candidate is published before the run"
  ((minutes > 0)) || return 0
  log "Waiting up to $minutes minutes for $PUBLISHED_RELEASE_SERVER to name $candidate as the newest release of the channel $channel"
  local deadline=$((SECONDS + minutes * 60))
  while :; do
    answer="$(curl -sS --connect-timeout 10 --max-time 60 -X POST -H 'Content-Type: application/json' -w '\n%{http_code}' \
      -d "$(jq -cn --arg channel "$channel" '{channel: $channel, control_planes: [{operating_system: "linux", architecture: "amd64"}]}')" \
      "$PUBLISHED_RELEASE_SERVER/v1/updates/get-next-update" 2>&1)" || true
    if [[ "${answer##*$'\n'}" == 200 ]]; then
      newest="$(jq -r '.newest_release // empty' <<<"${answer%$'\n'*}" 2>/dev/null)" || newest=""
      [[ "$newest" != "$candidate" ]] || break
    fi
    ((SECONDS < deadline)) ||
      fail "waited $minutes minutes for $PUBLISHED_RELEASE_SERVER to publish $candidate: its update API (POST /v1/updates/get-next-update, channel $channel) still names ${newest:-no release} as the newest release. Its last answer: $answer. Did the publish run's upload job finish?"
    sleep 15
  done
  printf '    %s s for %s to be published\n' "$((SECONDS - started))" "$candidate"
}

# The whole way. Nothing is built, and no scratch release server or registry
# runs: the starting release and the candidate are the published ones, the
# control plane asks the release server customers ask, and that server names
# the next step.
update_from_promoted_release() {
  local candidate="${E2E_CANDIDATE:-}" channel="${E2E_CHANNEL:-rc}" started_with="${E2E_UPDATE_STARTED_WITH:-api}"
  local starting_release="${E2E_STARTING_RELEASE:-}" answer offered update_started_at keeper_lines attempt unhealthy
  [[ -n "$candidate" ]] ||
    fail "the update from the newest promoted release needs E2E_CANDIDATE, the published release the release server must offer (for example 5.9.0-rc.1)"
  case "$started_with" in
    api) ;;
    # onprem-ai-ctl update asks in the channel of the installed release, so a
    # promoted release never gets a release candidate from it.
    command) [[ "$channel" == stable ]] ||
      fail "E2E_UPDATE_STARTED_WITH=command goes only with E2E_CHANNEL=stable: sudo onprem-ai-ctl update asks in the channel of the installed release, and a promoted release is in the stable channel" ;;
    *) fail "E2E_UPDATE_STARTED_WITH is '$started_with': write api or command" ;;
  esac
  [[ "${E2E_WAIT_FOR_PUBLICATION_MINUTES:-0}" =~ ^[0-9]+$ ]] ||
    fail "E2E_WAIT_FOR_PUBLICATION_MINUTES is '${E2E_WAIT_FOR_PUBLICATION_MINUTES}': write a whole number of minutes, or 0 when the candidate is published before the run"

  if [[ -z "$starting_release" ]]; then
    # Only the release server knows which release is the newest promoted one
    # (docs/architecture/updates.md): it is asked, never derived from a tag.
    log "The newest promoted release, as $PUBLISHED_RELEASE_SERVER names it"
    answer="$(curl -sS -X POST -H 'Content-Type: application/json' -w '\n%{http_code}' \
      -d '{"channel":"stable","control_planes":[{"operating_system":"linux","architecture":"amd64"}]}' \
      "$PUBLISHED_RELEASE_SERVER/v1/updates/get-next-update")" ||
      fail "the update API of $PUBLISHED_RELEASE_SERVER could not be reached: $answer"
    [[ "${answer##*$'\n'}" == 200 ]] || fail "the update API of $PUBLISHED_RELEASE_SERVER answered: $answer"
    starting_release="$(jq -r '.newest_release // empty' <<<"${answer%$'\n'*}")"
    [[ -n "$starting_release" ]] || fail "the update API of $PUBLISHED_RELEASE_SERVER names no newest promoted release: $answer"
  fi
  [[ "$starting_release" != "$candidate" ]] ||
    fail "the starting release and the candidate are both $candidate: there is no update to test"
  printf '    starting release: %s; candidate: %s; channel: %s; the update is started with: %s\n' \
    "$starting_release" "$candidate" "$channel" "$started_with"

  log "1. The published install script of $starting_release, piped into sudo sh, installs it for both planes from $PUBLISHED_RELEASE_SERVER"
  # The release's own copy of the install script, which names its release: no
  # option names a release or a source, so everything comes from where a
  # customer's install takes it.
  # Before 5.10.9 the ports were part of the addresses, and inference nodes had no port of
  # their own (release/install.sh, takes_the_options_before_5_10_9).
  case "$starting_release" in
    [0-4].* | 5.[0-9].* | 5.10.[0-8] | 5.10.[0-8]-*)
      NODE_CONNECT_PORT="$API_PORT"
      PORT_OPTIONS=(--control-plane-gateway-address "$MACHINE_ADDRESS:$API_PORT" --control-plane-admin-address "$MACHINE_ADDRESS:$ADMIN_PORT")
      ;;
  esac
  curl -fsSL "$PUBLISHED_RELEASE_SERVER/platform/v$starting_release" | sudo sh -s -- "${PORT_OPTIONS[@]}" ||
    fail "the published install of $starting_release did not finish"
  systemctl is-active --quiet onprem-ai-inference-node ||
    fail "the inference node service is not running after the install of $starting_release"
  machine_runs_published_release "$starting_release"
  first_administrator "$starting_release" "$channel"
  wait_until 180 "the inference node to connect on $starting_release through port $NODE_CONNECT_PORT" node_connected_on "$starting_release"
  wait_until 60 "the API to answer on port $API_PORT" api_answers
  store_error_report "$starting_release"
  # A new install fetches the official catalog from its upstream in the
  # background: the count is taken once it is there, so the update is compared
  # with a complete catalog.
  catalog_is_listed() { (($(catalog_profiles) > 0)); }
  wait_until 300 "the official catalog of $starting_release to list its deploy profiles" catalog_is_listed
  profiles_before="$(catalog_profiles)"

  wait_for_publication "$candidate" "$channel" "${E2E_WAIT_FOR_PUBLICATION_MINUTES:-0}"

  update_started_at="$(date -u '+%F %T')"
  if [[ "$started_with" == api ]]; then
    log "2. The control plane takes the update the release server offers, through its own API: it must be $candidate"
    take_offered_update "$candidate"
    attempt="$(api "$CONTROL_PLANE_URL/api/v1/control-plane/software-updates/status" |
      jq -c --arg id "$LAST_REQUEST_ID" '.attempts[] | select(.control_plane_software_update_request_id == $id)')"
    [[ "$(jq -r '.error_report_id // empty' <<<"$attempt")" == "" ]] ||
      fail "the update to $candidate ended healthy, but it wrote an error report: $attempt"
  else
    log "2. sudo onprem-ai-ctl update takes the update the release server offers: it must be $candidate"
    offered="$(sudo onprem-ai-ctl update --dry-run --json)" || fail "sudo onprem-ai-ctl update --dry-run --json did not finish: $offered"
    [[ "$(jq -r '.next_release // empty' <<<"$offered")" == "$candidate" ]] ||
      fail "the release server offers this machine $(jq -c . <<<"$offered"), not $candidate"
    # The command takes no release: it takes the step the release server names.
    sudo onprem-ai-ctl update || fail "sudo onprem-ai-ctl update did not finish"
    [[ "$(control_plane_version)" == "$candidate" ]] ||
      fail "the control plane reports $(control_plane_version), not $candidate, after sudo onprem-ai-ctl update"
  fi

  log "3. The machine runs $candidate as published, and what $starting_release stored is still there"
  [[ "$(sudo jq -r .release "$DATA_DIRECTORY/state/installed-release/release.json")" == "$candidate" ]] ||
    fail "the installed release's record names $(sudo jq -c . "$DATA_DIRECTORY/state/installed-release/release.json" 2>&1), not $candidate"
  machine_runs_published_release "$candidate"
  # The program in place is the candidate's published one.
  local program_archive
  program_archive="$(published_file "$candidate" control-plane-cli onprem-ai-ctl-linux-amd64.tar.gz)"
  [[ "$(sudo sha256sum /opt/onprem-ai/control-plane/bin/onprem-ai-ctl | cut -d' ' -f1)" == "$(tar -xzOf "$program_archive" onprem-ai-ctl | sha256sum | cut -d' ' -f1)" ]] ||
    fail "the onprem-ai-ctl in place is not the one $candidate published"
  [[ "$(readlink /usr/local/bin/onprem-ai-ctl)" == /opt/onprem-ai/control-plane/bin/onprem-ai-ctl ]] ||
    fail "onprem-ai-ctl is not linked to the control plane's install directory"
  sudo onprem-ai-ctl doctor >/dev/null ||
    fail "onprem-ai-ctl doctor finds the machine wrong after the update to $candidate: $(sudo onprem-ai-ctl doctor 2>&1)"
  unhealthy="$(sudo docker ps --all --filter label=com.docker.compose.project=onprem-ai-control-plane --format '{{.Names}}: {{.Status}}' |
    grep -E 'unhealthy|Restarting' || true)"
  [[ -z "$unhealthy" ]] || fail "services of the control plane are not healthy after the update to $candidate: $unhealthy"
  sudo grep -q "^CONTROL_PLANE_DATA_DIRECTORY=$DATA_DIRECTORY\$" "$DATA_DIRECTORY/config.generated.env" ||
    fail "the update from $starting_release did not write config.generated.env whole: it has no line for the data folder"
  sudo test -d "$DATA_DIRECTORY/state" && sudo test -d "$DATA_DIRECTORY/secrets" ||
    fail "the data folder $DATA_DIRECTORY lacks its state or its secrets after the update to $candidate: $(sudo ls "$DATA_DIRECTORY" 2>&1 | tr '\n' ' ')"
  # The keeper of the release before runs until the new program is in place: it
  # must not start the control plane on its own while the update runs, and the
  # unit must keep the control plane running afterwards.
  keeper_lines="$(sudo journalctl -u onprem-ai-control-plane.service --since "$update_started_at" --utc --no-pager 2>&1)"
  ! grep -q "started automatically" <<<"$keeper_lines" ||
    fail "the keeper on the machine started the control plane while the update from $starting_release ran: $(grep "started automatically" <<<"$keeper_lines" | head -3)"
  stored_error_report_is_intact "$starting_release" "$candidate"
  [[ "$(catalog_profiles)" == "$profiles_before" ]] ||
    fail "the catalogs listed $profiles_before deploy profiles before the update from $starting_release and $(catalog_profiles) after it"

  log "4. The inference node updates to $candidate through the control plane"
  update_node "$candidate"
  systemctl is-active --quiet onprem-ai-inference-node || fail "the inference node service is not running on $candidate"
  # Root installs the release's root programs when their bytes differ from the
  # ones in place: either way the machine now runs the candidate's published ones.
  local node_archive
  node_archive="$(published_file "$candidate" inference-node onprem-ai-inference-node-linux-amd64.tar.gz)"
  [[ "$(proxy_digest)" == "$(tar -xzOf "$node_archive" container-admission-control | sha256sum | cut -d' ' -f1)" ]] ||
    fail "the container admission control on the machine is not the one $candidate published (root's record names '$(root_record)')"
  systemctl is-active --quiet onprem-ai-container-admission-control ||
    fail "the container admission control is not running after the update to $candidate"

  log "5. The keeper of $candidate keeps the control plane running"
  keeper_keeps_running "$candidate"
  wait_until 180 "the inference node to be connected on $candidate after the restarts" node_connected_on "$candidate"

  log "E2E PASSED: installed $starting_release on a clean machine as published, and the release server offered $candidate in the channel $channel. The control plane took the update (started with: $started_with) and runs $candidate as published; the inference node was updated through the control plane; what $starting_release stored is intact; and the control plane came back after Docker restarted and stayed stopped after onprem-ai-ctl stop."
}

if [[ "$WAY" == update-from-promoted-release ]]; then
  update_from_promoted_release
  exit 0
fi

# --- The scratch distribution service and registry ---------------------------

log "Scratch registry and distribution service"
mkdir -p "$WORK/distribution/v1/downloads/platform"
docker run -d --name machine-e2e-registry -p "127.0.0.1:$REGISTRY_PORT:5000" registry:2 >/dev/null
# The release server: the downloads and the update API, which names the release
# the test publishes next (fake-release-server.py).
python3 "$REPO_ROOT/release/e2e/fake-release-server.py" "$WORK/distribution" "$MACHINE_ADDRESS" "$DISTRIBUTION_PORT" \
  >"$WORK/release-server.log" 2>&1 &
RELEASE_SERVER_PID=$!
for _ in $(seq 1 30); do curl -fs -o /dev/null "$DISTRIBUTION_URL/v1/downloads/platform/" && break; sleep 0.2; done
# The machine's Docker pulls the control plane's images from the scratch
# registry over plain HTTP; Docker trusts 127.0.0.1 registries that way.
for _ in $(seq 1 30); do curl -fs "http://$REGISTRY_HOST/v2/" >/dev/null && break; sleep 1; done

downloads() { printf '%s/v1/downloads/platform' "$WORK/distribution"; }

# Every control plane container's definition as it starts, one JSON line each,
# so a failure shows what differed between two starts of the same service.
[[ "$WAY" == behind-an-outbound-proxy || "$WAY" == on-rocky-linux-with-podman ]] || ( trap - ERR; set +e
  sudo docker events --filter type=container --filter event=start --format '{{.Actor.ID}}' 2>/dev/null |
  while read -r container; do
    sudo docker inspect "$container" 2>/dev/null |
      jq -c '.[0] | select(.Config.Labels["com.docker.compose.project"] == "onprem-ai-control-plane") |
        {started: .State.StartedAt, service: .Config.Labels["com.docker.compose.service"],
         hash: .Config.Labels["com.docker.compose.config-hash"],
         labels: (.Config.Labels | with_entries(select(.key | startswith("com.docker.compose.project") or startswith("com.docker.compose.depends")))),
         image: .Config.Image, env: .Config.Env, cmd: .Config.Cmd, entrypoint: .Config.Entrypoint,
         mounts: [.Mounts[] | "\(.Source):\(.Destination):\(.RW)"] | sort, user: .Config.User}' >>"$WORK/container-definitions.jsonl" 2>/dev/null || true
  done ) &

# --- Building a release from this tree ---------------------------------------

# copy_published_image <component> <build tag> <scratch reference>: the built-once
# image a release shipped for this tag, pulled from
# PUBLISHED_REGISTRY into the scratch registry (linux/amd64, this machine's
# platform). Fails, saying why, when it cannot be pulled (no release built this
# pin and Dockerfile yet); the caller then builds it.
copy_published_image() {
  local component="$1" build_tag="$2" reference="$3"
  local published="$PUBLISHED_REGISTRY/$component:$build_tag" pull_output
  if ! pull_output="$(docker pull --quiet --platform linux/amd64 "$published" 2>&1)"; then
    printf '    image %s: %s could not be pulled, so it is built from source: %s\n' \
      "$component" "$published" "$pull_output"
    return 1
  fi
  docker tag "$published" "$reference"
  docker push --quiet "$reference" >/dev/null
  printf '    image %s: the published %s\n' "$component" "$published"
}

# python_distribution_version <release>: the version as Python packaging writes
# it into a dist-info directory name (9.9.0-rc.2 is 9.9.0rc2).
python_distribution_version() { printf '%s' "${1/-rc./rc}"; }

# tag_image <component> <from tag> <to tag>: the same image under another tag in
# the scratch registry: its manifest, fetched and put back byte for byte, so the
# new tag names the same digest (docker buildx imagetools create would wrap it
# in a new index with a digest of its own).
tag_image() {
  local repository="http://$REGISTRY_HOST/v2/platform/control-plane/$1/manifests"
  local accept="application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json"
  local manifest="$WORK/manifest-$1-$3.json" headers="$WORK/manifest-$1-$3.headers"
  registry_request "the read of the manifest $1:$2" "$manifest" -H "Accept: $accept" -D "$headers" "$repository/$2"
  # The last Content-Type line: a repeated request writes its headers again.
  registry_request "the write of the manifest $1:$3" "$WORK/manifest-$1-$3.answer" -X PUT \
    -H "Content-Type: $(awk 'tolower($1) == "content-type:" { type = $2 } END { print type }' "$headers" | tr -d '\r')" \
    --data-binary "@$manifest" "$repository/$3"
}

# registry_request <what> <answer file> <curl arguments...>: one request to the
# scratch registry. The variant releases read and write it at the same time, and
# it then answers a single request with HTTP 500 now and then; curl's own retry
# repeats a request that got such a transient answer (500, 502, 503, 504, 408,
# 429), which is all that is needed, so nothing here waits or loops by hand. A
# refusal that stays ends the build with the registry's answer and its last log
# lines: the status alone does not say why.
registry_request() {
  local what="$1" answer="$2" error
  shift 2
  error="$(curl -sS --fail-with-body --retry 4 --retry-delay 1 -o "$answer" "$@" 2>&1)" && return 0
  printf '    the scratch registry refused %s: %s\n    its answer: %s\n    its last log lines:\n%s\n' \
    "$what" "$error" "$(head -c 2000 "$answer" 2>/dev/null)" "$(docker logs --tail 20 machine-e2e-registry 2>&1)"
  return 1
}

# source_fingerprint <tree> <context> <dockerfile> <path>...: one checksum over
# an image's Dockerfile and the files of its build context that the build reads:
# the paths named (relative to the context; "." for all of it), test files left
# out as the images' .dockerignore files leave them out. Two trees with the same
# fingerprint build the same image.
source_fingerprint() {
  local tree="$1" context="$2" dockerfile="$3"
  shift 3
  (
    # An absolute context is a directory of its own; a relative one is in the tree.
    if [[ "$context" == /* ]]; then cd "$context"; else cd "$tree/$context"; fi
    {
      sha256sum "$tree/$dockerfile" | cut -d' ' -f1
      find "$@" -type f ! -name '*_test.go' -print0 | LC_ALL=C sort -z | xargs -0 sha256sum
    } | sha256sum | cut -d' ' -f1
  )
}

# build_release <release> [root-change|broken]: build the inference node and the
# control plane's images from a copy of this tree with the release's version
# written where release.sh writes it, and publish them with the release's
# manifest, as the publish workflow lays them out.
build_release() {
  local release="$1" root_change="${2:-}"
  local base="${release%%-*}"
  local tree="$WORK/tree-$release"
  rm -rf "$tree"
  mkdir -p "$tree"
  (
    cd "$REPO_ROOT"
    git ls-files --cached --others --exclude-standard -z |
      while IFS= read -r -d '' tracked; do [[ -e "$tracked" ]] && printf '%s\0' "$tracked"; done |
      tar --null -T - -cf -
  ) | tar -xf - -C "$tree"
  mkdir -p "$tree/planes/inference/deploy/vmagent/bin/linux-amd64"
  cp "$VMAGENT_BINARY_DIR/vmagent" "$tree/planes/inference/deploy/vmagent/bin/linux-amd64/vmagent"
  perl -pi -e "s/^version = \"[0-9.]+\"/version = \"$base\"/" "$tree/VERSION.toml"
  perl -pi -e "s/(\tStableReleaseVersion = )\"[0-9.]+\"/\$1\"$base\"/" \
    "$tree/planes/inference/lifecycle-manager/internal/version/version.go"
  perl -pi -e "s/^(const StableReleaseVersion = )\"[0-9.]+\"/\$1\"$base\"/" \
    "$tree/planes/control/ctl/internal/version/version.go"
  grep -q "^const StableReleaseVersion = \"$base\"\$" "$tree/planes/control/ctl/internal/version/version.go" ||
    fail "the version $base was not written into onprem-ai-ctl's version.go"
  # Every candidate's onprem-ai-ctl differs from the others' in its bytes (they
  # share the version number), so the checks below can tell which release's
  # program is in place: its help names the candidate.
  perl -pi -e "s/^(const usageText = \\\`onprem-ai-ctl: the onprem.ai control plane's command line)\\.\$/\$1 ($release)./" \
    "$tree/planes/control/ctl/cmd/onprem-ai-ctl/main.go"
  grep -q "command line ($release)\.\$" "$tree/planes/control/ctl/cmd/onprem-ai-ctl/main.go" ||
    fail "the candidate's name was not written into onprem-ai-ctl's help"
  perl -pi -e "s/^(version = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"\$/\$1\"$release\"/ if \$. <= 5" \
    "$tree/planes/control/backend/pyproject.toml"
  perl -0pi -e "s/(name = \"onprem-ai-control-plane\"\nversion = )\"[0-9]+\\.[0-9]+\\.[0-9]+\"/\$1\"$release\"/" \
    "$tree/planes/control/backend/uv.lock"
  if [[ "$root_change" == broken ]]; then
    # A release whose database update changes the database, as a real release's
    # does: a schema revision of its own after the tree's newest, which adds a
    # table. The release before it refuses a database at this revision, so the
    # way back must put the database back.
    local versions="$tree/planes/control/backend/migrations/versions" newest
    newest="$(comm -23 <(sed -n 's/^revision = "\(.*\)"$/\1/p' "$versions"/*.py | sort) \
      <(sed -n 's/^down_revision = "\(.*\)"$/\1/p' "$versions"/*.py | sort))"
    [[ -n "$newest" && "$newest" != *$'\n'* ]] || fail "the tree's newest schema revision is not one: '$newest'"
    cat >"$versions/9999_e2e_broken_release.py" <<MIGRATION
"""The machine e2e's broken release: a table no other release knows.

Revision ID: $E2E_BROKEN_REVISION
Revises: $newest
"""

import sqlalchemy as sa
from alembic import op

revision = "$E2E_BROKEN_REVISION"
down_revision = "$newest"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table("$E2E_BROKEN_TABLE", sa.Column("e2e_probe", sa.Text(), nullable=True))


def downgrade() -> None:
    op.drop_table("$E2E_BROKEN_TABLE")
MIGRATION
    printf '%s\n' "$newest" >"$WORK/schema-revision-before-broken"
    # A control plane that never becomes healthy: its backend runs (so the
    # update waits for it until its health check gives up, a window step 5a
    # ends the update in) but never answers its health check. The init step is the
    # same image with its own command, so it still updates the database.
    printf '\nCMD ["python", "-c", "import time; print(\\"___probe___ this release never becomes healthy\\", flush=True); time.sleep(86400)"]\n' \
      >>"$tree/planes/control/backend/Dockerfile"
  elif [[ -n "$root_change" ]]; then
    # A change to a root program's code that survives compilation: the words of
    # the proxy's start message (an unused constant would be dropped by the
    # compiler and change nothing).
    perl -pi -e "s/\"the container admission control is serving\"/\"the container admission control is serving ($release)\"/" \
      "$tree/planes/inference/container-admission-control/main.go"
    grep -q "the container admission control is serving ($release)" "$tree/planes/inference/container-admission-control/main.go" ||
      fail "the root program change for $release was not applied to the container admission control's source"
    # And a change to a unit of a service that runs as root: the update must
    # leave the release's own unit on the machine, not the running updater's.
    perl -pi -e "s/^Description=onprem.ai container admission control\$/Description=onprem.ai container admission control ($release)/" \
      "$tree/planes/inference/lifecycle-manager/internal/installer/service.go"
    grep -q "Description=onprem.ai container admission control ($release)" "$tree/planes/inference/lifecycle-manager/internal/installer/service.go" ||
      fail "the unit change for $release was not applied to the installer's source"
  fi
  # The build names the commit it was built from: the copy is a checkout of its
  # own, one commit holding the tree as it is.
  git -C "$tree" init -q
  git -C "$tree" -c user.name=___probe___ -c user.email=___probe___@example.invalid add -A
  git -C "$tree" -c user.name=___probe___ -c user.email=___probe___@example.invalid commit -q -m "___probe___ $release"

  # The inference node, as the publish workflow's build matrix builds it.
  local node_started=$SECONDS
  # The candidate's own version is compiled into its programs, as the publish
  # workflow does from the candidate's tag.
  (cd "$tree" && RELEASE_CANDIDATE_VERSION="$release" planes/inference/deploy/build.sh linux-amd64 >/dev/null)
  printf '    inference node of %s: %s s\n' "$release" "$((SECONDS - node_started))"
  local dist="$tree/planes/inference/dist/go"
  local node_dir vmagent_dir ctl_dir
  node_dir="$(downloads)/components/inference-node/v$release"
  vmagent_dir="$(downloads)/components/vmagent/v$release"
  ctl_dir="$(downloads)/components/control-plane-cli/v$release"
  mkdir -p "$node_dir" "$vmagent_dir" "$ctl_dir"
  local files='[]' component file sha size
  while IFS= read -r entry; do
    component="$(jq -r .component <<<"$entry")"
    file="$(jq -r .file <<<"$entry")"
    sha="$(jq -r .sha256 <<<"$entry")"
    cp "$dist/$file" "$(downloads)/components/$component/v$release/$file"
    size="$(stat -c%s "$dist/$file")"
    files="$(jq -c --arg c "$component" --arg f "$file" --arg s "$sha" --argjson z "$size" \
      '. + [{component: $c, target: "linux-amd64", file: $f, sha256: $s, size: $z}]' <<<"$files")"
  done < <(jq -c '.files[]' "$dist/manifest-linux-amd64.json")

  # The update-job image runs onprem-ai-ctl update-job; the help text marker
  # above only tells the placed program apart (it comes from this release's
  # download, not from the image), so the image is built from the module as it
  # is, without the marker, and is the same image in every release. Each
  # release has a context of its own: B, C and D are built at the same time.
  local update_job_context="$WORK/update-job-context-$release"
  rm -rf "$update_job_context"
  mkdir -p "$update_job_context/planes/control"
  cp -a "$tree/planes/control/ctl" "$update_job_context/planes/control/ctl"
  # The container admission control's module, whole: the image's ignore file,
  # copied beside it, names the packages onprem-ai-ctl imports, so no second
  # list here can miss one.
  mkdir -p "$update_job_context/planes/inference"
  cp -a "$tree/planes/inference/container-admission-control" "$update_job_context/planes/inference/container-admission-control"
  cp "$tree/planes/control/update-job/Dockerfile.dockerignore" "$update_job_context/.dockerignore"
  perl -pi -e "s/^(const usageText = \\\`onprem-ai-ctl: the onprem.ai control plane's command line) \\(\Q$release\E\\)\\.\$/\$1./" \
    "$update_job_context/planes/control/ctl/cmd/onprem-ai-ctl/main.go"
  grep -q "^const usageText = \`onprem-ai-ctl: the onprem.ai control plane's command line\.\$" \
    "$update_job_context/planes/control/ctl/cmd/onprem-ai-ctl/main.go" ||
    fail "the release marker could not be taken out of the update-job's onprem-ai-ctl help"

  # The control plane's images, one per component, by digest.
  local images='[]' spec context dockerfile
  # component | build context | Dockerfile | what decides the image's bytes: the
  # build context, or, for a Go program, the module files and the packages it
  # compiles (go list -deps; the machine address detector compiles neither the
  # version nor the help text the releases change).
  for spec in \
    "backend|.|planes/control/backend/Dockerfile|planes/control/backend docs/guides docs/concepts docs/reference" \
    "frontend|planes/control/frontend|planes/control/frontend/Dockerfile|." \
    "api-gateway|planes/control/api-gateway|planes/control/api-gateway/Dockerfile|." \
    "update-sidecar|planes/control/update-sidecar|planes/control/update-sidecar/Dockerfile|." \
    "update-job|$update_job_context|planes/control/update-job/Dockerfile|planes" \
    "container-admission-control|planes/inference/container-admission-control|planes/inference/container-admission-control/Dockerfile|." \
    "inference-node-transport-endpoint|.|planes/control/inference-node-transport-endpoint/Dockerfile|contracts/transport/go planes/control/inference-node-transport-endpoint" \
    "machine-address-detector|.|planes/control/machine-address-detector/Dockerfile|planes/control/ctl/go.mod planes/control/ctl/go.sum planes/control/ctl/cmd/machine-address-detector planes/control/ctl/internal planes/inference/container-admission-control" \
    "directory-preparation|.|planes/control/directory-preparation/Dockerfile|planes/inference/directory-preparation planes/inference/container-admission-control planes/control/deploy/directory-preparation.list"; do
    local reads
    IFS='|' read -r component context dockerfile reads <<<"$spec"
    local reference="$REGISTRY_HOST/platform/control-plane/$component:v$release"
    local image_started=$SECONDS
    # An image whose Dockerfile and build context hold the same bytes as A's
    # is A's image: it is tagged for this release, not built again (a rebuild
    # of the same bytes would be the same image, only slower). An image whose
    # source differs (a version string, a help text, a changed line) is built.
    local fingerprint
    # shellcheck disable=SC2086 # reads is a list of paths without spaces
    fingerprint="$(source_fingerprint "$tree" "$context" "$dockerfile" $reads)"
    if [[ "$component" == backend && "$release" != "$RELEASE_A" && "$root_change" != broken ]]; then
      # B and C differ from A's backend only in their version (D's Dockerfile
      # changes, so D is built): A's image with the version stamped in.
      docker buildx build --quiet --provenance=false --platform linux/amd64 --push \
        --build-arg "BASE=$REGISTRY_HOST/platform/control-plane/backend:v$RELEASE_A" \
        --build-arg "FROM_VERSION=$RELEASE_A" --build-arg "FROM_DIST=$(python_distribution_version "$RELEASE_A")" \
        --build-arg "TO_VERSION=$release" --build-arg "TO_DIST=$(python_distribution_version "$release")" \
        -t "$reference" "$REPO_ROOT/release/e2e/backend-version" >/dev/null
      printf '    image %s of %s: %s s (%s with the version stamped in)\n' \
        "$component" "$release" "$((SECONDS - image_started))" "$RELEASE_A"
    elif [[ "$release" != "$RELEASE_A" && "$fingerprint" == "$(cat "$WORK/fingerprint-$component" 2>/dev/null)" ]]; then
      tag_image "$component" "v$RELEASE_A" "v$release"
      printf '    image %s of %s: %s s (the same source as %s, tagged)\n' \
        "$component" "$release" "$((SECONDS - image_started))" "$RELEASE_A"
    else
      docker buildx build --quiet --provenance=false --platform linux/amd64 --push \
        -f "$tree/$dockerfile" -t "$reference" "$([[ "$context" == /* ]] && echo "$context" || echo "$tree/$context")" >/dev/null
      printf '    image %s of %s: %s s\n' "$component" "$release" "$((SECONDS - image_started))"
      [[ "$release" != "$RELEASE_A" ]] || printf '%s\n' "$fingerprint" >"$WORK/fingerprint-$component"
    fi
    local digest
    digest="$(docker buildx imagetools inspect "$reference" --format '{{json .Manifest}}' | jq -r .digest)"
    images="$(jq -c --arg c "$component" --arg r "${reference/#"$REGISTRY_HOST"/$NAMED_REGISTRY}" --arg d "$digest" \
      '. + [{component: $c, reference: $r, digest: $d}]' <<<"$images")"
  done
  # The built-once images the tree's compose file names (release/built-once-images.txt,
  # not the on-demand ones): once for this run, as the publish workflow builds them
  # once per source, and the same digest for every release. The image a release
  # shipped for this tag (PUBLISHED_REGISTRY), built from the pinned commit when there
  # is none.
  if [[ -f "$tree/release/built-once-images.txt" ]]; then
    # The copies started before A's build (prefetch_built_once_images) end
    # first, so the loop below finds their images in the scratch registry. Only
    # A waits for them: B, C and D are built after A.
    if [[ -n "${BUILT_ONCE_PREFETCH_PID:-}" ]]; then
      wait "$BUILT_ONCE_PREFETCH_PID"
      BUILT_ONCE_PREFETCH_PID=""
      sed 's/^/  (copied while the images built) /' "$WORK/built-once-prefetch.log"
    fi
    local source commit built_once_dockerfile build_args
    while IFS= read -r component; do
      source="$("$tree/release/built-once-images.sh" field "$component" source)"
      commit="$("$tree/release/built-once-images.sh" field "$component" pin)"
      built_once_dockerfile="$("$tree/release/built-once-images.sh" field "$component" dockerfile)"
      build_args="$("$tree/release/built-once-images.sh" field "$component" build-arguments)"
      [[ "$source" != this-repository ]] ||
        fail "$component is a built-once image of this repository in the compose file; build_release builds only upstream ones"
      local build_tag
      build_tag="$("$tree/release/built-once-images.sh" tag "$component")"
      local reference="$REGISTRY_HOST/platform/control-plane/$component:$build_tag"
      local image_started=$SECONDS
      if ! docker buildx imagetools inspect "$reference" >/dev/null 2>&1 &&
         ! copy_published_image "$component" "$build_tag" "$reference"; then
        local source_tree="$WORK/built-once-$component"
        rm -rf "$source_tree"
        git init -q "$source_tree"
        git -C "$source_tree" fetch -q --depth 1 "$source" "$commit"
        git -C "$source_tree" checkout -q FETCH_HEAD
        local arguments=() argument
        for argument in $build_args; do arguments+=(--build-arg "$argument"); done
        docker buildx build --quiet --provenance=false --platform linux/amd64 --push "${arguments[@]}" \
          --build-context "walgit=$source_tree" -f "$tree/$built_once_dockerfile" -t "$reference" \
          "$(dirname "$tree/$built_once_dockerfile")" >/dev/null
        rm -rf "$source_tree"
      fi
      printf '    image %s of %s: %s s (built once, %s)\n' "$component" "$release" "$((SECONDS - image_started))" "${commit:0:8}"
      local digest
      digest="$(docker buildx imagetools inspect "$reference" --format '{{json .Manifest}}' | jq -r .digest)"
      images="$(jq -c --arg c "$component" --arg r "${reference/#"$REGISTRY_HOST"/$NAMED_REGISTRY}" --arg d "$digest" \
        '. + [{component: $c, reference: $r, digest: $d}]' <<<"$images")"
    done < <("$tree/release/built-once-images.sh" components --in-compose)
  fi
  printf '%s\n' "$images" >"$WORK/images-$release.json"
  printf '    images of %s: %s\n' "$release" "$(jq -c '[.[] | {(.component): .digest[7:19]}] | add' <<<"$images")"
  local control_plane_dir="$(downloads)/components/control-plane/v$release"
  mkdir -p "$control_plane_dir"
  "$tree/planes/control/deploy/render-compose.sh" --images "$WORK/images-$release.json" \
    --output "$control_plane_dir/compose.yaml" >/dev/null
  sha="$(sha256sum "$control_plane_dir/compose.yaml" | cut -d' ' -f1)"
  size="$(stat -c%s "$control_plane_dir/compose.yaml")"
  files="$(jq -c --arg f compose.yaml --arg s "$sha" --argjson z "$size" \
    '. + [{component: "control-plane", target: "compose", file: $f, sha256: $s, size: $z}]' <<<"$files")"

  local release_dir="$(downloads)/releases/v$release"
  mkdir -p "$release_dir"
  jq -n --arg release "$release" --arg version "$base" --arg revision "$(git -C "$REPO_ROOT" rev-parse HEAD)" \
    --arg vmagent "$(jq -r .vmagent_version "$dist/manifest-linux-amd64.json")" \
    --arg go "$(jq -r .go_version "$dist/manifest-linux-amd64.json")" \
    --argjson files "$files" --argjson images "$images" \
    '{release: $release, version: $version, tag: ("v" + $release), revision: $revision,
      vmagent_version: $vmagent, go_version: $go, built_at: (now | todate),
      files: $files, images: $images}' >"$release_dir/manifest.json"
  (cd "$release_dir" && sha256sum manifest.json >manifest.json.sha256)
  # The root programs this release carries, for the steps that compare them.
  mkdir -p "$WORK/root-programs-$release"
  tar -xzf "$node_dir/onprem-ai-inference-node-linux-amd64.tar.gz" -C "$WORK/root-programs-$release" \
    container-admission-control update-root-programs
  chmod -R a+rX "$WORK/distribution"
  # The release is published: its source tree (with its build outputs) is not
  # needed again, and four of them crowd the runner's disk.
  chmod -R u+w "$tree" && rm -rf "$tree" "$update_job_context"
}

# The pointer's stable version is 9.9.0 (a stable needs no published files to
# be named); the release candidates are what the control plane, set to follow
# rc, offers.
publish_pointer() {
  jq -n --arg rc "$1" '{version: "9.9.0", suffixedVersions: {rc: $rc}}' >"$(downloads)/latest.json"
  # The release the update API names next, for the control plane.
  printf '%s\n' "$1" >"$WORK/distribution/next-release"
  cp "$REPO_ROOT/release/update-paths.json" "$(downloads)/update-paths.json"
  cp "$REPO_ROOT/release/install.sh" "$(downloads)/install.sh"
  # get.onprem.ai/platform, /node and /control-plane, as publish.yml writes them.
  cp "$REPO_ROOT/release/install.sh" "$WORK/distribution/platform"
  local namespace
  for namespace in node control-plane; do
    sed "s/^MODE=both # .*/MODE=$namespace/" "$REPO_ROOT/release/install.sh" >"$WORK/distribution/$namespace"
  done
  chmod -R a+rX "$WORK/distribution"
}

# The Go modules and the build cache every release's build reads: Go's own
# (go env), which machine-e2e.yml's setup-go restores from the last run, so an
# unchanged package compiles once across runs, not once per run. build.sh takes
# GOPATH and GOCACHE from the environment.
GOPATH="$(go env GOPATH)" GOCACHE="$(go env GOCACHE)"
export GOPATH GOCACHE
mkdir -p "$GOPATH" "$GOCACHE"
log "Go modules and the pinned vmagent for the releases"
for module in planes/inference/lifecycle-manager planes/inference/container-admission-control planes/control/ctl; do
  (cd "$REPO_ROOT/$module" && go mod download) || fail "downloading the Go modules of $module failed"
done
# The pinned vmagent, fetched and digest-verified once by its installer; each
# release's tree gets a copy (the copy of the tree leaves out the ignored bin/).
VMAGENT_BINARY_DIR="$WORK/vmagent/linux-amd64"
"$REPO_ROOT/planes/inference/deploy/vmagent/install.sh" linux-amd64 "$VMAGENT_BINARY_DIR" >/dev/null ||
  fail "fetching the pinned vmagent failed"

# prefetch_built_once_images: the built-once images a release shipped and its
# compose file names (release/built-once-images.txt), copied from
# PUBLISHED_REGISTRY into the scratch registry while the first release's own
# images build. The copy is a download and an upload, the builds use the CPUs, so
# the two overlap instead of taking turns. It never fails the run: an image it
# could not copy is copied, or built from its pinned commit, by build_release as
# before, which then says why.
prefetch_built_once_images() {
  [[ -f "$REPO_ROOT/release/built-once-images.txt" ]] || return 0
  local component build_tag
  while IFS= read -r component; do
    build_tag="$("$REPO_ROOT/release/built-once-images.sh" tag "$component")"
    copy_published_image "$component" "$build_tag" "$REGISTRY_HOST/platform/control-plane/$component:$build_tag" || true
  done < <("$REPO_ROOT/release/built-once-images.sh" components --in-compose)
}
(
  trap - ERR
  set +e
  prefetch_built_once_images
  true
) >"$WORK/built-once-prefetch.log" 2>&1 &
BUILT_ONCE_PREFETCH_PID=$!

# The first release, A, is built alone: every image of it is built from the
# tree, which keeps the runner's CPUs busy. B, C and D are then built at the
# same time. They differ from A in a few bytes (B in its release number, C in
# one log line and one unit description, D in one line of the backend's
# Dockerfile and one migration): each tags A's images, stamps its version into
# A's backend, or rebuilds only the layers that differ, from Docker's build
# cache and the shared Go build cache that A filled. So the three need little
# CPU, and most of their time is waiting on Docker and the registry, which
# overlaps well. A is not built at the same time as the others: without its
# caches each build compiled everything, and the four competed for the CPUs
# (measured: 17 minutes for the four instead of about 6).
#
# Each of B, C and D writes its own log, shown when it ends. A build that fails
# fails the run with its log shown, ending with its reason. The others are
# waited for first rather than stopped (the fail-fast of an errgroup is not
# wanted here): they end within a minute or two, and their complete logs help
# to read the failure.
# Behind the outbound proxy, one update is enough: A and B.
if [[ "$WAY" == behind-an-outbound-proxy ]]; then
  log "Building $RELEASE_A, then $RELEASE_B"
  build_release "$RELEASE_A"
  build_release "$RELEASE_B"
  publish_pointer "$RELEASE_A"
  behind_an_outbound_proxy
  exit 0
fi
# On Rocky Linux, A, B and the broken D, built while the machine starts and is
# prepared: the build is CPU work, the machine's preparation mostly downloads.
if [[ "$WAY" == on-rocky-linux-with-podman ]]; then
  log "Starting the Rocky Linux machine while $RELEASE_A, then $RELEASE_B and $RELEASE_D (broken) are built"
  ( start_rocky_machine ) >"$WORK/rocky-linux-start.log" 2>&1 &
  ROCKY_START_PID=$!
  build_release "$RELEASE_A"
  build_release "$RELEASE_B"
  build_release "$RELEASE_D" broken
  publish_pointer "$RELEASE_A"
  rocky_started=0
  wait "$ROCKY_START_PID" || rocky_started=$?
  ROCKY_START_PID=
  printf '\n---- the start of the Rocky Linux machine ----\n'
  cat "$WORK/rocky-linux-start.log"
  ((rocky_started == 0)) || fail "the Rocky Linux machine did not start; its log is above"
  connect_rocky_to_the_registry
  on_rocky_linux_with_podman
  exit 0
fi
log "Building $RELEASE_A, then $RELEASE_B, $RELEASE_C (root-change) and $RELEASE_D (broken) at the same time"
build_started=$SECONDS
build_release "$RELEASE_A"
log "Release $RELEASE_A built and published ($((SECONDS - build_started)) s)"
variants_started=$SECONDS
declare -A variant_build_pid=()
for spec in "$RELEASE_B" "$RELEASE_C root-change" "$RELEASE_D broken"; do
  read -r release variant <<<"$spec"
  (
    # Nothing is installed yet, so the machine's diagnostics would say nothing
    # here; the build's own reason ends its log.
    diagnose() { :; }
    release_started=$SECONDS
    build_release "$release" ${variant:+"$variant"}
    log "Release $release${variant:+ ($variant)} built and published ($((SECONDS - release_started)) s)"
  ) >"$WORK/build-$release.log" 2>&1 &
  variant_build_pid[$release]=$!
done
failed_builds=()
for release in "$RELEASE_B" "$RELEASE_C" "$RELEASE_D"; do
  wait "${variant_build_pid[$release]}" || failed_builds+=("$release")
  printf '\n---- the build of %s ----\n' "$release"
  cat "$WORK/build-$release.log"
done
((${#failed_builds[@]} == 0)) ||
  fail "building ${failed_builds[*]} failed; the log of each build is above, and a failed one ends with its reason"
log "$RELEASE_B, $RELEASE_C and $RELEASE_D are built and published at the same time ($((SECONDS - variants_started)) s)"
log "The four releases are built and published ($((SECONDS - build_started)) s)"
cmp -s "$WORK/root-programs-$RELEASE_A/container-admission-control" "$WORK/root-programs-$RELEASE_B/container-admission-control" ||
  fail "the root programs of $RELEASE_A and $RELEASE_B differ although their code is the same: an update would reinstall them every time"
! cmp -s "$WORK/root-programs-$RELEASE_B/container-admission-control" "$WORK/root-programs-$RELEASE_C/container-admission-control" ||
  fail "the container admission control of $RELEASE_C has the same bytes as $RELEASE_B's although its code changed"
publish_pointer "$RELEASE_A"

# --- 1. The one-line install of both planes ----------------------------------

log "1. install.sh, piped into sudo sh, installs $RELEASE_A for both planes, on ports $API_PORT, $NODE_CONNECT_PORT and $ADMIN_PORT"
curl -fsSL "$DISTRIBUTION_URL/v1/downloads/platform/install.sh" |
  sudo sh -s -- --release "$RELEASE_A" --software-release-url "$DISTRIBUTION_URL" "${PORT_OPTIONS[@]}" ||
  fail "the one-line install of $RELEASE_A did not finish"
[[ "$(stat -c %a /opt/onprem-ai)" == 755 ]] ||
  fail "/opt/onprem-ai is $(stat -c %a /opt/onprem-ai), not 755: the inference node cannot reach its own directory"
systemctl is-active --quiet onprem-ai-inference-node || fail "the inference node service is not running after the install"
# The control plane's program is placed with it, linked where sudo finds it. The
# candidates share one version number (9.9.0), so the program is told apart by
# its bytes: the one in place must be the one the release published.
published_ctl_sha() {
  local archive
  archive="$(ls "$(downloads)/components/control-plane-cli/v$1"/onprem-ai-ctl-linux-amd64.tar.gz)"
  tar -xzOf "$archive" onprem-ai-ctl | sha256sum | cut -d' ' -f1
}
placed_ctl_sha() { sudo sha256sum /opt/onprem-ai/control-plane/bin/onprem-ai-ctl | cut -d' ' -f1; }
ctl_is() {
  [[ "$(placed_ctl_sha)" == "$(published_ctl_sha "$1")" ]] && sudo onprem-ai-ctl --help | head -1 | grep -qF "($1)."
}
ctl_is "$RELEASE_A" || fail "the onprem-ai-ctl in place is not $RELEASE_A's after the install"
[[ "$(sudo onprem-ai-ctl version)" == "onprem-ai-ctl ${RELEASE_A%%-*}" ]] ||
  fail "onprem-ai-ctl reports '$(sudo onprem-ai-ctl version)', not ${RELEASE_A%%-*}"
[[ "$(readlink /usr/local/bin/onprem-ai-ctl)" == /opt/onprem-ai/control-plane/bin/onprem-ai-ctl ]] ||
  fail "onprem-ai-ctl is not linked to the control plane's install directory"
sudo onprem-ai-ctl doctor >/dev/null || fail "onprem-ai-ctl doctor finds the fresh install wrong: $(sudo onprem-ai-ctl doctor)"

first_administrator "$RELEASE_A" rc

wait_until 180 "the inference node to connect on $RELEASE_A through port $NODE_CONNECT_PORT" node_connected_on "$RELEASE_A"
wait_until 60 "the API to answer on port $API_PORT" api_answers
# A fresh install once dropped every stream right after it opened: step 1b
# below checks the connection again and again over the next two minutes, so
# no separate wait is needed here.

# --- 1b. The machine's addresses, detected on the machine ---------------------

log "1b. The control plane detects this machine's LAN address and follows a change"
# The address the machine sends from towards other networks, as the kernel answers
# it: the one the detector must report, never a container network's.
lan_address="$(ip -4 route get 192.0.2.1 | awk '{for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1)}')"
[[ -n "$lan_address" ]] || fail "this machine has no default route, so the test has no LAN address to expect"
detected_file() {
  compose_on_machine exec -T backend cat /var/lib/onprem-ai/machine-addresses/machine-addresses.json
}
[[ "$(detected_file | jq -r .lan_address)" == "$lan_address" ]] ||
  fail "the detector reports $(detected_file), not the LAN address $lan_address"
# The detector runs as it was hardened: the machine's network, nothing else.
detector_settings="$(sudo docker inspect "$(compose_on_machine ps -q machine-address-detector)" --format \
  '{{.HostConfig.NetworkMode}} {{.Config.User}} {{.HostConfig.ReadonlyRootfs}} {{.HostConfig.CapDrop}} {{len .HostConfig.PortBindings}}')"
[[ "$detector_settings" == "host 1000:1000 true [ALL] 0" ]] ||
  fail "the detector runs as '$detector_settings', not host networking as 1000:1000, read-only, no capabilities, no port"
# Each control-plane machine has its own address for inference nodes; this
# install is one machine, so the answer lists exactly one.
endpoints="$(api "$CONTROL_PLANE_URL/api/config/inference-node-endpoints")"
[[ "$(jq -r '.control_plane_machines | length' <<<"$endpoints")" == 1 ]] ||
  fail "a fresh install of one machine does not list exactly one control-plane machine: $endpoints"
[[ "$(jq -r '.control_plane_machines[0] | .control_plane_address_mode + " " + (.control_plane_address_in_effect // "")' <<<"$endpoints")" == "automatic $lan_address" ]] ||
  fail "a fresh install's address for inference nodes is not the detected LAN address $lan_address: $endpoints"
# The certificate the port for inference nodes presents names the LAN address, and the
# node's connection came through it.
certificate_names() {
  # A handshake that is never answered must not outlast the poll that asks.
  echo | timeout 20 openssl s_client -connect "$1:$NODE_CONNECT_PORT" -servername "$1" 2>/dev/null | openssl x509 -noout -ext subjectAltName
}
certificate_names "$lan_address" | grep -qF "IP Address:$lan_address" ||
  fail "the certificate on the port for inference nodes does not name $lan_address: $(certificate_names "$lan_address")"
[[ "$(node_field observed_lan_address)" == "$lan_address" ]] ||
  fail "the inference node connected from $(node_field observed_lan_address), not through $lan_address"
# A browser that opens the admin UI under another name changes nothing. curl
# matches its cookie jar against a custom Host header, so the session cookie is
# sent explicitly, as the browser would send it under that name.
session_cookie="$(awk '$6 == "onprem_ai_session" { cookie = $6 "=" $7 } END { print cookie }' "$COOKIES")"
[[ -n "$session_cookie" ]] || fail "no session cookie in $COOKIES to open the admin UI under another name"
for host in admin.example.test "$lan_address"; do
  answer="$(api -H "Host: $host" -H "Cookie: $session_cookie" "$CONTROL_PLANE_URL/api/gateway/endpoints")"
  [[ "$(jq -r '.control_plane_machines[0].lan_api_urls[0]' <<<"$answer")" == "https://$lan_address:$API_PORT" ]] ||
    fail "the LAN URL opened as $host is not https://$lan_address:$API_PORT: $answer"
done

# A second address appears on the machine while everything runs: the detector
# reports it, the certificate names it without a restart, and the node stays
# connected.
extra_address="198.51.100.77"
sudo ip link add machine-e2e0 type dummy
sudo ip address add "$extra_address/32" dev machine-e2e0
sudo ip link set machine-e2e0 up
certificate_names_extra() { certificate_names "$lan_address" | grep -qF "IP Address:$extra_address"; }
wait_until 120 "the certificate to name the address $extra_address added at runtime" certificate_names_extra
# The new certificates end the node's stream once: the node notices after its
# missed heartbeats and connects again. The step shows what the
# node's own log says of that window and waits until it is connected again.
address_added_at="$(date -u -d '-150 seconds' '+%Y-%m-%d %H:%M:%S')"
sudo journalctl -u onprem-ai-inference-node --since "$address_added_at" --utc --no-pager -o cat |
  grep -E 'stopped answering|connected to the control plane|connection to the control plane failed' | cut -c1-260 | sed 's/^/    node: /' || true
wait_until 60 "the inference node to be connected again after the machine gained an address" node_connected_on "$RELEASE_A"
sudo ip link delete machine-e2e0

# The detector stops and starts again: the last addresses stay in force, and the
# node keeps its connection and its address. The check covers one full pass of
# the certificate writer (every 30 s) while the detector is stopped; the
# backend's tests (test_follow_management_address.py,
# test_edge_certificate_writer.py) cover a missing file in detail.
compose_on_machine stop machine-address-detector
detector_stopped_at=$SECONDS
while ((SECONDS - detector_stopped_at < 40)); do
  node_connected_on "$RELEASE_A" || fail "the inference node lost its connection while the detector was stopped"
  certificate_names "$lan_address" | grep -qF "IP Address:$lan_address" ||
    fail "the certificate stopped naming $lan_address while the detector was stopped"
  sleep 5
done
compose_on_machine start machine-address-detector
detector_back() { [[ "$(detected_file | jq -r .lan_address)" == "$lan_address" ]]; }
wait_until 60 "the detector to report $lan_address again" detector_back
node_connected_on "$RELEASE_A" || fail "the inference node lost its connection when the detector came back"

# --- 2. The control plane updates itself -------------------------------------

# update_control_plane <release> [<outcome> <serving release>]: the scratch
# release server names the release as the next step, and the control plane
# takes it.
update_control_plane() {
  publish_pointer "$1"
  take_offered_update "$@"
}

# A stored file the update must carry: an error report with a file of its own,
# whose package lives in the object storage. It must download intact afterwards.
store_error_report "$RELEASE_A"
profiles_before="$(catalog_profiles)"

# A config.generated.env that a release before 5.8.0 wrote has no line for the
# data folder (5.8.0-rc.1 refused such an update on a machine that came from
# 5.6.0): the update writes the file whole and never depends on a line of the
# one before. The administrator's config file stays in place: it names the
# machine's settings, here the scratch release server.
if sudo test -f "$DATA_DIRECTORY/config.generated.env"; then
  sudo sed -i '/^CONTROL_PLANE_DATA_DIRECTORY=/d' "$DATA_DIRECTORY/config.generated.env"
fi
sudo grep -qE '^[[:space:]]*SOFTWARE_RELEASE_URL=' /etc/onprem-ai/control-plane/config.env ||
  fail "/etc/onprem-ai/control-plane/config.env does not name the software release URL the install was given: $(sudo grep -vE '^[[:space:]]*(#|$)' /etc/onprem-ai/control-plane/config.env 2>&1 | cut -d= -f1 | tr '\n' ' ')"

# E2E_DATA_IN_INSTALL_DIRECTORY=1: the machine keeps its data in the install
# directory before step 2, as a release before 5.8.0 does, and its keeper runs
# with that layout. The update job of B then moves the data while the keeper on
# the machine still looks for the lock in the install directory: 5.8.0-rc.2
# moved the lock file away, the keeper took a new one and started A again
# while the update started B. A release before 5.8.0 cannot be built here, so
# A's own program stands in for it: a keeper reads the layout once, when it
# starts.
update_started_at=""
if [[ -n "${E2E_DATA_IN_INSTALL_DIRECTORY:-}" ]]; then
  log "1b. The data goes into the install directory, where a release before 5.8.0 keeps it"
  sudo onprem-ai-ctl stop || fail "sudo onprem-ai-ctl stop did not finish"
  sudo systemctl stop onprem-ai-control-plane.service
  for entry in config.generated.env backend.generated.env machine-identity.generated.env secrets tls state; do
    sudo test -e "$DATA_DIRECTORY/$entry" || continue
    sudo mv "$DATA_DIRECTORY/$entry" "$INSTALL_DIRECTORY/$entry" || fail "could not move $entry into $INSTALL_DIRECTORY"
  done
  sudo onprem-ai-ctl start || fail "sudo onprem-ai-ctl start did not finish with the data in $INSTALL_DIRECTORY"
  [[ "$(control_plane_version)" == "$RELEASE_A" ]] || fail "the control plane reports $(control_plane_version), not $RELEASE_A, with the data in $INSTALL_DIRECTORY"
  sudo test -d "$INSTALL_DIRECTORY/state" && ! sudo test -e "$DATA_DIRECTORY/state" ||
    fail "the data is not in $INSTALL_DIRECTORY after the start: $(sudo ls "$INSTALL_DIRECTORY" "$DATA_DIRECTORY" 2>&1 | tr '\n' ' ')"
  systemctl is-active --quiet onprem-ai-control-plane.service || fail "the unit that keeps the control plane running did not start with the data in $INSTALL_DIRECTORY"
  update_started_at="$(date -u '+%F %T')"
fi

log "2. The control plane updates itself to $RELEASE_B through its own API"
update_control_plane "$RELEASE_B"
sudo grep -q "^CONTROL_PLANE_DATA_DIRECTORY=$DATA_DIRECTORY\$" "$DATA_DIRECTORY/config.generated.env" ||
  fail "the update did not write config.generated.env whole: it has no line for the data folder"
ctl_is "$RELEASE_B" || fail "the update to $RELEASE_B did not put $RELEASE_B's onprem-ai-ctl in place"
if [[ -n "$update_started_at" ]]; then
  sudo test -d "$DATA_DIRECTORY/state" && sudo test -d "$DATA_DIRECTORY/secrets" ||
    fail "the update to $RELEASE_B did not move the data to $DATA_DIRECTORY: $(sudo ls "$DATA_DIRECTORY" 2>&1 | tr '\n' ' ')"
  for entry in config.generated.env backend.generated.env machine-identity.generated.env secrets tls state; do
    ! sudo test -e "$INSTALL_DIRECTORY/$entry" ||
      fail "$INSTALL_DIRECTORY/$entry is still there after the update to $RELEASE_B: $(sudo ls -A "$INSTALL_DIRECTORY/$entry" 2>&1 | tr '\n' ' ')"
  done
  keeper_lines="$(sudo journalctl -u onprem-ai-control-plane.service --since "$update_started_at" --utc --no-pager 2>&1)"
  ! grep -q "started automatically" <<<"$keeper_lines" ||
    fail "the keeper on the machine started the control plane while the update to $RELEASE_B ran: $(grep "started automatically" <<<"$keeper_lines" | head -3)"
fi
stored_error_report_is_intact "$RELEASE_A" "$RELEASE_B"
[[ "$(catalog_profiles)" == "$profiles_before" ]] ||
  fail "the catalogs listed $profiles_before deploy profiles before the update to $RELEASE_B and $(catalog_profiles) after it"

# --- 3. The inference node updates, root programs untouched ------------------

log "3. The inference node updates to $RELEASE_B; its root programs are the same bytes and stay"
record_before="$(root_record)"
proxy_before="$(proxy_digest)"
proxy_started_before="$(systemctl show onprem-ai-container-admission-control -p ActiveEnterTimestampMonotonic --value)"
update_node "$RELEASE_B"
[[ "$(root_record)" == "$record_before" ]] ||
  fail "the root programs were reinstalled for $RELEASE_B (record $record_before -> $(root_record)) although they did not change"
[[ "$(proxy_digest)" == "$proxy_before" ]] || fail "the container admission control changed for $RELEASE_B although it did not change"
[[ "$(systemctl show onprem-ai-container-admission-control -p ActiveEnterTimestampMonotonic --value)" == "$proxy_started_before" ]] ||
  fail "the container admission control restarted for $RELEASE_B although it did not change"

# --- 4. A release that changes the root programs -----------------------------

log "4. Both planes update to $RELEASE_C, whose root programs changed"
update_control_plane "$RELEASE_C"
# After a healthy update the machine keeps the images of the release it runs and
# of the one it replaced (the rollback's), and no older ones: A's images, which
# neither B nor C uses, are gone.
# The update-job is no service of either release: a rollback runs the previous
# compose file, never its update-job, so only the running release's stays.
for digest in $(jq -r '.[] | select(.component != "update-job") | .digest' "$WORK/images-$RELEASE_B.json") \
  $(jq -r '.[].digest' "$WORK/images-$RELEASE_C.json"); do
  images_on_machine | grep -q "@$digest\$" ||
    fail "after updating to $RELEASE_C the machine lacks the image $digest, which it runs or the rollback needs"
done
# The update removes the unused images after it reports healthy, so the check
# waits for the removal before it fails.
a_images_gone() {
  local digest
  for digest in $(jq -r '.[].digest' "$WORK/images-$RELEASE_A.json"); do
    jq -e -s --arg d "$digest" 'any(.[][]; .digest == $d)' "$WORK/images-$RELEASE_B.json" "$WORK/images-$RELEASE_C.json" >/dev/null && continue
    ! images_on_machine | grep -q "@$digest\$" || return 1
  done
}
a_images_gone_by=$((SECONDS + 120))
until a_images_gone || ((SECONDS >= a_images_gone_by)); do sleep 2; done
for digest in $(jq -r '.[].digest' "$WORK/images-$RELEASE_A.json"); do
  jq -e -s --arg d "$digest" 'any(.[][]; .digest == $d)' "$WORK/images-$RELEASE_B.json" "$WORK/images-$RELEASE_C.json" >/dev/null && continue
  ! images_on_machine | grep -q "@$digest\$" ||
    fail "after updating to $RELEASE_C (the update's log: $(sudo sh -c "tail -n 40 \"\$(ls -t $DATA_DIRECTORY/state/updates/*.log | head -1)\"" 2>&1 | grep -iE 'image|kept|removed|could not' | tr '\n' ' ')) the machine still has $RELEASE_A's $(jq -r --arg d "$digest" '.[] | select(.digest == $d) | .component' "$WORK/images-$RELEASE_A.json") image $digest, which no release on it needs. The machine holds: $(images_on_machine | tr '\n' ' ')"
done
update_node "$RELEASE_C"
[[ "$(root_record)" == "$RELEASE_C" ]] ||
  fail "root's record names ${record_after:-$(root_record)}, not $RELEASE_C: the root programs were not reinstalled"
[[ "$(proxy_digest)" == "$(sha256sum "$WORK/root-programs-$RELEASE_C/container-admission-control" | cut -d' ' -f1)" ]] ||
  fail "the container admission control on the machine is not $RELEASE_C's"
systemctl is-active --quiet onprem-ai-container-admission-control || fail "the container admission control is not running after its update"
grep -qx "Description=onprem.ai container admission control ($RELEASE_C)" /etc/systemd/system/onprem-ai-container-admission-control.service ||
  fail "the container admission control's unit is not $RELEASE_C's after the update that carried it: $(grep Description= /etc/systemd/system/onprem-ai-container-admission-control.service)"

# --- 5. A release that never becomes healthy, after its database update ------

# The database as the control plane's postgres service holds it.
database_query() {
  compose_on_machine exec -T postgres psql -U onprem_ai -d onprem_ai -Atc "$1"
}
schema_revision() { database_query "SELECT version_num FROM alembic_version"; }
broken_table_exists() { [[ "$(database_query "SELECT to_regclass('public.$E2E_BROKEN_TABLE') IS NOT NULL")" == t ]]; }
update_status_field() { sudo jq -r --arg f "$1" '.[$f] // empty' "$DATA_DIRECTORY/state/update-status.json" 2>/dev/null; }
revision_before_broken="$(cat "$WORK/schema-revision-before-broken")"
[[ "$(schema_revision)" == "$revision_before_broken" ]] ||
  fail "$RELEASE_C's database is at schema revision $(schema_revision), not the tree's newest, $revision_before_broken"

# after_way_back <how>: C serves on its own schema revision, and its init step
# accepted the database.
after_way_back() {
  local how="$1"
  [[ "$(schema_revision)" == "$revision_before_broken" ]] ||
    fail "after $how the database is at schema revision $(schema_revision), not $RELEASE_C's $revision_before_broken"
  # Put back as a whole: what $RELEASE_D's migration added is gone too, so an
  # update that brings the same migration again does not fail on it.
  ! broken_table_exists ||
    fail "after $how the database still holds $E2E_BROKEN_TABLE, which only $RELEASE_D's migration creates"
  [[ "$(compose_on_machine ps --all --format json init | jq -rs 'map(select(.Service == "init")) | .[0].ExitCode // empty')" == 0 ]] ||
    fail "after $how $RELEASE_C's init step did not accept the database: $(compose_on_machine logs --no-log-prefix --tail 20 init 2>&1)"
  wait_until 180 "the inference node to be connected on $RELEASE_C after $how" node_connected_on "$RELEASE_C"
  ctl_is "$RELEASE_C" || fail "$how did not leave $RELEASE_C's onprem-ai-ctl in place"
}

attempt_of() {
  api "$CONTROL_PLANE_URL/api/v1/control-plane/software-updates/status" |
    jq -c --arg id "$1" '.attempts[] | select(.control_plane_software_update_request_id == $id)'
}

log "5a. The update to $RELEASE_D is ended after its switch and database update; the keeper goes back to $RELEASE_C with the database put back"
publish_pointer "$RELEASE_D"
offer="$(api "$CONTROL_PLANE_URL/api/v1/control-plane/software-updates/status")"
[[ "$(jq -r .offered.version <<<"$offer")" == "$RELEASE_D" ]] ||
  fail "the control plane offers $(jq -c .offered <<<"$offer"), not $RELEASE_D"
interrupted_request_id="$(api -X POST "$CONTROL_PLANE_URL/api/v1/control-plane/request-software-update" \
  -d "$(jq -c '{version: .offered.version, manifest_sha256: .offered.manifest_sha256}' <<<"$offer")" |
  jq -r '.control_plane_software_update_request_id // error("the request was refused: \(.)")')"
# The update waits for D to become healthy, which never happens, until D's
# health check gives up (its retries, minutes): the window to end it in. By
# then D's database update ran.
update_verifies_d() {
  [[ "$(update_status_field update_request_id)" == "$interrupted_request_id" && "$(update_status_field phase)" == verifying ]]
}
wait_until 900 "the update to $RELEASE_D to switch and wait for $RELEASE_D to become healthy" update_verifies_d
[[ "$(update_status_field database_dump)" == "$DATA_DIRECTORY/state/database-dumps/$interrupted_request_id.dump" ]] ||
  fail "the update's status does not name the save it took before its database update: $(sudo cat "$DATA_DIRECTORY/state/update-status.json")"
[[ "$(schema_revision)" == "$E2E_BROKEN_REVISION" ]] && broken_table_exists ||
  fail "$RELEASE_D's database update did not run before its switch: the database is at $(schema_revision)"
sudo docker kill "onprem-ai-update-job-$interrupted_request_id" >/dev/null ||
  fail "the update job of request $interrupted_request_id could not be ended"
# The keeper's next round finds the update without its process, goes back,
# puts the database back and starts C; the control plane closes the attempt.
interrupted_closed() {
  [[ "$(jq -r '.outcome // empty' <<<"$(attempt_of "$interrupted_request_id")")" == failed ]] &&
    [[ "$(control_plane_version 2>/dev/null)" == "$RELEASE_C" ]]
}
wait_until 600 "the keeper to take the interrupted update back to $RELEASE_C and the attempt to be closed" interrupted_closed
[[ "$(update_status_field phase)" == failed ]] &&
  update_status_field message | grep -q "put back to how it was before the update" ||
  fail "the interrupted update's status does not say the database was put back: $(sudo cat "$DATA_DIRECTORY/state/update-status.json")"
[[ "$(jq -r '.error_report_id // empty' <<<"$(attempt_of "$interrupted_request_id")")" != "" ]] ||
  fail "the interrupted update carries no error report: $(attempt_of "$interrupted_request_id")"
after_way_back "the interrupted update"

log "5b. The control plane updates to $RELEASE_D, which never becomes healthy after its database update, and goes back to $RELEASE_C"
update_control_plane "$RELEASE_D" rolled-back "$RELEASE_C"
attempt="$(attempt_of "$LAST_REQUEST_ID")"
[[ "$(jq -r '.error_report_id // empty' <<<"$attempt")" != "" ]] ||
  fail "the rolled-back update carries no error report: $attempt"
sudo grep -q "Applying 1 schema revision(s) to revision $revision_before_broken: $E2E_BROKEN_REVISION" \
  "$DATA_DIRECTORY/state/updates/$LAST_REQUEST_ID.log" ||
  fail "the update's log does not show $RELEASE_D's database update applying $E2E_BROKEN_REVISION"
# What the services of $RELEASE_D said is kept, though the rollback replaced
# their containers: the backend is the one that never became healthy.
kept_start="$DATA_DIRECTORY/state/updates/$LAST_REQUEST_ID/failed-start"
sudo grep -q "^---- backend: the engine's record of its container ----$" "$kept_start/services.txt" ||
  fail "the rolled-back update did not keep the list of its services with the backend as not healthy: $(sudo ls -la "$kept_start" 2>&1)"
sudo test -s "$kept_start/service-backend.log" ||
  fail "the rolled-back update did not keep the backend's log: $(sudo ls -la "$kept_start" 2>&1)"
after_way_back "the rollback"

# --- 6. The control plane is kept running, on Docker --------------------------
# A runner cannot reboot itself, so the parts a reboot exercises are tested one
# by one: the container engine stops and starts again (the keeper must survive
# it, and the control plane must come back without a person), a removed
# container comes back, and onprem-ai-ctl stop holds across the engine's
# restart until onprem-ai-ctl start.

keeper_keeps_running "$RELEASE_C"

log "7. A catalog is a git repository: a push with a key that may change catalogs, a clone with one that may read"
# A catalog without an upstream lives on the control plane: it is added first (a
# generated id; the only catalog an install starts with is the official one, which
# follows its upstream and takes no push), and its first push imports it. A key with
# the default scope may clone and fetch, and is refused a push (model-catalog:write is
# privileged and named on the key).
make_key() {
  api -X POST "$CONTROL_PLANE_URL/api/v1/control-plane/api-keys/create" -d "$1" |
    jq -r '.key // error("the key was refused: \(.)")'
}
reader_key="$(make_key '{"name": "e2e-git-reader"}')" || fail "could not make a key to clone with"
pusher_key="$(make_key '{"name": "e2e-git-pusher", "scopes": ["all-of-account", "model-catalog:write"]}')" ||
  fail "could not make a key to push with"
added_catalog="$(api -X POST "$CONTROL_PLANE_URL/api/v1/model-catalog/catalogs/add" -d '{"name": "e2e-pushed"}')"
catalog_id="$(jq -r '.model_catalog.model_catalog_id // empty' <<<"$added_catalog")"
[[ -n "$catalog_id" ]] || fail "adding a catalog without an upstream answered: $added_catalog"
git_url() { printf 'https://git:%s@%s/git/catalogs/%s.git' "$1" "${CONTROL_PLANE_URL#https://}" "$catalog_id"; }
git_work="$WORK/git-catalog"
rm -rf "$git_work" && mkdir -p "$git_work/source"
git -C "$git_work/source" init -q -b main
printf '___probe___ pushed by the e2e at %s\n' "$(date -u +%FT%TZ)" >"$git_work/source/probe.txt"
git -C "$git_work/source" add probe.txt
git -C "$git_work/source" -c user.email=e2e@example.invalid -c user.name=___probe___ commit -qm "___probe___ e2e"
export GIT_SSL_NO_VERIFY=true GIT_TERMINAL_PROMPT=0
! git -C "$git_work/source" push -q "$(git_url "$reader_key")" main 2>"$git_work/refused.txt" ||
  fail "a key without model-catalog:write pushed to a catalog"
grep -q 403 "$git_work/refused.txt" || fail "the refused push did not answer 403: $(cat "$git_work/refused.txt")"
git -C "$git_work/source" push -q "$(git_url "$pusher_key")" main ||
  fail "a key with model-catalog:write could not push to the catalog's repository"
git clone -q "$(git_url "$reader_key")" "$git_work/clone" || fail "a key with the default scope could not clone the catalog"
cmp -s "$git_work/source/probe.txt" "$git_work/clone/probe.txt" || fail "the clone does not hold the pushed file"
# The repository lives in the object storage, not in the catalog git server's
# container: a new container serves the same history.
compose_on_machine rm -fsv catalog-git >/dev/null 2>&1
sudo onprem-ai-ctl start || fail "onprem-ai-ctl start did not bring the catalog git server back"
rm -rf "$git_work/clone"
git clone -q "$(git_url "$reader_key")" "$git_work/clone" || fail "the catalog could not be cloned after its server's container was replaced"
cmp -s "$git_work/source/probe.txt" "$git_work/clone/probe.txt" || fail "the catalog's history is gone after its server's container was replaced"
unset GIT_SSL_NO_VERIFY GIT_TERMINAL_PROMPT

log "E2E PASSED: installed $RELEASE_A on a clean machine, updated both planes to $RELEASE_B (root programs untouched) and to $RELEASE_C (root programs reinstalled by root), a broken $RELEASE_D with a database update of its own went back to $RELEASE_C with the database put back, both when its update was ended after the switch and when it ran to its end, and the control plane came back after Docker restarted, and stayed stopped after onprem-ai-ctl stop, and a catalog was pushed and cloned with git."
