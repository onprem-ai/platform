#!/usr/bin/env bash
# Puts the build of a source tree on machines that have a published release, for measuring a
# change before it is released. machines.sh build TREE uses it. Needs Go, jq and Docker buildx on
# the host. The database updates itself when the control plane starts.
#   from-tree.sh parts TREE            build the images and programs into images/parts
#   from-tree.sh control-plane SET     put them on the control plane
#   from-tree.sh inference-node SET    put the node's program on the inference node
# What stays as published: the update job, the catalog's git server and the node's root programs.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
PARTS=$PWD/images/parts
REPOSITORY=platform.registry.onprem.ai/platform/control-plane
on() { docker exec -i "agent-task-$1" sh /machines/inside.sh ssh "$2" "$3"; }

case "${1:-}" in
parts)
  rm -rf "$PARTS" && mkdir -p "$PARTS"
  cd "$2"
  version=$(sed -n 's/^version = "\(.*\)"$/\1/p' VERSION.toml)
  components=$(grep -v '^#\|^$\|^update-job|' release/control-plane-images.txt | cut -d '|' -f 1)
  building=()
  for component in $components; do
    IMAGE_VERSION=$version release/build-image.sh "$component" amd64 "from-tree-$component:dev" >"$PARTS/$component.log" 2>&1 &
    building+=($!)
  done
  (cd planes/control/ctl && CGO_ENABLED=0 go build -trimpath -o "$PARTS/onprem-ai-ctl" ./cmd/onprem-ai-ctl) &
  building+=($!)
  (cd planes/inference/lifecycle-manager && CGO_ENABLED=1 go build -trimpath -o "$PARTS/onprem-ai-node" ./cmd/onprem-ai-node 2>"$PARTS/onprem-ai-node.log") &
  building+=($!)
  for one in "${building[@]}"; do wait "$one" || { echo "a build failed: see $PARTS/*.log" >&2; exit 1; }; done
  # Every image by a digest, as the renderer wants it; then this tree's own by their names here.
  none=sha256:$(printf '0%.0s' {1..64})
  for component in $components update-job; do
    printf '{"component": "%s", "reference": "%s/%s:v%s", "digest": "%s"}\n' "$component" "$REPOSITORY" "$component" "$version" "$none"
  done >"$PARTS/images"
  built=()
  for component in $components; do built+=("from-tree-$component:dev"); done
  docker save "${built[@]}" >"$PARTS/images.tar"
  echo "$components" >"$PARTS/components"
  pwd >"$PARTS/tree"
  ;;
control-plane)
  installed=/opt/onprem-ai/control-plane
  git=$(on "$2" control-plane "grep -om1 'catalog-git@sha256:[0-9a-f]*' $installed/compose.yaml" </dev/null)
  { cat "$PARTS/images"; printf '{"component": "catalog-git", "reference": "%s/catalog-git:v0", "digest": "%s"}\n' "$REPOSITORY" "${git#*@}"; } | jq -s . >"$PARTS/images.json"
  bash "$(cat "$PARTS/tree")/planes/control/deploy/render-compose.sh" --images "$PARTS/images.json" --output "$PARTS/compose.yaml"
  while read -r component; do
    sed -i -E "s#$REPOSITORY/$component@sha256:0+#from-tree-$component:dev#" "$PARTS/compose.yaml"
  done <"$PARTS/components"
  on "$2" control-plane 'sudo docker load' <"$PARTS/images.tar" >/dev/null
  tar -C "$PARTS" -c onprem-ai-ctl compose.yaml | on "$2" control-plane "sudo systemctl stop onprem-ai-control-plane &&
    sudo tar -C /tmp --no-same-owner -x && sudo install -m 755 /tmp/onprem-ai-ctl $installed/bin/onprem-ai-ctl &&
    sudo install -m 644 /tmp/compose.yaml $installed/compose.yaml && sudo rm /tmp/onprem-ai-ctl /tmp/compose.yaml &&
    sudo systemctl start onprem-ai-control-plane && sudo onprem-ai-ctl start >/tmp/start.log 2>&1 || { tail /tmp/start.log; exit 1; }"
  ;;
inference-node)
  # shellcheck disable=SC2016 # expanded on the machine
  on "$2" inference-node 'cat >/tmp/node && sudo install -o onprem-ai -g onprem-ai -m 755 /tmp/node "$(sudo readlink -f /opt/onprem-ai/inference-node/current)/onprem-ai-node" &&
    rm /tmp/node && sudo systemctl restart onprem-ai-inference-node' <"$PARTS/onprem-ai-node"
  ;;
*) sed -n '2,9p' "$0"; exit 2 ;;
esac
