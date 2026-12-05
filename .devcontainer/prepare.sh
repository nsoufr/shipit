#!/usr/bin/env bash
set -euo pipefail

workspace=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
if command -v sha256sum >/dev/null; then
    digest=$(printf '%s' "$workspace" | sha256sum)
else
    digest=$(printf '%s' "$workspace" | shasum -a 256)
fi
project="contribyard-shipit-${digest:0:24}"
uid=$(id -u)
gid=$(id -g)

# Keep the host paths of the checkout and common Git directory inside the
# container so linked-worktree pointers can resolve without a parent bind.
git_common_dir=
if [[ -f "$workspace/.git" || -L "$workspace/.git" ]]; then
    git_common_dir=$(git -C "$workspace" rev-parse --path-format=absolute --git-common-dir)
fi

# Compose interpolates dollar signs even inside YAML string literals.
yaml_string() {
    local value=$1
    value=${value//\/\\}
    value=${value//\"/\\\"}
    value=${value//\$/\$\$}
    value=${value//$'\n'/\\n}
    value=${value//$'\r'/\\r}
    value=${value//$'\t'/\\t}
    printf '"%s"' "$value"
}

config_dir="$workspace/.devcontainer"
temp=$(mktemp "$config_dir/.compose.XXXXXXXX")
trap 'rm -f -- "$temp"' EXIT
{
    cat <<EOF
name: $project
x-image: &image contribyard/shipit-dev:$project
x-dev-labels: &dev-labels
  devcontainer.local_folder: $(yaml_string "$workspace")
  devcontainer.config_file: $(yaml_string "$config_dir/devcontainer.json")
x-build-args: &build-args
  USER_UID: "$uid"
  USER_GID: "$gid"
  SHIPIT_WORKSPACE: $(yaml_string "$workspace")
x-workspace: &workspace
  type: bind
  source: ..
  target: $(yaml_string "$workspace")
  bind:
    create_host_path: false
x-dev-mounts: &dev-mounts
  - *workspace
EOF
    if [[ -n "$git_common_dir" ]]; then
        cat <<EOF
  - type: bind
    source: $(yaml_string "$git_common_dir")
    target: $(yaml_string "$git_common_dir")
    bind:
      create_host_path: false
EOF
    fi
    cat "$config_dir/compose.yaml.in"
} > "$temp"
mv -f -- "$temp" "$config_dir/compose.yaml"
