package distribution_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const testRepo = "example-owner/shipit"

var platforms = []string{"linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64"}

// hostTools are linked into each fixture's PATH. Tools missing on the host are
// skipped; gh, tmux, uname, shipit and curl are always fixture stubs.
var hostTools = []string{
	"sh", "bash", "cat", "cp", "mv", "rm", "mkdir", "chmod", "mktemp", "sed", "awk",
	"grep", "tr", "head", "tail", "cut", "date", "cmp", "ls", "sleep", "id", "dirname",
	"basename", "sort", "env", "sha256sum", "wc", "touch", "find", "git", "diff", "od",
	"xargs", "ln", "readlink", "printf", "uniq", "comm", "stat", "shasum", "perl",
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// toolDir links the host tools and returns the directory and the real curl.
func toolDir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range hostTools {
		path, err := exec.LookPath(tool)
		if err != nil {
			continue
		}
		if err := os.Symlink(path, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal("curl is required by the installer tests")
	}
	return curl
}

// shipitStub is a fake Shipit executable. It records every call in the shared
// state directory and models the daemon with plain files there: daemon holds
// "running", daemon-runs makes kill refuse without --force and kill-exit makes
// every kill fail with that status, as an executable without the command does.
// health-exit makes health fail with that status whatever runs, and ps-exit is
// the status of daemon ps, which otherwise is 0 with a daemon and 3 without.
func shipitStub(version, platform string) string {
	return fmt.Sprintf(`#!/bin/sh
# shipit stub %[2]s
state=${SHIPIT_STUB_STATE:?}
printf '%%s|%%s\n' '%[1]s' "$*" >> "$state/calls"
reported=%[1]s
if [ -f "$state/reported-version" ]; then reported=$(cat "$state/reported-version"); fi
if [ "${1:-}" = --runtime-dir ]; then shift 2; fi
case "$*" in
version) printf 'shipit %%s\n' "$reported" ;;
'daemon kill'|'daemon kill --force')
	if [ -f "$state/kill-exit" ]; then
		printf 'shipit: Invalid arguments. Run shipit help or use --help on the command.\n' >&2
		exit "$(cat "$state/kill-exit")"
	fi
	if [ ! -f "$state/daemon" ]; then
		printf 'No Shipit daemon is running for the runtime directory.\n'
		exit 0
	fi
	if [ -f "$state/daemon-runs" ] && [ "$*" = 'daemon kill' ]; then
		printf 'shipit: The Shipit daemon (PID 42) has 1 run in progress: build - run run_1. Let it finish, or rerun with --force to interrupt it.\n' >&2
		exit 6
	fi
	rm "$state/daemon"
	printf 'Stopped the Shipit daemon (PID 42).\n' ;;
'daemon ps')
	if [ -f "$state/ps-exit" ]; then
		printf 'shipit: The daemon did not describe itself.\n' >&2
		exit "$(cat "$state/ps-exit")"
	fi
	if [ -f "$state/daemon" ]; then
		printf 'Shipit daemon is running (PID 42)\n'
	else
		printf 'shipit: No Shipit daemon is running for the runtime directory. Run shipit in a terminal to start it.\n' >&2
		exit 3
	fi ;;
health)
	if [ -f "$state/health-exit" ]; then
		printf 'shipit: The local daemon returned an incompatible response.\n' >&2
		exit "$(cat "$state/health-exit")"
	fi
	if [ -f "$state/daemon" ]; then
		printf 'Daemon ready (protocol 1)\n'
	else
		printf 'shipit: The local daemon is unavailable. Run shipit in a terminal to start it.\n' >&2
		exit 3
	fi ;;
*) printf 'unexpected stub call: %%s\n' "$*" >&2; exit 2 ;;
esac
`, version, platform)
}

const tmuxStub = `#!/bin/sh
printf '%s\n' "$*" >> "${SHIPIT_STUB_STATE:?}/tmux-calls"
if [ -f "$SHIPIT_STUB_STATE/tmux-sessions" ]; then
	cat "$SHIPIT_STUB_STATE/tmux-sessions"
	exit 0
fi
printf 'no server running\n' >&2
exit 1
`

const unameStub = `#!/bin/sh
case "$1" in
-s) cat "${SHIPIT_STUB_STATE:?}/uname-s" ;;
-m) cat "${SHIPIT_STUB_STATE:?}/uname-m" ;;
*) exit 2 ;;
esac
`

// ghStub fakes the gh subcommands the installer and publish script use. A
// release lives in $FAKE_GH/releases/TAG with its draft flag in
// $FAKE_GH/meta/TAG.draft. $FAKE_GH/latest names the latest release.
const ghStub = `#!/bin/sh
root=${FAKE_GH:?}
printf '%s\n' "$*" >> "$root/calls"
if [ "$1 $2" = "auth status" ]; then
	[ -f "$root/authenticated" ] && exit 0
	printf 'You are not logged into any GitHub hosts.\n' >&2
	exit 1
fi
[ "$1" = release ] || exit 2
action=$2
shift 2
tag=
case "${1:-}" in --*|'') ;; *) tag=$1; shift ;; esac
repo= dir= json= jq= draft=false files= patterns= output= title= notes=
while [ $# -gt 0 ]; do
	case "$1" in
	--repo) repo=$2; shift 2 ;;
	--dir) dir=$2; shift 2 ;;
	--pattern) patterns="$patterns $2"; shift 2 ;;
	--json) json=$2; shift 2 ;;
	--jq) jq=$2; shift 2 ;;
	--draft) draft=true; shift ;;
	--draft=false) draft=false; shift ;;
	--verify-tag) shift ;;
	--title) title=$2; shift 2 ;;
	--notes-file) notes=$2; shift 2 ;;
	--*) printf 'unexpected flag %s\n' "$1" >&2; exit 2 ;;
	*) files="$files $1"; shift ;;
	esac
done
[ "$repo" = "$(cat "$root/repo")" ] || { printf 'unexpected repo %s\n' "$repo" >&2; exit 2; }
if [ -z "$tag" ]; then
	[ -f "$root/latest" ] || { printf 'release not found\n' >&2; exit 1; }
	tag=$(cat "$root/latest")
fi
release=$root/releases/$tag
case "$action" in
view)
	[ -d "$release" ] || { printf 'release not found\n' >&2; exit 1; }
	case "$json $jq" in
	'tagName .tagName') printf '%s\n' "$tag" ;;
	'isDraft .isDraft') cat "$root/meta/$tag.draft" ;;
	*) exit 2 ;;
	esac ;;
download)
	[ -d "$release" ] || { printf 'release not found\n' >&2; exit 1; }
	[ -n "$dir" ] || exit 2
	mkdir -p "$dir"
	if [ -z "$patterns" ]; then
		cp "$release"/* "$dir"/
	else
		for pattern in $patterns; do
			[ -f "$release/$pattern" ] || { printf 'no assets match the file pattern\n' >&2; exit 1; }
			cp "$release/$pattern" "$dir/$pattern"
		done
	fi ;;
create)
	[ ! -d "$release" ] || { printf 'a release with the same tag name already exists\n' >&2; exit 1; }
	[ -f "$notes" ] || exit 2
	mkdir -p "$release" "$root/meta"
	for file in $files; do cp "$file" "$release/"; done
	printf '%s\n' "$draft" > "$root/meta/$tag.draft"
	printf '%s\n' "$title" > "$root/meta/$tag.title" ;;
edit)
	[ -d "$release" ] || { printf 'release not found\n' >&2; exit 1; }
	printf '%s\n' "$draft" > "$root/meta/$tag.draft" ;;
*) exit 2 ;;
esac
`

// release is the asset set of one fake GitHub release.
type release struct {
	tag    string
	assets map[string][]byte
}

func newRelease(tag string) release {
	version := strings.TrimPrefix(tag, "v")
	assets := map[string][]byte{}
	for _, platform := range platforms {
		assets["shipit-"+platform] = []byte(shipitStub(version, platform))
	}
	manifest := fmt.Sprintf("version=%s\ntag=%s\ncommit=%s\ntree=%s\ngo=go1.27.4\nbuild_base=golang@sha256:%s\n",
		version, tag, strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 64))
	for _, platform := range platforms {
		manifest += "platform=" + platform + "\n"
	}
	assets["RELEASE.txt"] = []byte(manifest)
	r := release{tag: tag, assets: assets}
	r.sign()
	return r
}

// sign rewrites SHA256SUMS over the four executables and RELEASE.txt.
func (r release) sign() {
	names := []string{"RELEASE.txt"}
	for _, platform := range platforms {
		names = append(names, "shipit-"+platform)
	}
	sort.Strings(names)
	var sums strings.Builder
	for _, name := range names {
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(r.assets[name]), name)
	}
	r.assets["SHA256SUMS"] = []byte(sums.String())
}
