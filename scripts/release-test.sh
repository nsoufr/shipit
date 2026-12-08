#!/usr/bin/env bash
set -euo pipefail

release_script="$(pwd -P)/scripts/release.sh"
scratch=$(mktemp -d /tmp/shipit-release-test.XXXXXXXX)
trap 'rm -rf -- "$scratch"' EXIT
git clone --quiet --shared --no-checkout . "$scratch/source"
cd "$scratch/source"
git checkout --quiet --detach HEAD
source_commit=$(git rev-parse HEAD)
source_tree=$(git rev-parse 'HEAD^{tree}')

fail_with() {
    local message=$1
    if bash "$release_script" > "$scratch/rejected.log" 2>&1; then
        printf '%s\n' "Release unexpectedly succeeded: $message" >&2
        exit 1
    fi
    cat "$scratch/rejected.log"
    grep -Fx -- "$message" "$scratch/rejected.log"
}

expect_header() {
    local binary=$1 offset=$2 length=$3 expected=$4 actual
    actual=$(od -An -v -tx1 -j "$offset" -N "$length" "$binary" | tr -d ' \n')
    printf '%s offset %s: %s\n' "$binary" "$offset" "$actual"
    test "$actual" = "$expected"
}

touch unexpected.txt
fail_with 'Release requires a clean checkout.'
rm unexpected.txt
printf '\nDirty tracked content.\n' >> PRODUCT.md
git add PRODUCT.md
fail_with 'Release requires a clean checkout.'
git restore --staged --worktree -- PRODUCT.md
printf 'PRODUCT.md export-ignore\n' > .git/info/attributes
fail_with 'Release archive differs from Git tree: PRODUCT.md'
rm .git/info/attributes

first=$(bash "$release_script")
bash "$release_script"
test "$first" = "bin/releases/0.1.0-dev-$source_commit"
(
    cd "$first"
    sha256sum --strict --check SHA256SUMS
    grep -Fx "version=0.1.0-dev" RELEASE.txt
    grep -Fx "commit=$source_commit" RELEASE.txt
    grep -Fx "tree=$source_tree" RELEASE.txt
    expect_header shipit-linux-amd64 0 6 7f454c460201
    expect_header shipit-linux-amd64 18 2 3e00
    expect_header shipit-linux-arm64 0 6 7f454c460201
    expect_header shipit-linux-arm64 18 2 b700
    expect_header shipit-darwin-amd64 0 8 cffaedfe07000001
    expect_header shipit-darwin-arm64 0 8 cffaedfe0c000001
    native_arch=$(go env GOHOSTARCH)
    test "$(./shipit-linux-"$native_arch" version)" = 'shipit 0.1.0-dev'
)

mv -- "$first" "$scratch/first"
second=$(bash "$release_script")
diff -qr -- "$scratch/first" "$second"
printf 'unexpected\n' >> "$second/RELEASE.txt"
cp -- "$second/RELEASE.txt" "$scratch/tampered"
fail_with "Release conflicts with existing output: $second"
cmp -- "$scratch/tampered" "$second/RELEASE.txt"
test -z "$(find bin/releases -maxdepth 1 -name '.stage.*' -print)"
printf 'Release source, executables, reproducibility and conflict preservation verified.\n'
