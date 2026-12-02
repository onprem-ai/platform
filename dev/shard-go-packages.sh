#!/usr/bin/env bash
# Print the Go packages of one shard of the module in the current directory, one
# import path per line, for `go test $(dev/shard-go-packages.sh <index> <count>)`.
#
# Usage: dev/shard-go-packages.sh <shard index> <shard count>
#
# The continuous integration runs the inference node's race suite as parallel
# jobs (component-tests.yml and publish.yml). Every package lands in exactly one
# shard, so the shards together are always the whole suite. Packages are assigned
# by the size of their test files, largest first, each to the shard with the
# fewest bytes so far: the alternate pick this replaces put the slowest packages
# in one shard (6.6 against 3.7 minutes on v5.9.0-rc.1). The assignment depends
# only on the files, so a rerun of a shard tests the same packages.
set -euo pipefail

if (($# != 2)) || ! [[ "$1" =~ ^[0-9]+$ && "$2" =~ ^[1-9][0-9]*$ ]] || (($1 >= $2)); then
  echo "Usage: $0 <shard index> <shard count>, the index below the count" >&2
  exit 2
fi
index="$1" count="$2"

# "<test bytes> <import path>" per package, the largest first (the import path
# breaks ties, so the order never depends on the file system).
go list -f '{{.ImportPath}} {{.Dir}} {{join .TestGoFiles " "}} {{join .XTestGoFiles " "}}' ./... |
  while read -r package directory files; do
    bytes=0
    for file in $files; do bytes=$((bytes + $(stat -c %s "$directory/$file"))); done
    printf '%s %s\n' "$bytes" "$package"
  done |
  sort -k1,1nr -k2,2 |
  awk -v index_="$index" -v count="$count" '
    BEGIN { for (s = 0; s < count; s++) load[s] = 0 }
    {
      target = 0
      for (s = 1; s < count; s++) if (load[s] < load[target]) target = s
      load[target] += $1
      if (target == index_) { print $2; found = 1 }
    }
    END { if (!found) { print "shard " index_ " of " count " has no package" > "/dev/stderr"; exit 1 } }
  '
