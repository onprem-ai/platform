# shellcheck shell=bash
# The steps of run-machine-e2e.sh behind-an-outbound-proxy, sourced by it after its
# releases A and B are built and published on the scratch release server and registry.
#
# Two machines (containers with systemd and their own Docker, Dockerfile beside this
# file) stand on a network without internet access. The only way out is a proxy that
# inspects TLS and asks for a sign-in (company_proxy.py), which also answers for
# get.onprem.ai and the image registry with the releases built here. So the machines run
# the commands a customer runs, with nothing but the three steps of the guide "Outbound
# proxy": the certificate authority, the variables, the container engine.

PROXY_NETWORK=198.51.100
PROXY_ADDRESS="$PROXY_NETWORK.5"
declare -A PROXY_MACHINES=([control-plane]="$PROXY_NETWORK.10" [inference-node]="$PROXY_NETWORK.40")
PROXY_USER=___probe___user
# A password that needs percent-encoding, which a systemd unit file needs escaped once more.
PROXY_PASSWORD='___probe___p@ss%word'
PROXY_PASSWORD_ENCODED='___probe___p%40ss%25word'
PROXY_URL="http://$PROXY_USER:$PROXY_PASSWORD_ENCODED@$PROXY_ADDRESS:3128"
MITMPROXY_IMAGE=mitmproxy/mitmproxy:12.3.2@sha256:1287b9c8624fb66542863408db36775f990404ad3963df85557ad430057e7687
CA_ON_MACHINE=/usr/local/share/ca-certificates/company-root-ca.crt
DOCKER_PROXY_FILE=/etc/systemd/system/docker.service.d/http-proxy.conf

# on <machine> <command>: as the administrator, in a login shell of its own.
on() { docker exec --user administrator --workdir /home/administrator "machine-e2e-$1" bash -lc "$2"; }

outbound_proxy_diagnose() {
  local machine
  printf '\n---- what the proxy carried last ----\n' >&2
  tail -n 40 "$WORK/proxy/requests.jsonl" >&2 || true
  docker logs --tail 40 machine-e2e-proxy >&2 2>&1 || true
  for machine in "${!PROXY_MACHINES[@]}"; do
    printf '\n---- %s ----\n' "$machine" >&2
    on "$machine" 'sudo docker ps --all --format "{{.Names}}: {{.Status}}"
      sudo journalctl --no-pager -n 60 -u onprem-ai-control-plane -u onprem-ai-inference-node -u onprem-ai-container-admission-control -u docker
      command -v onprem-ai-ctl >/dev/null && sudo onprem-ai-ctl doctor
      command -v onprem-ai-node >/dev/null && sudo onprem-ai-node doctor' >&2 2>&1 || true
  done
}

remove_company_network() {
  docker rm --force --volumes machine-e2e-proxy machine-e2e-control-plane machine-e2e-inference-node >/dev/null 2>&1 || true
  docker network rm machine-e2e-company >/dev/null 2>&1 || true
}

# carried <machine> <host> [<jq condition>]: the proxy carried a request of the machine to the host.
carried() {
  jq -se --arg client "${PROXY_MACHINES[$1]}" --arg host "$2" \
    "any(.[]; .client == \$client and .host == \$host and (.error | not) and (${3:-true}))" "$WORK/proxy/requests.jsonl" >/dev/null
}
must_have_carried() { carried "$@" || fail "the proxy carried no request of the machine $1 to $2${3:+ with $3}"; }

