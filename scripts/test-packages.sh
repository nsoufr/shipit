#!/usr/bin/env bash
set -euo pipefail

# The host Make targets also run cmd/shipit in its own PID namespace.
module=$(go list -m)
packages=$(go list ./... | awk -v cli="$module/cmd/shipit" '$0 != cli')
mapfile -t packages <<< "$packages"
go test -count=1 "$@" "${packages[@]}"
