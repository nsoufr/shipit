#!/bin/sh
# Install or upgrade Shipit from a GitHub release of a private repository.
#
#   install.sh [--version vX.Y.Z] [--repo OWNER/NAME] [--prefix DIR] [--force]
#              [--config-dir DIR] [--data-dir DIR] [--runtime-dir DIR]
#              [--backup-dir DIR]
#
# Downloads use an authenticated gh, or else GITHUB_TOKEN or GH_TOKEN with
# read access to the repository. The token is sent only to the GitHub API.
# See the README section "Install from a release".
set -eu
umask 022
LC_ALL=C
export LC_ALL

# The whole script is one function so that sh parses it completely before
# running anything when it arrives on a pipe.
main() {
    repo=nsoufr/shipit
    tag=
    prefix=
    force=0
    opt_config=
    opt_data=
    opt_runtime=
    backup_dir=
    api_url=https://api.github.com

    download=
    staged=
    daemon_stopped=0

    say() { printf '%s\n' "$*"; }
    fail() {
        printf 'install.sh: %s\n' "$*" >&2
        exit 1
    }
    usage() {
        printf 'install.sh: %s\n' "$1" >&2
        printf '%s\n' 'Usage: install.sh [--version vX.Y.Z] [--repo OWNER/NAME] [--prefix DIR] [--force]' \
            '                  [--config-dir DIR] [--data-dir DIR] [--runtime-dir DIR] [--backup-dir DIR]' >&2
        exit 2
    }

    cleanup() {
        if [ -n "$staged" ]; then rm -f -- "$staged"; fi
        if [ -n "$download" ]; then rm -rf -- "$download"; fi
    }
    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM

    while [ $# -gt 0 ]; do
        case "$1" in
            --version | --repo | --prefix | --config-dir | --data-dir | --runtime-dir | --backup-dir)
                if [ $# -lt 2 ] || [ -z "$2" ]; then usage "$1 needs a value."; fi
                case "$1" in
                    --version) tag=$2 ;;
                    --repo) repo=$2 ;;
                    --prefix) prefix=$2 ;;
                    --config-dir) opt_config=$2 ;;
                    --data-dir) opt_data=$2 ;;
                    --runtime-dir) opt_runtime=$2 ;;
                    --backup-dir) backup_dir=$2 ;;
                esac
                shift 2
                ;;
            --force)
                force=1
                shift
                ;;
            -h | --help)
                sed -n '2,11p' "$0" 2>/dev/null | sed 's/^# \{0,1\}//'
                exit 0
                ;;
            *) usage "Unknown argument: $1" ;;
        esac
    done

    case "$tag" in
        '' | latest) tag= ;;
        v*) ;;
        *) tag=v$tag ;;
    esac
    if [ -n "$tag" ] && ! printf '%s\n' "$tag" | grep -Eqx 'v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)'; then
        usage "--version must be vX.Y.Z or latest."
    fi
    printf '%s\n' "$repo" | grep -Eqx '[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+' || usage "--repo must be OWNER/NAME."

    home_dir() {
        case "${HOME:-}" in
            /*) ;;
            *) fail "HOME is not set; pass the directory options explicitly." ;;
        esac
        printf '%s\n' "$HOME"
    }
    absolute() {
        case "$1" in /*) printf '%s\n' "$1" ;; *) printf '%s/%s\n' "$(pwd -P)" "$1" ;; esac
    }

    # Platform.
    os=$(uname -s)
    arch=$(uname -m)
    case "$os" in
        Linux) os=linux ;;
        Darwin) os=darwin ;;
        *) fail "Unsupported operating system: $os. Shipit releases support Linux and macOS." ;;
    esac
    case "$arch" in
        x86_64 | amd64) arch=amd64 ;;
        aarch64 | arm64) arch=arm64 ;;
        *) fail "Unsupported architecture: $arch. Shipit releases support amd64 and arm64." ;;
    esac
    # A shell translated by Rosetta reports x86_64 on Apple silicon.
    if [ "$os" = darwin ] && [ "$arch" = amd64 ] && command -v sysctl >/dev/null 2>&1 &&
        [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ]; then
        arch=arm64
    fi
    asset=shipit-$os-$arch

    if [ -z "$prefix" ]; then prefix=$(home_dir)/.local/bin; fi
    prefix=$(absolute "$prefix")
    target=$prefix/shipit
    if [ -L "$target" ] || { [ -e "$target" ] && [ ! -f "$target" ]; }; then
        fail "$target is not a regular file. Replace it manually or choose another --prefix."
    fi

    sha256() {
        if command -v sha256sum >/dev/null 2>&1; then
            sha256sum -- "$1" | cut -d ' ' -f 1
        elif command -v shasum >/dev/null 2>&1; then
            shasum -a 256 -- "$1" | cut -d ' ' -f 1
        else
            fail "Neither sha256sum nor shasum is available to verify the download."
        fi
    }

    # Download through an authenticated gh, else through the REST API with a token.
    download=$(mktemp -d "${TMPDIR:-/tmp}/shipit-install.XXXXXX")
    transport=
    if command -v gh >/dev/null 2>&1 && gh auth status --hostname github.com >/dev/null 2>&1; then
        transport=gh
    elif [ -n "${GITHUB_TOKEN:-}${GH_TOKEN:-}" ]; then
        transport=token
    else
        fail "No GitHub access. Run gh auth login, or set GITHUB_TOKEN to a token that can read $repo."
    fi

    if [ "$transport" = gh ]; then
        if [ -z "$tag" ]; then
            tag=$(gh release view --repo "$repo" --json tagName --jq .tagName) ||
                fail "Unable to find the latest release of $repo."
        fi
        gh release download "$tag" --repo "$repo" --dir "$download" \
            --pattern "$asset" --pattern SHA256SUMS --pattern RELEASE.txt ||
            fail "Unable to download $asset, SHA256SUMS and RELEASE.txt from release $tag of $repo."
    else
        token=${GITHUB_TOKEN:-${GH_TOKEN:-}}
        case "$token" in
            *[!A-Za-z0-9_]*) fail "GITHUB_TOKEN or GH_TOKEN contains unexpected characters." ;;
        esac
        proto='=https'
        if [ -n "${SHIPIT_INSTALL_API_URL:-}" ]; then
            # Test-only override for a loopback fake of the GitHub API.
            printf '%s\n' "$SHIPIT_INSTALL_API_URL" | grep -Eqx 'http://127\.0\.0\.1:[0-9]+' ||
                fail "SHIPIT_INSTALL_API_URL may only name a loopback test server."
            api_url=$SHIPIT_INSTALL_API_URL
            proto='=http,https'
        fi
        command -v curl >/dev/null 2>&1 || fail "curl is required to download with a token."

        # The token travels on curl's standard input, never in its arguments, and
        # only to the API host. Redirected asset downloads carry no credentials.
        api() {
            printf 'header = "Authorization: Bearer %s"\n' "$token" |
                curl --config - --silent --show-error --proto "$proto" --max-redirs 0 \
                    --header "Accept: $1" --header 'X-GitHub-Api-Version: 2022-11-28' \
                    --output "$2" --write-out '%{http_code} %{redirect_url}' "$3"
        }
        api_json() {
            reply=$(api application/vnd.github+json "$1" "$2") || fail "Unable to reach the GitHub API."
            case "$reply" in
                200\ *) ;;
                401\ * | 403\ *) fail "GitHub refused the token. It needs read access to $repo." ;;
                404\ *) fail "Release ${tag:-latest} of $repo was not found, or the token cannot read it." ;;
                *) fail "The GitHub API returned HTTP ${reply%% *}." ;;
            esac
        }
        if [ -z "$tag" ]; then
            api_json "$download/release.json" "$api_url/repos/$repo/releases/latest"
            tag=$(tr -d '\n' < "$download/release.json" | grep -Eo '"tag_name": *"[^"]*"' | head -n 1 |
                sed 's/.*"\([^"]*\)"$/\1/')
        else
            api_json "$download/release.json" "$api_url/repos/$repo/releases/tags/$tag"
        fi
        # Pair each asset's API id with its download name. Only the numeric id is
        # used; the request URL is built here so the token stays on the API host.
        tr -d '\n' < "$download/release.json" |
            grep -Eo '"(url|browser_download_url)": *"[^"]*"' |
            awk '
                /"url":/ && match($0, /\/releases\/assets\/[0-9]+"$/) {
                    id = substr($0, RSTART + 17, RLENGTH - 18)
                    next
                }
                /"browser_download_url":/ && id != "" {
                    name = $0
                    sub(/"$/, "", name)
                    sub(/.*\//, "", name)
                    print id, name
                    id = ""
                }
            ' > "$download/assets"
        for name in "$asset" SHA256SUMS RELEASE.txt; do
            id=$(awk -v name="$name" '$2 == name { print $1 }' "$download/assets")
            case "$id" in
                '' | *[!0-9]*) fail "Release $tag of $repo has no single $name asset." ;;
            esac
            reply=$(api application/octet-stream "$download/$name" "$api_url/repos/$repo/releases/assets/$id") ||
                fail "Unable to download $name."
            case "$reply" in
                200\ *) ;;
                301\ * | 302\ * | 303\ * | 307\ * | 308\ *)
                    location=${reply#* }
                    curl --silent --show-error --fail --proto "$proto" --location --proto-redir "$proto" \
                        --output "$download/$name" "$location" || fail "Unable to download $name."
                    ;;
                *) fail "Downloading $name returned HTTP ${reply%% *}." ;;
            esac
        done
        unset token
    fi

    # Verify the executable and the manifest against SHA256SUMS and the tag.
    printf '%s\n' "$tag" | grep -Eqx 'v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)' ||
        fail "Release ${tag:-latest} of $repo is not a vX.Y.Z release."
    version=${tag#v}
    for name in "$asset" SHA256SUMS RELEASE.txt; do
        [ -f "$download/$name" ] || fail "The release download lacks $name."
    done
    for name in "$asset" RELEASE.txt; do
        expected=$(awk -v name="$name" '
            (substr($0, 65, 2) == "  " || substr($0, 65, 2) == " *") && substr($0, 67) == name { n++; digest = substr($0, 1, 64) }
            END { if (n == 1) print digest }
        ' "$download/SHA256SUMS")
        printf '%s\n' "$expected" | grep -Eqx '[0-9a-f]{64}' || fail "SHA256SUMS has no single entry for $name."
        [ "$(sha256 "$download/$name")" = "$expected" ] || fail "Checksum mismatch for $name. Nothing was installed."
    done
    for line in "version=$version" "tag=$tag" "platform=$os-$arch"; do
        grep -Fqx -- "$line" "$download/RELEASE.txt" ||
            fail "RELEASE.txt does not match $tag for $os-$arch. Nothing was installed."
    done
    chmod 0755 "$download/$asset"
    reported=$("$download/$asset" version) || fail "The downloaded executable does not run on this system."
    [ "$reported" = "shipit $version" ] ||
        fail "The downloaded executable reports $reported, not shipit $version. Nothing was installed."
    commit=$(sed -n 's/^commit=//p' "$download/RELEASE.txt")
    say "Verified $asset from $repo release $tag (commit $commit)."

    # Stage in the target directory so the final rename is atomic.
    stage() {
        mkdir -p -- "$prefix" || return 1
        staged=$(mktemp "$prefix/.shipit.XXXXXX") || return 1
        cp -- "$download/$asset" "$staged" || return 1
        chmod 0755 "$staged" || return 1
        [ "$("$staged" version)" = "shipit $version" ] || return 1
    }
    replace() {
        mv -f -- "$staged" "$target" || return 1
        staged=
    }
    path_hint() {
        case ":${PATH:-}:" in
            *":$prefix:"*) ;;
            *) say "Add $prefix to PATH, for example: export PATH=\"$prefix:\$PATH\"" ;;
        esac
    }

    if [ ! -e "$target" ]; then
        { stage && replace; } || fail "Unable to install $target."
        say "Installed shipit $version at $target."
        path_hint
        say "Next steps:"
        say "  shipit         # in a terminal: starts the daemon from your shell and opens the overview"
        say "  shipit init    # in a Git worktree, with the role options you want"
        exit 0
    fi

    if cmp -s -- "$download/$asset" "$target"; then
        say "shipit $version is already installed at $target."
        exit 0
    fi

    # Upgrade. Follow the README update contract: stop, snapshot, replace.
    previous=$("$target" version) || fail "The installed $target does not run. Replace it manually."

    # Shipit's own precedence: option, Shipit variable, XDG, home default.
    config_dir=${opt_config:-${SHIPIT_CONFIG_DIR:-}}
    if [ -z "$config_dir" ]; then
        case "${XDG_CONFIG_HOME:-}" in
            /*) config_dir=$XDG_CONFIG_HOME/shipit ;;
            *) config_dir=$(home_dir)/.config/shipit ;;
        esac
    fi
    data_dir=${opt_data:-${SHIPIT_DATA_DIR:-}}
    if [ -z "$data_dir" ]; then
        case "${XDG_DATA_HOME:-}" in
            /*) data_dir=$XDG_DATA_HOME/shipit ;;
            *) data_dir=$(home_dir)/.local/share/shipit ;;
        esac
    fi
    runtime_dir=${opt_runtime:-${SHIPIT_RUNTIME_DIR:-}}
    if [ -z "$runtime_dir" ]; then
        case "${XDG_RUNTIME_DIR:-}" in
            /*) runtime_dir=$XDG_RUNTIME_DIR/shipit ;;
            # Shipit resolves the system temporary directory, a symlink on macOS.
            *) runtime_dir=$(cd /tmp && pwd -P)/shipit-$(id -u) ;;
        esac
    fi
    config_dir=$(absolute "$config_dir")
    data_dir=$(absolute "$data_dir")
    runtime_dir=$(absolute "$runtime_dir")
    # The installed executable resolves its own runtime directory unless one
    # was given here, so both always mean the same daemon.
    shipit_daemon() {
        if [ -n "$opt_runtime" ]; then "$target" --runtime-dir "$runtime_dir" "$@"; else "$target" "$@"; fi
    }

    # Shipit's background harness sessions run on its own tmux server.
    socket=$runtime_dir/tmux.sock
    if [ -e "$socket" ] && command -v tmux >/dev/null 2>&1; then
        sessions=$(tmux -S "$socket" list-sessions -F '#{session_name}' 2>/dev/null || true)
        if [ -n "$sessions" ]; then
            if [ "$force" = 1 ]; then
                say "Shipit reports active harness work in background sessions. Continuing because of --force."
            else
                fail "Shipit reports active harness work in background sessions on $socket. Let it finish, or rerun with --force to upgrade anyway."
            fi
        fi
    fi

    # Stop a running daemon through the installed executable. It asks the
    # daemon that answers on the runtime socket to shut down and waits until
    # it is gone. It refuses while daemon runs are in progress unless --force.
    # Its exit 0 means that the runtime lock is free: a daemon that is still
    # starting or shutting down holds the lock, and kill then waits and exits
    # 7. Nothing is snapshotted or replaced while a daemon owns the runtime
    # directory. health only says whether to mention starting it again.
    was_running=0
    if shipit_daemon health >/dev/null 2>&1; then was_running=1; fi
    kill_rc=0
    if [ "$force" = 1 ]; then
        shipit_daemon daemon kill --force || kill_rc=$?
    else
        shipit_daemon daemon kill || kill_rc=$?
    fi
    case "$kill_rc" in
        0)
            # Nothing is restarted. A failure from here on says so.
            daemon_stopped=$was_running
            ;;
        2)
            # An executable from before shipit daemon kill.
            if [ "$was_running" = 1 ]; then
                fail "The installed $previous cannot stop its daemon: it predates shipit daemon kill. Stop the daemon and remove its user service by hand (see \"Moving from the user service\" in the README), then rerun."
            fi
            # A failed health does not prove that no daemon is there, and the
            # old executable cannot say more. The new one, verified above,
            # can: its daemon ps exits 3 only when nothing answers and the
            # runtime lock, which every version takes, is free.
            ps_rc=0
            if [ -n "$opt_runtime" ]; then
                "$download/$asset" --runtime-dir "$runtime_dir" daemon ps >/dev/null 2>&1 || ps_rc=$?
            else
                "$download/$asset" daemon ps >/dev/null 2>&1 || ps_rc=$?
            fi
            if [ "$ps_rc" != 3 ]; then
                fail "A Shipit daemon may still own $runtime_dir (shipit daemon ps of the new executable exited $ps_rc), and the installed $previous cannot stop it: it predates shipit daemon kill. Stop the daemon and remove its user service by hand (see \"Moving from the user service\" in the README), then rerun. Nothing was replaced."
            fi
            ;;
        6) fail "Daemon runs are in progress. Let them finish, or rerun with --force to interrupt them. Nothing was replaced." ;;
        *) fail "The Shipit daemon was not stopped (exit $kill_rc). Nothing was replaced." ;;
    esac
    start_hint() {
        if [ "$daemon_stopped" = 1 ]; then
            say "Run shipit in a terminal to start the daemon again."
        fi
    }

    # Private snapshot of the executable, configuration and data.
    if [ -z "$backup_dir" ]; then
        case "${XDG_DATA_HOME:-}" in
            /*) backup_dir=$XDG_DATA_HOME/shipit-backups ;;
            *) backup_dir=$(home_dir)/.local/share/shipit-backups ;;
        esac
    fi
    backup_dir=$(absolute "$backup_dir")
    for dir in "$config_dir" "$data_dir"; do
        case "$backup_dir/" in
            "$dir/"*)
                start_hint
                fail "The backup directory $backup_dir is inside $dir. Choose another --backup-dir."
                ;;
        esac
    done
    take_snapshot() {
        (umask 077 && mkdir -p -- "$backup_dir") || return 1
        snapshot=$backup_dir/shipit-$(date -u +%Y%m%dT%H%M%SZ)-$$
        (umask 077 && mkdir -- "$snapshot") || return 1
        chmod 0700 "$snapshot" || return 1
        cp -p -- "$target" "$snapshot/shipit" || return 1
        if [ -d "$config_dir" ]; then cp -pR -- "$config_dir" "$snapshot/config" || return 1; fi
        if [ -d "$data_dir" ]; then cp -pR -- "$data_dir" "$snapshot/data" || return 1; fi
        {
            printf 'created=%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
            printf 'previous=%s\ninstalled=shipit %s\ncommit=%s\n' "$previous" "$version" "$commit"
            printf 'executable=%s\nconfig_dir=%s\ndata_dir=%s\nruntime_dir=%s\n' "$target" "$config_dir" "$data_dir" "$runtime_dir"
        } > "$snapshot/SNAPSHOT.txt" || return 1
    }
    snapshot=
    if ! take_snapshot; then
        start_hint
        fail "Unable to take the snapshot in $backup_dir. Nothing was replaced."
    fi
    say "Snapshot: $snapshot"

    rollback_hint() {
        say "To roll back to $previous:"
        say "  1. Stop the daemon: shipit daemon kill"
        say "  2. Move the current $config_dir and $data_dir to a separate private location."
        say "  3. Restore them: cp -pR \"$snapshot/config\" \"$config_dir\" && cp -pR \"$snapshot/data\" \"$data_dir\""
        say "  4. Restore the executable: cp -p \"$snapshot/shipit\" \"$prefix/.shipit.rollback\" && mv -f \"$prefix/.shipit.rollback\" \"$target\""
        say "  5. Run shipit in a terminal to start the daemon, then check: shipit health"
        say "See \"Update and roll back\" in the README."
    }

    if ! stage || ! replace; then
        start_hint
        fail "Unable to replace $target. The previous executable is unchanged."
    fi
    say "Upgraded $previous to shipit $version at $target."
    say "Nothing was started. Run shipit in a terminal to start the daemon."
    rollback_hint
    path_hint
}

main "$@"
