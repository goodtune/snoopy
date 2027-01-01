#!/usr/bin/env bash
# Fails if a program needs a newer glibc than the packages say
# (.goreleaser.yaml, "depends"): what a cgo build needs follows from the
# machine it is built on. Usage: scripts/check-glibc.sh PROGRAM MAX
set -euo pipefail
need=$(grep -aoE 'GLIBC_[0-9]+\.[0-9.]*[0-9]' "$1" | sed 's/GLIBC_//' | sort -Vu | tail -n 1)
echo "$1 needs glibc $need"
[ "$(printf '%s\n%s\n' "$need" "$2" | sort -V | tail -n 1)" = "$2" ] || {
  echo "that is newer than $2" >&2
  exit 1
}
