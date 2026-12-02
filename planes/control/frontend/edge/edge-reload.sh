#!/bin/sh
# Called by inotifyd (edge-entrypoint.sh) for every file renamed into the edge
# certificate directory: $1 the event, $2 the directory, $3 the file. Only the
# writer's last rename of a change, certificates.ready, reloads nginx, so one
# change is one reload. A reload that fails keeps the running configuration
# serving, and nginx's error log says why.
[ "${3:-}" = "certificates.ready" ] || exit 0
nginx -s reload
