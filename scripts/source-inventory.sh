#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C

root=$(pwd -P)
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

# Start with files on disk because ./... omits packages and files excluded by
# the current platform or build tags. Keep Git, tooling, and fixture data out.
find "$root" \( -type d \( -name .git -o -name testdata -o -name vendor \
    -o -path "$root/.shipit-dev" -o -path "$root/artifacts" \) -prune \) \
    -o \( \( -type f -o -type l \) -name '*.go' ! -name '*_test.go' -print \) \
    | sort > "$scratch/production"
go list -f '{{range .GoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}{{range .CgoFiles}}{{$.Dir}}/{{.}}{{"\n"}}{{end}}' ./... \
    | sed '/^$/d' | sort > "$scratch/selected"
comm -23 "$scratch/production" "$scratch/selected" > "$scratch/missing"

platform=$(go env GOOS GOARCH | paste -sd / -)
print_files() {
    while IFS= read -r file; do
        printf '  %s\n' "${file#"$root"/}"
    done < "$1"
}
printf 'Production Go sources selected for %s:\n' "$platform"
print_files "$scratch/selected"
if [[ -s "$scratch/missing" ]]; then
    printf 'Production Go sources missing coverage and security evidence on %s:\n' "$platform"
    print_files "$scratch/missing"
    exit 1
fi
