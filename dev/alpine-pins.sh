#!/usr/bin/env bash
# The exact Alpine package versions the control plane's images pin, against what
# Alpine's index serves today. Alpine's index holds only the newest build of a
# package, so a pinned version it replaced no longer installs and the image stops
# building. This lists every such pin with the version that replaced it and the
# advisories that name the package, so a person can read them and approve the
# update (SECURITY.md, supply-chain policy: a version younger than 7 days enters
# only under the security exception, with a human's approval).
#
#   dev/alpine-pins.sh            list the pins that moved; exit 1 when one did
#   dev/alpine-pins.sh --update   also rewrite each moved pin to the new version,
#                                 in every Dockerfile that names it; the person
#                                 commits it with the approval in the Dockerfile
#                                 comment and the commit message
#
# Each image's pins are checked inside its own pinned base image, so the answer
# is the index that image's build uses. Read-only unless --update.
set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"
fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }
command -v docker >/dev/null || fail "docker is required and is not on PATH."
command -v python3 >/dev/null || fail "python3 is required and is not on PATH."
update=false
case "${1:-}" in
  "") ;;
  --update) update=true ;;
  *) fail "unknown option $1 (dev/alpine-pins.sh [--update])" ;;
esac

# The Dockerfiles of this repository's images (the catalog's app images keep
# their own), each pin as "dockerfile|base image|package|version".
pins="$(python3 - <<'EOF'
import re, subprocess
files = subprocess.check_output(
    ["git", "ls-files", "*Dockerfile*", ":!planes/control/backend/tests/fixtures/**"], text=True).split()
for path in files:
    text = open(path).read()
    stage_base, args = None, {}
    lines = re.sub(r"\\\n", " ", text).splitlines()
    for line in lines:
        line = line.strip()
        if line.startswith("FROM "):
            words = [w for w in line.split()[1:] if not w.startswith("--")]
            stage_base = words[0] if words else None
            args = {}
        match = re.match(r"ARG ([A-Z0-9_]+)=(\S+)$", line)
        if match:
            args[match.group(1)] = match.group(2)
        if line.startswith("RUN ") and "apk add" in line:
            for token in re.findall(r'"?([a-z0-9][a-z0-9.+_-]*)=([^"\s]+)"?', line):
                package, version = token
                version = re.sub(r"\$\{([A-Z0-9_]+)\}", lambda m: args.get(m.group(1), m.group(0)), version)
                if stage_base and "$" not in version:
                    print(f"{path}|{stage_base}|{package}|{version}")
EOF
)"
[[ -n "$pins" ]] || fail "no pinned apk package found in this repository's Dockerfiles."

moved=()
while IFS= read -r base; do
  packages="$(grep -F "|$base|" <<<"$pins" | cut -d'|' -f3 | sort -u | tr '\n' ' ')"
  # One container per base image: the newest version of each pinned package.
  current="$(docker run --rm --entrypoint sh "$base" -c \
    "apk update -q >/dev/null 2>&1 || exit 3; for p in $packages; do v=\$(apk search -x \"\$p\" | head -n 1); o=\$(apk list \"\$p\" 2>/dev/null | sed -n 's/.*{\\(.*\\)}.*/\\1/p' | head -n 1); echo \"\$p|\${v#\$p-}|\${o:-\$p}\"; done")" ||
    fail "could not read Alpine's index inside $base (no network, or not an Alpine image)."
  while IFS='|' read -r file _ package pinned; do
    served="$(grep "^$package|" <<<"$current" | cut -d'|' -f2)"
    origin="$(grep "^$package|" <<<"$current" | cut -d'|' -f3)"
    [[ -n "$served" ]] || { moved+=("$package|$pinned|(not in the index)|$file|$package"); continue; }
    [[ "$served" == "$pinned" ]] || moved+=("$package|$pinned|$served|$file|${origin:-$package}")
  done < <(grep -F "|$base|" <<<"$pins")
done < <(cut -d'|' -f2 <<<"$pins" | sort -u)

if ((${#moved[@]} == 0)); then
  printf 'Every pinned Alpine package is the version Alpine serves (%d pins).\n' "$(wc -l <<<"$pins")"
  exit 0
fi

printf 'Pinned Alpine packages that Alpine no longer serves:\n'
declare -A seen=()
for entry in "${moved[@]}"; do
  IFS='|' read -r package pinned served file origin <<<"$entry"
  printf '  %-20s %s -> %s   (%s)\n' "$package" "$pinned" "$served" "$file"
  [[ -n "${seen[$origin]:-}" ]] && continue
  seen[$origin]=1
  printf '      advisories: https://security.alpinelinux.org/srcpkg/%s\n' "$origin"
done
printf 'Read each advisory. A version younger than 7 days needs the security exception and a human'"'"'s approval.\n'

if [[ "$update" == true ]]; then
  for entry in "${moved[@]}"; do
    IFS='|' read -r package pinned served file _ <<<"$entry"
    [[ "$served" != "(not in the index)" ]] || fail "$package is no longer in Alpine's index; remove it from $file by hand."
    # Both pin styles: an inline package=version, and the ARG a "${NAME}" names.
    python3 - "$file" "$package" "$pinned" "$served" <<'EOF'
import re, sys
path, package, old, new = sys.argv[1:]
text = open(path).read()
text = re.sub(rf"(?<![a-z0-9-]){re.escape(package)}={re.escape(old)}(?![0-9A-Za-z.+_-])", f"{package}={new}", text)
for arg in re.findall(rf'{re.escape(package)}=\$\{{([A-Z0-9_]+)\}}', text):
    text = re.sub(rf"^ARG {arg}={re.escape(old)}$", f"ARG {arg}={new}", text, flags=re.M)
open(path, "w").write(text)
EOF
  done
  printf 'Updated the pins above. Record the approval in each Dockerfile'"'"'s comment, run dev/gates.sh control-plane-images, then commit.\n'
fi
exit 1
