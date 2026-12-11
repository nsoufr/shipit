#!/usr/bin/env bash
set -euo pipefail

scripts="$(pwd -P)/scripts"
release_script="$scripts/release.sh"
scratch=$(mktemp -d /tmp/shipit-release-test.XXXXXXXX)
trap 'rm -rf -- "$scratch"' EXIT
git clone --quiet --shared --no-checkout . "$scratch/source"
cd "$scratch/source"
git checkout --quiet --detach HEAD
# Start untagged: version tags in the source repository must not leak in.
git tag --list | xargs -r git tag --delete > /dev/null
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

# Exercise the journey's actual staging entry point against incomplete and
# invalid copies of the inventory. Each rejection must precede installation.
cp -- "$first/SHA256SUMS" "$scratch/inventory"
mkdir -- "$scratch/journey"
reject_inventory() {
    local scenario=$1 diagnostic=$2
    if bash "$scripts/cli-test-stage.sh" compile "$scratch/journey" release-journey '' "$source_commit" \
        > "$scratch/journey.log" 2>&1; then
        printf 'Release journey unexpectedly staged the package (%s).\n' "$scenario" >&2
        exit 1
    fi
    test ! -e "$scratch/journey/shipit"
    printf 'Release journey rejected %s:\n' "$scenario"
    cat "$scratch/journey.log"
    grep -Fx -- "$diagnostic" "$scratch/journey.log"
}

inventory_error='Release checksum inventory must contain exactly one entry for each of the four executables and RELEASE.txt.'
sed "/  shipit-linux-$(go env GOHOSTARCH)$/d" "$scratch/inventory" > "$first/SHA256SUMS"
reject_inventory 'missing native executable digest' "$inventory_error"

cp -- "$scratch/inventory" "$first/SHA256SUMS"
head -n 1 "$scratch/inventory" >> "$first/SHA256SUMS"
reject_inventory 'duplicate digest' "$inventory_error"

cp -- "$scratch/inventory" "$first/SHA256SUMS"
(
    cd "$first"
    cp -- RELEASE.txt extra.txt
    sha256sum -- extra.txt >> SHA256SUMS
)
reject_inventory 'extra checksum subject' "$inventory_error"
rm -- "$first/extra.txt"

sed '1s/^./z/' "$scratch/inventory" > "$first/SHA256SUMS"
reject_inventory 'malformed digest' "$inventory_error"

sed '1s/^[0-9a-f]*/0000000000000000000000000000000000000000000000000000000000000000/' \
    "$scratch/inventory" > "$first/SHA256SUMS"
reject_inventory 'digest mismatch' 'shipit-linux-amd64: FAILED'
cp -- "$scratch/inventory" "$first/SHA256SUMS"

mv -- "$first" "$scratch/first"
second=$(bash "$release_script")
diff -qr -- "$scratch/first" "$second"
printf 'unexpected\n' >> "$second/RELEASE.txt"
cp -- "$second/RELEASE.txt" "$scratch/tampered"
fail_with "Release conflicts with existing output: $second"
cmp -- "$scratch/tampered" "$second/RELEASE.txt"
test -z "$(find bin/releases -maxdepth 1 -name '.stage.*' -print)"
rm -rf -- "$second"

# A clean checkout at an annotated vX.Y.Z tag builds version X.Y.Z. Other
# tags keep the development version.
git_tag() {
    git -c user.name='Shipit release test' -c user.email=release-test@example.invalid \
        -c tag.gpgSign=false tag "$@"
}
git_tag --annotate v1.2 --message 'Not a release version'
git_tag --annotate release-1 --message 'Not a version tag'
dev=$(bash "$release_script")
test "$dev" = "bin/releases/0.1.0-dev-$source_commit"
if grep -q '^tag=' "$dev/RELEASE.txt"; then
    printf 'An untagged release recorded a tag.\n' >&2
    exit 1
fi
git_tag v9.8.7
fail_with 'Release tag v9.8.7 must be annotated.'
git tag --delete v9.8.7 > /dev/null
git_tag --annotate v9.8.7 --message 'Release 9.8.7'
git_tag --annotate v9.8.8 --message 'Another release'
fail_with 'Release commit has more than one version tag: v9.8.7 v9.8.8.'
git tag --delete v9.8.8 > /dev/null
tagged=$(bash "$release_script")
test "$tagged" = "bin/releases/9.8.7-$source_commit"
test "$(bash "$release_script")" = "$tagged"
(
    cd "$tagged"
    sha256sum --strict --check SHA256SUMS
    grep -Fx 'version=9.8.7' RELEASE.txt
    grep -Fx 'tag=v9.8.7' RELEASE.txt
    grep -Fx "commit=$source_commit" RELEASE.txt
    grep -Fx "tree=$source_tree" RELEASE.txt
    native_arch=$(go env GOHOSTARCH)
    test "$(./shipit-linux-"$native_arch" version)" = 'shipit 9.8.7'
    test "$(./shipit-linux-"$native_arch" --json version)" = '{"version":"9.8.7"}'
)
test "$("$dev/shipit-linux-$(go env GOHOSTARCH)" version)" = 'shipit 0.1.0-dev'
printf 'Release source, executables, reproducibility, tagged versions and conflict preservation verified.\n'