start_company_network() {
  local machine
  log "A network without internet access, with a proxy that inspects TLS as the only way out"
  remove_company_network
  mkdir -p "$WORK/proxy/ca"
  : >"$WORK/proxy/requests.jsonl"
  chmod -R a+rwX "$WORK/proxy"
  chmod a+x "$WORK"
  docker network create --internal --subnet "$PROXY_NETWORK.0/24" machine-e2e-company >/dev/null
  # The proxy has two legs: this network, and one that reaches the internet, the
  # scratch registry and the release server on this machine.
  docker run -d --name machine-e2e-proxy \
    -v "$WORK/proxy:/proxy" -v "$REPO_ROOT/release/e2e/outbound-proxy/company_proxy.py:/company_proxy.py:ro" --security-opt label=disable \
    -e REQUESTS=/proxy/requests.jsonl -e "RELEASE_SERVER=$MACHINE_ADDRESS:$DISTRIBUTION_PORT" \
    -e "REGISTRY=$(docker inspect --format '{{.NetworkSettings.Networks.bridge.IPAddress}}' machine-e2e-registry):5000" \
    "$MITMPROXY_IMAGE" mitmdump --quiet --set confdir=/proxy/ca --mode regular@3128 --mode dns@53 \
    --set "proxyauth=$PROXY_USER:$PROXY_PASSWORD" --set connection_strategy=lazy --set ssl_insecure=true \
    --set stream_large_bodies=1m --scripts /company_proxy.py >/dev/null
  docker network connect --ip "$PROXY_ADDRESS" machine-e2e-company machine-e2e-proxy
  proxy_made_its_authority() { [[ -s "$WORK/proxy/ca/mitmproxy-ca-cert.pem" ]]; }
  wait_until 60 "the proxy to start" proxy_made_its_authority

  docker build --quiet -t machine-e2e-machine "$REPO_ROOT/release/e2e/outbound-proxy" >/dev/null
  for machine in "${!PROXY_MACHINES[@]}"; do
    docker run -d --name "machine-e2e-$machine" --hostname "$machine" --privileged --cgroupns private \
      --network machine-e2e-company --ip "${PROXY_MACHINES[$machine]}" --tmpfs /run --tmpfs /run/lock \
      -v /lib/modules:/lib/modules:ro machine-e2e-machine >/dev/null
    machine_is_up() { on "$machine" 'sudo docker info >/dev/null 2>&1'; }
    wait_until 90 "the machine $machine to start" machine_is_up
    # A router that forwards nothing, and a name server that knows no name outside.
    docker exec "machine-e2e-$machine" sh -c "ip route replace default via $PROXY_NETWORK.1
      echo nameserver $PROXY_ADDRESS >/etc/resolv.conf
      tcpdump -nli eth0 'tcp[tcpflags] & (tcp-syn|tcp-ack) == tcp-syn and src host ${PROXY_MACHINES[$machine]} and not dst net $PROXY_NETWORK.0/24' >/var/log/direct-connections 2>/dev/null &"
    ! on "$machine" 'curl -s --connect-timeout 3 -o /dev/null https://get.onprem.ai/platform || curl -s --connect-timeout 3 -o /dev/null http://1.1.1.1' ||
      fail "the machine $machine reaches the internet without the proxy, so this test would prove nothing"
    docker exec "machine-e2e-$machine" sh -c ': >/var/log/direct-connections'
  done
}

# Step 1 of the guide.
trust_the_companys_authority() {
  docker cp --quiet "$WORK/proxy/ca/mitmproxy-ca-cert.pem" "machine-e2e-$1:$CA_ON_MACHINE"
  docker exec "machine-e2e-$1" update-ca-certificates >/dev/null 2>&1
}

# The fix that a refused install names, carried out as it stands: the lines are pasted, and
# the sign-in is filled in as the message says.
paste_the_docker_setting() { # paste_the_docker_setting <machine> <output of the install>
  local line sign_in
  line="$(grep -o 'sudo mkdir -p .*' <<<"$2" || true)"
  [[ -n "$line" ]] || fail "the message names no line to paste: $2"
  on "$1" "$line >/dev/null"
  sign_in="$PROXY_USER:${PROXY_PASSWORD_ENCODED//%/%%}"
  on "$1" "sudo sed -i 's|<user>:<password>|$sign_in|' $DOCKER_PROXY_FILE"
}

no_secret_in() { # no_secret_in <what> <text>
  ! grep -qF -e "$PROXY_PASSWORD" -e "$PROXY_PASSWORD_ENCODED" <<<"$2" ||
    fail "$1 shows the proxy's password: $(grep -F -e "$PROXY_PASSWORD" -e "$PROXY_PASSWORD_ENCODED" <<<"$2" | head -3)"
}

