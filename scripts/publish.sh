#!/usr/bin/env bash
# Publish a verified tagged release to GitHub Releases with gh.
#
#   make publish VERSION=vX.Y.Z [PUBLISH=1] [REPO=OWNER/NAME]
#
# Requires a clean checkout at the annotated tag, the verified output of
# make release for that commit and an authenticated gh. Creates a draft
# release unless PUBLISH=1. Refuses when the tag already has a release with
# different assets. Runs on the host; the build container has no network.
set -euo pipefail
export LC_ALL=C

fail() {
    printf '%s\n' "$1" >&2
    exit 1
}

version=${VERSION:-}
repo=${REPO:-nsoufr/shipit}
semver='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
[[ "$version" =~ $semver ]] || fail 'Set VERSION=vX.Y.Z to the annotated release tag.'
[[ "$repo" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || fail 'Set REPO=OWNER/NAME.'
case "${PUBLISH:-}" in
    '' | 0) draft=1 ;;
    1) draft=0 ;;
    *) fail 'Set PUBLISH=1 to publish, or leave it unset for a draft release.' ;;
esac
number=${version#v}

cd -- "$(git rev-parse --show-toplevel)"
[[ -z "$(git status --porcelain=v1 --untracked-files=all --ignore-submodules=none)" ]] ||
    fail 'Publish requires a clean checkout.'
[[ "$(git cat-file -t "refs/tags/$version" 2>/dev/null || true)" == tag ]] ||
    fail "$version must be an annotated tag in this repository."
commit=$(git rev-parse --verify 'HEAD^{commit}')
[[ "$(git rev-parse --verify "refs/tags/$version^{commit}")" == "$commit" ]] ||
    fail "HEAD is not at $version. Check out the tag before publishing."

release=bin/releases/$number-$commit
[[ -d "$release" && ! -L "$release" ]] ||
    fail "Run make release at $version first: $release is missing."
binaries=(shipit-darwin-amd64 shipit-darwin-arm64 shipit-linux-amd64 shipit-linux-arm64)
expected="RELEASE.txt SHA256SUMS ${binaries[*]}"
list_files() {
    (cd -- "$1" && find . -mindepth 1 -maxdepth 1 | sed 's|^\./||' | sort | tr '\n' ' ')
}
actual=$(list_files "$release")
[[ "$actual" == "$expected " ]] ||
    fail "$release must hold exactly the four executables, RELEASE.txt and SHA256SUMS."
for file in RELEASE.txt SHA256SUMS "${binaries[@]}"; do
    [[ -f "$release/$file" && ! -L "$release/$file" ]] || fail "$release/$file is not a regular file."
done
awk '
    {
        digest = substr($0, 1, 64)
        separator = substr($0, 65, 2)
        subject = substr($0, 67)
        if (digest !~ /^[0-9a-f]+$/ || length(digest) != 64 || separator != "  " ||
            subject !~ /^(shipit-(linux|darwin)-(amd64|arm64)|RELEASE[.]txt)$/ || seen[subject]++)
            exit 1
    }
    END { if (NR != 5) exit 1 }
' "$release/SHA256SUMS" ||
    fail 'SHA256SUMS must contain exactly one entry for each of the four executables and RELEASE.txt.'
if command -v sha256sum > /dev/null; then
    check=(sha256sum --check --status)
else
    check=(shasum -a 256 --check --status)
fi
(cd -- "$release" && "${check[@]}" SHA256SUMS) || fail "Release checksums do not verify in $release."
for line in "version=$number" "tag=$version" "commit=$commit"; do
    grep -Fqx -- "$line" "$release/RELEASE.txt" || fail "RELEASE.txt does not record $version at $commit."
done
case "$(uname -s)-$(uname -m)" in
    Linux-x86_64) native=shipit-linux-amd64 ;;
    Linux-aarch64 | Linux-arm64) native=shipit-linux-arm64 ;;
    Darwin-x86_64) native=shipit-darwin-amd64 ;;
    Darwin-arm64) native=shipit-darwin-arm64 ;;
    *) native= ;;
esac
if [[ -n "$native" ]]; then
    [[ "$("$release/$native" version)" == "shipit $number" ]] ||
        fail "$native does not report shipit $number."
fi

command -v gh > /dev/null || fail 'Publishing requires gh (https://cli.github.com).'
gh auth status --hostname github.com > /dev/null 2>&1 ||
    fail 'gh is not authenticated. Run gh auth login with access to the repository.'

scratch=$(mktemp -d "${TMPDIR:-/tmp}/shipit-publish.XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
mkdir -- "$scratch/assets" "$scratch/existing"
cp -p -- "$release"/* "$scratch/assets/"
cp -p -- scripts/install.sh "$scratch/assets/install.sh"
assets=(RELEASE.txt SHA256SUMS install.sh "${binaries[@]}")

if is_draft=$(gh release view "$version" --repo "$repo" --json isDraft --jq .isDraft 2> "$scratch/view.err"); then
    gh release download "$version" --repo "$repo" --dir "$scratch/existing" ||
        fail "Unable to download the existing assets of $version. Nothing was changed."
    existing=$(list_files "$scratch/existing")
    wanted=$(printf '%s\n' "${assets[@]}" | sort | tr '\n' ' ')
    same=1
    [[ "$existing" == "$wanted" ]] || same=0
    if (( same )); then
        for file in "${assets[@]}"; do
            cmp -s -- "$scratch/assets/$file" "$scratch/existing/$file" || same=0
        done
    fi
    (( same )) || fail "Release $version already exists with different assets. Nothing was changed."
    if [[ "$is_draft" == true && "$draft" == 0 ]]; then
        gh release edit "$version" --repo "$repo" --draft=false
        printf 'Published the existing draft release %s of %s.\n' "$version" "$repo"
    else
        printf 'Release %s of %s already has these assets (draft: %s).\n' "$version" "$repo" "$is_draft"
    fi
    exit 0
fi
grep -qi 'release not found' "$scratch/view.err" || {
    cat "$scratch/view.err" >&2
    fail "Unable to check for an existing release $version. Nothing was changed."
}

create=(gh release create "$version" --repo "$repo" --verify-tag --title "Shipit $number"
    --notes-file "$scratch/assets/RELEASE.txt")
if (( draft )); then
    create+=(--draft)
fi
for file in "${assets[@]}"; do
    create+=("$scratch/assets/$file")
done
"${create[@]}"
if (( draft )); then
    printf 'Created draft release %s of %s. Review it, then run make publish VERSION=%s PUBLISH=1.\n' \
        "$version" "$repo" "$version"
else
    printf 'Published release %s of %s.\n' "$version" "$repo"
fi
