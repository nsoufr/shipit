#!/usr/bin/env bash
set -euo pipefail
umask 022
export LC_ALL=C

fail() {
    printf '%s\n' "$1" >&2
    exit 1
}

require_clean() {
    local status
    status=$(git status --porcelain=v1 --untracked-files=all --ignore-submodules=none)
    [[ -z "$status" ]] || fail 'Release requires a clean checkout.'
}

# An annotated vX.Y.Z tag at the commit selects version X.Y.Z. Other tags
# keep the development version.
version_tag() {
    local tags=() tag
    while IFS= read -r tag; do
        if [[ "$tag" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
            tags+=("$tag")
        fi
    done < <(git tag --points-at "$commit" --list 'v*')
    if (( ${#tags[@]} > 1 )); then
        fail "Release commit has more than one version tag: ${tags[*]}."
    fi
    if (( ${#tags[@]} == 1 )); then
        [[ "$(git cat-file -t "refs/tags/${tags[0]}")" == tag ]] ||
            fail "Release tag ${tags[0]} must be annotated."
        printf '%s\n' "${tags[0]}"
    fi
}

require_clean
commit=$(git rev-parse --verify 'HEAD^{commit}')
tree=$(git rev-parse --verify "$commit^{tree}")
tag=$(version_tag)
ldflags=()
if [[ -n "$tag" ]]; then
    ldflags=(-ldflags "-X main.version=${tag#v}")
fi
out=bin/releases
[[ ! -L bin && ! -L "$out" ]] || fail 'Release output directory must not be a symbolic link.'
mkdir -p -- "$out"
stage=$(mktemp -d "$out/.stage.XXXXXXXX")
trap 'rm -rf -- "$stage"' EXIT
mkdir -- "$stage/source" "$stage/artifacts"
git archive --format=tar "$commit" | tar -xf - -C "$stage/source"
# Git archive can honor export-ignore and export-subst attributes. Verify the
# extracted source actually matches the tree, including embedded skills.
git ls-tree -rz --full-tree "$commit" > "$stage/tree"
while IFS= read -r -d '' entry; do
    path=${entry#*$'\t'}
    read -r mode type oid <<< "${entry%%$'\t'*}"
    source_file="$stage/source/$path"
    if [[ "$type" != blob || ! -f "$source_file" || -L "$source_file" ]] ||
        [[ "$(git hash-object --no-filters -- "$source_file")" != "$oid" ]]; then
        fail "Release archive differs from Git tree: $path"
    fi
    case "$mode" in
        100644) [[ ! -x "$source_file" ]] ;;
        100755) [[ -x "$source_file" ]] ;;
        *) false ;;
    esac || fail "Release archive has an unexpected file mode: $path"
done < "$stage/tree"

export CGO_ENABLED=0 GOENV=off GOFLAGS= GOEXPERIMENT= GOWORK=off GOTOOLCHAIN=local GOAMD64=v1 GOARM64=v8.0
# The Dockerfile primes the pinned module cache before the offline build.
export GOPROXY=off GOSUMDB=off
platforms=(linux-amd64 linux-arm64 darwin-amd64 darwin-arm64)
binaries=()
for platform in "${platforms[@]}"; do
    binary="shipit-$platform"
    (
        cd -- "$stage/source"
        GOOS="${platform%-*}" GOARCH="${platform#*-}" \
            go build -mod=readonly -trimpath -buildvcs=false "${ldflags[@]}" -o "../artifacts/$binary" ./cmd/shipit
    )
    binaries+=("$binary")
done

native="$stage/artifacts/shipit-$(go env GOHOSTOS)-$(go env GOHOSTARCH)"
release_version=$("$native" version)
[[ "$release_version" =~ ^shipit\ ([0-9]+\.[0-9]+\.[0-9]+[a-zA-Z0-9.+-]*)$ ]] ||
    fail 'Release binary returned an unexpected version.'
version=${BASH_REMATCH[1]}
if [[ -n "$tag" && "$version" != "${tag#v}" ]]; then
    fail "Release binary reports $version, not the tagged ${tag#v}."
fi
go_version=$(go env GOVERSION)
base_image=$(sed -n '1s/^FROM //p' "$stage/source/.devcontainer/Dockerfile")
[[ "$base_image" =~ @sha256:[a-f0-9]{64}$ ]] || fail 'Release requires a pinned container base image.'
{
    printf 'version=%s\n' "$version"
    if [[ -n "$tag" ]]; then
        printf 'tag=%s\n' "$tag"
    fi
    printf 'commit=%s\ntree=%s\ngo=%s\nbuild_base=%s\n' "$commit" "$tree" "$go_version" "$base_image"
    printf 'platform=%s\n' "${platforms[@]}"
} > "$stage/artifacts/RELEASE.txt"
(
    cd -- "$stage/artifacts"
    sha256sum -- "${binaries[@]}" RELEASE.txt > SHA256SUMS
    sha256sum --strict --check SHA256SUMS >&2
)

require_clean
[[ "$(git rev-parse --verify 'HEAD^{commit}')" == "$commit" ]] ||
    fail 'Source commit changed while building the release.'
[[ "$(version_tag)" == "$tag" ]] || fail 'Release tag changed while building the release.'
target="$out/$version-$commit"
# Publish the whole set at once. Never replace an existing directory or file.
chmod 0755 -- "$stage/artifacts"
mv --no-clobber --no-target-directory -- "$stage/artifacts" "$target"
if [[ -d "$stage/artifacts" ]]; then
    [[ -d "$target" && ! -L "$target" ]] ||
        fail "Release conflicts with existing output: $target"
    for file in "${binaries[@]}" RELEASE.txt SHA256SUMS; do
        [[ -f "$target/$file" && ! -L "$target/$file" ]] ||
            fail "Release conflicts with existing output: $target"
    done
    for binary in "${binaries[@]}"; do
        [[ -x "$target/$binary" ]] || fail "Release conflicts with existing output: $target"
    done
    diff -qr -- "$stage/artifacts" "$target" >&2 ||
        fail "Release conflicts with existing output: $target"
fi
printf '%s\n' "$target"