# The rest runs through the control plane's API, as an administrator uses it.
add_a_small_deploy_profile() { # a catalog with one profile: a 4 MB model and a 4 MB image
  local answer key catalog_id source="$WORK/small-catalog"
  answer="$(api -X POST "$CONTROL_PLANE_URL/api/v1/model-catalog/catalogs/add" -d '{"name": "e2e-small"}')"
  catalog_id="$(jq -r '.model_catalog.model_catalog_id // empty' <<<"$answer")"
  [[ -n "$catalog_id" ]] || fail "adding a catalog answered: $answer"
  key="$(api -X POST "$CONTROL_PLANE_URL/api/v1/control-plane/api-keys/create" \
    -d '{"name": "e2e-git-pusher", "scopes": ["all-of-account", "model-catalog:write"]}' | jq -r '.key // empty')"
  [[ -n "$key" ]] || fail "could not make a key to push a catalog with"
  rm -rf "$source" && mkdir -p "$source"
  cp -r "$REPO_ROOT/release/e2e/outbound-proxy/small-profile" "$source/small-profile"
  git -C "$source" init -q -b main
  git -C "$source" add .
  git -C "$source" -c user.email=e2e@example.invalid -c user.name=___probe___ commit -qm "___probe___ e2e"
  GIT_SSL_NO_VERIFY=true GIT_TERMINAL_PROMPT=0 git -C "$source" push -q \
    "https://git:$key@${CONTROL_PLANE_URL#https://}/git/catalogs/$catalog_id.git" main || fail "the catalog could not be pushed"
  SMALL_CATALOG_ID="$catalog_id"
  small_profile_is_listed() {
    api "$CONTROL_PLANE_URL/api/v1/model-catalog/deploy-profiles/list" |
      jq -e --arg id "$catalog_id" 'any(.deploy_profiles[]; .model_catalog_id == $id)' >/dev/null
  }
  answer="$(api "$CONTROL_PLANE_URL/api/v1/model-catalog/deploy-profiles/list?model_catalog_id=$catalog_id" | jq -c .errors)"
  [[ "$answer" == "[]" ]] || fail "the pushed deploy profile has a mistake: $answer"
  wait_until 60 "the pushed deploy profile to be listed" small_profile_is_listed
}

node_artifacts() { api "$CONTROL_PLANE_URL/api/v1/inference-nodes/model-artifacts/list?inference_node_id=$(node_field inference_node_id)"; }
downloads_say() { # downloads_say <state now, as a grep pattern>
  local answer
  answer="$(api -X POST "$CONTROL_PLANE_URL/api/v1/inference-nodes/model-artifacts/wait-for-change" \
    -d "$(jq -cn --arg id "$(node_field inference_node_id)" '{inference_node_id: $id, known_state: "", wait_seconds: 0}')")"
  grep -qE "$1" <<<"$answer"
}

