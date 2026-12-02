#!/bin/sh
# Start walgit with the control plane's secrets. walgit reads its credentials from
# environment variables; the control plane keeps them as secret files, so they are read
# here, into this process's environment only, and never written anywhere.
set -eu
for name in object_storage_access_key object_storage_secret_key; do
    if [ ! -s "/run/secrets/$name" ]; then
        echo "The secret file /run/secrets/$name is missing or empty; sudo onprem-ai-ctl install creates it again." >&2
        exit 1
    fi
done
AWS_ACCESS_KEY_ID="$(cat /run/secrets/object_storage_access_key)"
AWS_SECRET_ACCESS_KEY="$(cat /run/secrets/object_storage_secret_key)"
# The control plane's token: derived from the object storage secret key both already
# hold (control_plane.catalog_git.catalog_git_token), so no secret file of its
# own has to exist before an update. It grants nothing that key does not: the key
# reads and writes this server's bucket directly.
WALGIT_TOKEN_CONTROL_PLANE="$(printf '%s:catalog-git' "$AWS_SECRET_ACCESS_KEY" | sha256sum | cut -c1-64)"
export WALGIT_TOKEN_CONTROL_PLANE AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY
exec tini -- walgit --config /etc/walgit/walgit.toml serve
