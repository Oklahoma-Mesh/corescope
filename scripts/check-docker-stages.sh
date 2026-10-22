#!/bin/bash
# Builds each Go stage of the Dockerfile without Docker. For every
# "WORKDIR /build/<name>" stage it copies exactly the paths that stage's COPY
# lines name into a scratch tree, then runs go build there, so an internal
# module the Dockerfile forgets to copy fails here the way it fails in CI.
#
#   scripts/check-docker-stages.sh [checkout]   (default: the current directory)
src=$(realpath "${1:-.}")
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
# One line per COPY inside a build stage: the stage, its sources, the
# destination last.
awk '/^FROM /{stage=""} /^WORKDIR \/build\//{stage=$2} stage && /^COPY / && $2 !~ /^--/ {$1=stage; print}' \
  "$src/Dockerfile" > "$out/copies"
status=0
for stage in $(cut -d' ' -f1 "$out/copies" | sort -u); do
  wd=$out$stage
  mkdir -p "$wd"
  while read -r -a f; do
    [ "${f[0]}" = "$stage" ] || continue
    n=${#f[@]}
    to=${f[$((n-1))]}
    mkdir -p "$wd/$to"
    for ((i = 1; i < n - 1; i++)); do
      if [ -d "$src/${f[$i]}" ]; then cp -r "$src/${f[$i]}/." "$wd/$to/"; else cp "$src/${f[$i]}" "$wd/$to/"; fi
    done
  done < "$out/copies"
  if msg=$(cd "$wd" && go build -o /dev/null . 2>&1); then
    echo "OK   $stage"
  else
    echo "FAIL $stage"
    echo "$msg" | tail -4
    status=1
  fi
done
exit $status