behind_an_outbound_proxy() {
  local output status command node_id profiles_before hook

  start_company_network

  log "1. The control plane: the proxy's authority and the variables; Docker's own proxy is forgotten"
  trust_the_companys_authority control-plane
  local variables="export HTTPS_PROXY='$PROXY_URL' NO_PROXY=.corp.example.com"
  status=0
  output="$(on control-plane "$variables; curl -fsSL https://get.onprem.ai/control-plane | sh" 2>&1)" || status=$?
  no_secret_in "the refused install" "$output"
  ((status != 0)) && grep -q "Docker has no outbound proxy, so it cannot download the images." <<<"$output" ||
    fail "an install whose Docker has no proxy must stop and say so, exit $status: $output"
  paste_the_docker_setting control-plane "$output"
  on control-plane 'sudo systemctl daemon-reload && sudo systemctl restart docker'

  log "1b. The same command again installs the control plane"
  # A registry on the internet fails a download now and then: the message then
  # says to run the install again, and so does the test, twice at most.
  local try
  for try in 1 2 3; do
    status=0
    output="$(on control-plane "$variables; curl -fsSL https://get.onprem.ai/control-plane | sh" 2>&1)" || status=$?
    no_secret_in "the install" "$output"
    ((status == 0)) && break
    ((try < 3)) && grep -q "Could not download the images of" <<<"$output" && grep -q "Run the install again" <<<"$output" ||
      fail "the install behind the proxy did not finish: $output"
    log "An image was not downloaded; the install runs again: $(grep -m1 -E "unexpected status|failed to" <<<"$output" || true)"
  done
  grep -q "Outbound proxy: http://\[REDACTED\]@$PROXY_ADDRESS:3128, not for .corp.example.com" <<<"$output" ||
    fail "the install does not say which proxy it takes: $output"
  first_administrator "$RELEASE_A" rc
  output="$(on control-plane 'sudo onprem-ai-ctl doctor' 2>&1)" || fail "onprem-ai-ctl doctor finds the install wrong: $output"
  no_secret_in "onprem-ai-ctl doctor" "$output"
  must_have_carried control-plane get.onprem.ai
  must_have_carried control-plane platform.registry.onprem.ai

  log "2. The control plane's own connections: releases, license server, model storage, the official catalog, a webhook"
  output="$(api -X POST "$CONTROL_PLANE_URL/api/config/outbound-proxy/check-destinations" -d '{}')"
  jq -e '.through_proxy and (.destinations | length == 3 and all(.[]; .reachable))' >/dev/null <<<"$output" ||
    fail "a destination is not reached through the proxy: $output"
  must_have_carried control-plane entitlement.api.onprem.ai
  must_have_carried control-plane license.api.onprem.ai
  catalog_is_listed() { (($(catalog_profiles) > 0)); }
  wait_until 300 "the official catalog to be imported" catalog_is_listed
  must_have_carried control-plane github.com
  output="$(api -X POST "$CONTROL_PLANE_URL/api/v1/alert-notifications/config/update" -d "$(jq -cn '{
    expected_alertmanager_config_sha256: null,
    alertmanager_config: "route:\n  receiver: hook\n  group_by: [alertname]\n  group_wait: 1s\nreceivers:\n  - name: hook\n    webhook_configs:\n      - url: https://hooks.example.com/e2e\n"}')")"
  jq -e .applied >/dev/null <<<"$output" || fail "the webhook was not accepted: $output"
  output="$(api -X POST "$CONTROL_PLANE_URL/api/v1/alert-notifications/send-test-notification" -d '{}')"
  jq -e '.routed_receiver_names == ["hook"]' >/dev/null <<<"$output" || fail "the test notification answered: $output"
  # shellcheck disable=SC2016 # jq reads it
  hook='(.body // "" | contains("NotificationTest"))'
  webhook_arrived() { carried control-plane hooks.example.com "$hook"; }
  wait_until 60 "the test notification to arrive at the webhook" webhook_arrived

  log "3. The inference node, with the command of Add Inference Node; its connection goes through the proxy too"
  # Docker takes its proxy first and the authority comes later: Docker was not
  # restarted after it, which is what the first image download must say. Docker
  # reads the authorities at its first connection, so it makes one before.
  on inference-node "sudo mkdir -p ${DOCKER_PROXY_FILE%/*} && printf '%s\n' '[Service]' 'Environment=\"HTTPS_PROXY=${PROXY_URL//%/%%}\"' | sudo tee $DOCKER_PROXY_FILE >/dev/null &&
    sudo systemctl daemon-reload && sudo systemctl restart docker"
  output="$(on inference-node 'sudo docker pull --quiet busybox:1.37' 2>&1 || true)"
  grep -q "x509: certificate signed by unknown authority" <<<"$output" ||
    fail "Docker without the proxy's authority was expected to refuse the proxy's certificate: $output"
  trust_the_companys_authority inference-node
  command="$(api -X POST "$CONTROL_PLANE_URL/api/v1/inference-nodes/join-tokens/create" -d '{}' | jq -r '.install_command_with_outbound_proxy // empty')"
  [[ "$command" == *"HTTPS_PROXY="*"<user>:<password>@$PROXY_ADDRESS:3128"* && "$command" == *NO_PROXY=* ]] ||
    fail "the control plane offers no install command with its proxy: $command"
  no_secret_in "the install command for an inference node" "$command"
  output="$(on inference-node "${command//<user>:<password>/$PROXY_USER:$PROXY_PASSWORD_ENCODED}" 2>&1)" ||
    fail "the inference node's install behind the proxy did not finish: $output"
  no_secret_in "the inference node's install" "$output"
  wait_until 120 "the inference node to connect on $RELEASE_A" node_connected_on "$RELEASE_A"
  must_have_carried inference-node "${PROXY_MACHINES[control-plane]}"
  # The test's machines have no usable GPU, so doctor ends with a finding. It
  # must be the only one.
  output="$(on inference-node 'sudo onprem-ai-node doctor' 2>&1 || true)"
  no_secret_in "onprem-ai-node doctor" "$output"
  findings="$(sed -n '/^This inference node is NOT working as configured:/,$p' <<<"$output" | grep '^  - ' | grep -v '^  - no usable GPU provider' || true)"
  [ -z "$findings" ] || fail "onprem-ai-node doctor finds the node wrong: $output"
  grep -q "Control plane reachable through the proxy: yes" <<<"$output" || fail "the node does not reach the control plane through the proxy: $output"

  log "4. A model and its image, downloaded on the inference node"
  add_a_small_deploy_profile
  node_id="$(node_field inference_node_id)"
  output="$(api -X POST "$CONTROL_PLANE_URL/api/v1/inference-nodes/model-artifacts/request-download" -d "$(jq -cn \
    --arg node "$node_id" --arg catalog "$SMALL_CATALOG_ID" '{inference_node_id: $node, model_catalog_id: $catalog, deploy_profile_path: "small-profile"}')")"
  jq -e '.model_image_ids | length == 1' >/dev/null <<<"$output" || fail "the download was not requested: $output"
  image_waits_for_a_restart() { node_artifacts | grep -q "Docker was not restarted after a certificate authority was added"; }
  wait_until 180 "the image download to name the missing restart of Docker" image_waits_for_a_restart
  on inference-node 'sudo systemctl restart docker'
  everything_is_downloaded() {
    node_artifacts | jq -e '[.model_weights_by_id[], .model_images_by_id[]] | length == 2 and all(.[]; .display_state.kind == "downloaded")' >/dev/null
  }
  if ! node_artifacts | jq -e '.model_images_by_id[] | .display_state.kind != "failed"' >/dev/null; then
    api -X POST "$CONTROL_PLANE_URL/api/v1/inference-nodes/model-artifacts/model-images/retry" \
      -d "$(jq -cn --arg node "$node_id" --argjson ids "$(node_artifacts | jq -c .model_image_ids)" '{inference_node_id: $node, model_image_id: $ids[0]}')" >/dev/null
  fi
  wait_until 300 "the model and its image to be downloaded" everything_is_downloaded
  must_have_carried inference-node huggingface.co

  log "5. Both planes update to $RELEASE_B"
  profiles_before="$(catalog_profiles)"
  publish_pointer "$RELEASE_B"
  take_offered_update "$RELEASE_B"
  update_node "$RELEASE_B"
  must_have_carried control-plane get.onprem.ai "(.path | contains(\"$RELEASE_B\"))"
  must_have_carried inference-node get.onprem.ai "(.path | contains(\"$RELEASE_B\"))"
  [[ "$(catalog_profiles)" == "$profiles_before" ]] || fail "the catalogs listed $profiles_before profiles before the update and $(catalog_profiles) after it"

  log "6. Nothing went past the proxy, and nothing shows its password"
  local machine past
  for machine in "${!PROXY_MACHINES[@]}"; do
    past="$(docker exec "machine-e2e-$machine" sh -c "sed -nE 's/.* > ([0-9.]+)\.([0-9]+): .*/\1 port \2/p' /var/log/direct-connections | sort | uniq -c")"
    [[ -z "$past" ]] || fail "the machine $machine tried to connect without the proxy: $past"
    past="$(jq -r --arg client "${PROXY_MACHINES[$machine]}" 'select(.client == $client and .lookup) | .lookup[]' "$WORK/proxy/requests.jsonl" | sort | uniq -c)"
    printf '    names %s looked up, which its name server does not know:\n%s\n' "$machine" "${past:-      none}"
    # The whole journal: sudo writes there what it runs, with every argument.
    no_secret_in "the journal of $machine" "$(on "$machine" 'sudo journalctl --no-pager -o cat')"
  done
  no_secret_in "a service's log" "$(on control-plane 'for one in $(sudo docker ps -q); do sudo docker logs "$one" 2>&1; done')"

  log "E2E PASSED: on two machines without internet access, behind a proxy that inspects TLS and asks for a sign-in, the three steps of the guide were enough: both planes installed with the usual commands and updated from $RELEASE_A to $RELEASE_B; the license server, the model storage, the official catalog, a webhook, a model and an image were reached; a forgotten Docker setting and a missing restart of Docker were named with their fix; nothing went past the proxy, and nothing showed its password."
}
