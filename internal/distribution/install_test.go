package distribution_test

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const testToken = "ghp_FakeInstallerToken0123456789abcdef"

// fakeGitHub serves the release REST shape and redirects asset downloads to a
// separate object server, as GitHub does.
type fakeGitHub struct {
	api, objects *httptest.Server
	mu           sync.Mutex
	releases     map[string]release
	latest       string
	requests     []string
	objectAuth   []string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	f := &fakeGitHub{releases: map[string]release{}}
	f.objects = httptest.NewServer(http.HandlerFunc(f.serveObject))
	f.api = httptest.NewServer(http.HandlerFunc(f.serveAPI))
	t.Cleanup(f.api.Close)
	t.Cleanup(f.objects.Close)
	return f
}

func (f *fakeGitHub) add(r release, latest bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases[r.tag] = r
	if latest {
		f.latest = r.tag
	}
}

func assetNames(r release) []string {
	names := make([]string, 0, len(r.assets))
	for name := range r.assets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (f *fakeGitHub) serveAPI(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req.Method+" "+req.URL.Path+" accept="+req.Header.Get("Accept"))
	if req.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
		return
	}
	prefix := "/repos/" + testRepo + "/releases/"
	path, ok := strings.CutPrefix(req.URL.Path, prefix)
	if !ok {
		http.NotFound(w, req)
		return
	}
	if id, ok := strings.CutPrefix(path, "assets/"); ok {
		if req.Header.Get("Accept") != "application/octet-stream" {
			http.Error(w, "json asset metadata is not modeled", http.StatusBadRequest)
			return
		}
		http.Redirect(w, req, f.objects.URL+"/objects/"+id, http.StatusFound)
		return
	}
	tag := f.latest
	if path != "latest" {
		tag, ok = strings.CutPrefix(path, "tags/")
		if !ok {
			http.NotFound(w, req)
			return
		}
	}
	r, found := f.releases[tag]
	if !found {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		return
	}
	type uploader struct {
		Login string `json:"login"`
		ID    int    `json:"id"`
		URL   string `json:"url"`
	}
	type asset struct {
		URL         string   `json:"url"`
		ID          int      `json:"id"`
		Name        string   `json:"name"`
		Uploader    uploader `json:"uploader"`
		Size        int      `json:"size"`
		DownloadURL string   `json:"browser_download_url"`
	}
	body := struct {
		URL     string  `json:"url"`
		ID      int     `json:"id"`
		Author  any     `json:"author"`
		TagName string  `json:"tag_name"`
		Name    string  `json:"name"`
		Draft   bool    `json:"draft"`
		Assets  []asset `json:"assets"`
		Body    string  `json:"body"`
	}{
		URL: f.api.URL + prefix + "77", ID: 77, TagName: tag, Name: "Shipit " + tag,
		Author: uploader{Login: "someone", ID: 5, URL: "https://api.github.com/users/someone"},
		Body:   "name: not-an-asset\n\"url\": nothing",
	}
	for i, name := range assetNames(r) {
		id := f.assetID(tag, i)
		body.Assets = append(body.Assets, asset{
			URL: f.api.URL + prefix + "assets/" + strconv.Itoa(id), ID: id, Name: name,
			Uploader:    uploader{Login: "someone", ID: 5, URL: "https://api.github.com/users/someone"},
			Size:        len(r.assets[name]),
			DownloadURL: "https://github.com/" + testRepo + "/releases/download/" + tag + "/" + name,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func (f *fakeGitHub) assetID(tag string, index int) int {
	tags := make([]string, 0, len(f.releases))
	for name := range f.releases {
		tags = append(tags, name)
	}
	sort.Strings(tags)
	return 1000*(sort.SearchStrings(tags, tag)+1) + index
}

func (f *fakeGitHub) serveObject(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objectAuth = append(f.objectAuth, req.Header.Get("Authorization"))
	id, err := strconv.Atoi(strings.TrimPrefix(req.URL.Path, "/objects/"))
	if err != nil {
		http.NotFound(w, req)
		return
	}
	for tag, r := range f.releases {
		for i, name := range assetNames(r) {
			if f.assetID(tag, i) == id {
				_, _ = w.Write(r.assets[name])
				return
			}
		}
	}
	http.NotFound(w, req)
}

// installFixture is one isolated installer run environment.
type installFixture struct {
	t                                      *testing.T
	root, bin, state, ghRoot               string
	prefix, config, data, runtime, backups string
	unitDir                                string
	script, curlLog                        string
	github                                 *fakeGitHub
	extraEnv                               []string
}

func newInstallFixture(t *testing.T, osName, arch string) *installFixture {
	t.Helper()
	root := t.TempDir()
	f := &installFixture{
		t: t, root: root, bin: filepath.Join(root, "bin"), state: filepath.Join(root, "state"),
		ghRoot: filepath.Join(root, "gh"), prefix: filepath.Join(root, "prefix", "bin"),
		config: filepath.Join(root, "config"), data: filepath.Join(root, "data"),
		runtime: filepath.Join(root, "runtime"), backups: filepath.Join(root, "backups"),
		unitDir: filepath.Join(root, "units"), curlLog: filepath.Join(root, "curl-argv"),
		script: filepath.Join(repoRoot(t), "scripts", "install.sh"), github: newFakeGitHub(t),
	}
	realCurl := toolDir(t, f.bin)
	for _, dir := range []string{f.state, f.ghRoot, f.unitDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(f.bin, "uname"), unameStub, 0o755)
	writeFile(t, filepath.Join(f.bin, "tmux"), tmuxStub, 0o755)
	writeFile(t, filepath.Join(f.bin, "curl"), fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nexec %q \"$@\"\n", f.curlLog, realCurl), 0o755)
	writeFile(t, filepath.Join(f.state, "uname-s"), osName+"\n", 0o644)
	writeFile(t, filepath.Join(f.state, "uname-m"), arch+"\n", 0o644)
	writeFile(t, filepath.Join(f.ghRoot, "repo"), testRepo+"\n", 0o644)
	return f
}

// withGH installs the fake gh. authenticated controls gh auth status.
func (f *installFixture) withGH(authenticated bool) {
	writeFile(f.t, filepath.Join(f.bin, "gh"), ghStub, 0o755)
	if authenticated {
		writeFile(f.t, filepath.Join(f.ghRoot, "authenticated"), "", 0o644)
	}
}

// publishRelease makes the release available through both gh and the API.
func (f *installFixture) publishRelease(r release, latest bool) {
	f.github.add(r, latest)
	dir := filepath.Join(f.ghRoot, "releases", r.tag)
	for name, data := range r.assets {
		writeFile(f.t, filepath.Join(dir, name), string(data), 0o644)
	}
	writeFile(f.t, filepath.Join(f.ghRoot, "meta", r.tag+".draft"), "false\n", 0o644)
	if latest {
		writeFile(f.t, filepath.Join(f.ghRoot, "latest"), r.tag+"\n", 0o644)
	}
}

func (f *installFixture) env() []string {
	return append([]string{
		"PATH=" + f.bin,
		"LC_ALL=C",
		"TMPDIR=" + f.root,
		"SHIPIT_STUB_STATE=" + f.state,
		"FAKE_GH=" + f.ghRoot,
		"SHIPIT_INSTALL_API_URL=" + f.github.api.URL,
	}, f.extraEnv...)
}

type result struct {
	output string
	err    error
}

func (r result) exitCode() int {
	if r.err == nil {
		return 0
	}
	if exit, ok := r.err.(*exec.ExitError); ok {
		return exit.ExitCode()
	}
	return -1
}

func (f *installFixture) run(args ...string) result {
	f.t.Helper()
	all := append([]string{f.script, "--repo", testRepo, "--prefix", f.prefix, "--backup-dir", f.backups,
		"--unit-dir", f.unitDir}, args...)
	cmd := exec.Command("sh", all...)
	cmd.Dir = f.root
	cmd.Env = f.env()
	out, err := cmd.CombinedOutput()
	f.t.Logf("install.sh %s\n%s", strings.Join(args, " "), out)
	return result{output: string(out), err: err}
}

func (f *installFixture) target() string { return filepath.Join(f.prefix, "shipit") }

func (f *installFixture) calls() []string {
	data, err := os.ReadFile(filepath.Join(f.state, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// installExisting places an older Shipit at the target and data to snapshot.
func (f *installFixture) installExisting(version, service string) {
	writeFile(f.t, f.target(), shipitStub(version, "existing"), 0o755)
	writeFile(f.t, filepath.Join(f.config, "config.json"), `{"version":1}`, 0o600)
	writeFile(f.t, filepath.Join(f.data, "shipit.db"), "database", 0o600)
	writeFile(f.t, filepath.Join(f.data, "artifacts", "a", "file"), "artifact", 0o600)
	if service != "" {
		writeFile(f.t, filepath.Join(f.state, "service"), service, 0o644)
	}
}

func (f *installFixture) writeUnit(executable string) string {
	path := filepath.Join(f.unitDir, "shipit.service")
	writeFile(f.t, path, fmt.Sprintf("# Shipit managed unit v1 sha256=%s\n[Unit]\nDescription=Shipit daemon\n\n"+
		"[Service]\nType=notify\nNotifyAccess=main\nTimeoutStartSec=15s\nTimeoutStopSec=15s\n"+
		"ExecStart=\":%s\" --config-dir %q --data-dir %q --runtime-dir %q daemon --systemd-notify\n\n"+
		"[Install]\nWantedBy=default.target\n", strings.Repeat("0", 64), executable, f.config, f.data, f.runtime), 0o600)
	return path
}

func (f *installFixture) writePlist(executable string) string {
	path := filepath.Join(f.unitDir, "com.contribyard.shipit.plist")
	args := []string{executable, "--config-dir", f.config, "--data-dir", f.data, "--runtime-dir", f.runtime,
		"daemon", "--launch-agent=" + strings.Repeat("d", 64)}
	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Shipit managed LaunchAgent v1 -->
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>com.contribyard.shipit</string>
	<key>LimitLoadToSessionType</key>
	<string>Aqua</string>
	<key>Program</key>
	<string>` + executable + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, arg := range args {
		body.WriteString("\t\t<string>" + arg + "</string>\n")
	}
	body.WriteString("\t</array>\n</dict>\n</plist>\n")
	writeFile(f.t, path, body.String(), 0o600)
	return path
}

func (f *installFixture) snapshots() []string {
	entries, err := os.ReadDir(f.backups)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, filepath.Join(f.backups, entry.Name()))
	}
	return names
}

func (f *installFixture) assertNothingInstalled(r result) {
	f.t.Helper()
	if r.exitCode() == 0 {
		f.t.Fatalf("installer unexpectedly succeeded:\n%s", r.output)
	}
	if exists(f.target()) {
		f.t.Fatalf("installer left %s", f.target())
	}
	f.assertNoStagedFiles()
}

func (f *installFixture) assertNoStagedFiles() {
	f.t.Helper()
	entries, _ := os.ReadDir(f.prefix)
	for _, entry := range entries {
		if entry.Name() != "shipit" {
			f.t.Fatalf("installer left a staged file in the prefix: %s", entry.Name())
		}
	}
	entries, _ = os.ReadDir(f.root)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "shipit-install.") {
			f.t.Fatalf("installer left its download directory: %s", entry.Name())
		}
	}
}

func assertContains(t *testing.T, output string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(output, want) {
			t.Fatalf("output lacks %q:\n%s", want, output)
		}
	}
}

func TestInstallPlatformMapping(t *testing.T) {
	cases := []struct{ os, arch, platform string }{
		{"Linux", "x86_64", "linux-amd64"},
		{"Linux", "amd64", "linux-amd64"},
		{"Linux", "aarch64", "linux-arm64"},
		{"Linux", "arm64", "linux-arm64"},
		{"Darwin", "x86_64", "darwin-amd64"},
		{"Darwin", "arm64", "darwin-arm64"},
	}
	for _, tc := range cases {
		t.Run(tc.os+"-"+tc.arch, func(t *testing.T) {
			f := newInstallFixture(t, tc.os, tc.arch)
			f.withGH(true)
			r := newRelease("v1.2.3")
			f.publishRelease(r, true)
			res := f.run("--version", "v1.2.3")
			if res.exitCode() != 0 {
				t.Fatalf("install failed: %v", res.err)
			}
			if got := readFile(t, f.target()); got != string(r.assets["shipit-"+tc.platform]) {
				t.Fatalf("installed the wrong executable for %s:\n%s", tc.platform, got)
			}
			info, err := os.Stat(f.target())
			if err != nil || info.Mode().Perm() != 0o755 {
				t.Fatalf("installed mode = %v, %v", info.Mode(), err)
			}
			f.assertNoStagedFiles()
		})
	}
	for _, tc := range []struct{ os, arch, message string }{
		{"FreeBSD", "x86_64", "Unsupported operating system: FreeBSD"},
		{"Linux", "i686", "Unsupported architecture: i686"},
	} {
		t.Run("refuses-"+tc.os+"-"+tc.arch, func(t *testing.T) {
			f := newInstallFixture(t, tc.os, tc.arch)
			f.withGH(true)
			f.publishRelease(newRelease("v1.2.3"), true)
			res := f.run()
			f.assertNothingInstalled(res)
			assertContains(t, res.output, tc.message)
		})
	}
}

func TestInstallFirstInstallWithGH(t *testing.T) {
	f := newInstallFixture(t, "Linux", "x86_64")
	f.withGH(true)
	f.publishRelease(newRelease("v1.2.2"), false)
	r := newRelease("v1.2.3")
	f.publishRelease(r, true)
	res := f.run()
	if res.exitCode() != 0 {
		t.Fatalf("install failed: %v", res.err)
	}
	if readFile(t, f.target()) != string(r.assets["shipit-linux-amd64"]) {
		t.Fatal("latest release was not installed")
	}
	assertContains(t, res.output, "Installed shipit 1.2.3", "shipit service install", "shipit service start", "shipit init")
	gh := readFile(t, filepath.Join(f.ghRoot, "calls"))
	assertContains(t, gh, "auth status", "release view --repo "+testRepo+" --json tagName --jq .tagName",
		"release download v1.2.3 --repo "+testRepo)
	if len(f.github.requests) != 0 {
		t.Fatalf("gh install also used the REST API: %v", f.github.requests)
	}
	for _, call := range f.calls() {
		if !strings.HasSuffix(call, "|version") {
			t.Fatalf("a first install ran a Shipit command other than version: %q", call)
		}
	}
	if len(f.snapshots()) != 0 {
		t.Fatal("a first install took a snapshot")
	}
	for _, path := range []string{f.config, f.data} {
		if exists(path) {
			t.Fatalf("a first install created %s", path)
		}
	}
}

func TestInstallTokenPathNeverExposesToken(t *testing.T) {
	for _, variable := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		for _, gh := range []string{"absent", "unauthenticated"} {
			t.Run(variable+"-gh-"+gh, func(t *testing.T) {
				f := newInstallFixture(t, "Darwin", "arm64")
				if gh == "unauthenticated" {
					f.withGH(false)
				}
				f.extraEnv = append(f.extraEnv, variable+"="+testToken)
				f.publishRelease(newRelease("v1.2.2"), false)
				r := newRelease("v1.2.3")
				f.publishRelease(r, true)

				res := f.run()
				if res.exitCode() != 0 {
					t.Fatalf("install failed: %v", res.err)
				}
				if readFile(t, f.target()) != string(r.assets["shipit-darwin-arm64"]) {
					t.Fatal("token install placed the wrong executable")
				}
				pinned := f.run("--version", "v1.2.2", "--config-dir", f.config, "--data-dir", f.data, "--runtime-dir", f.runtime)
				if pinned.exitCode() != 0 {
					t.Fatalf("pinned install failed: %v", pinned.err)
				}
				requests := strings.Join(f.github.requests, "\n")
				assertContains(t, requests, "GET /repos/"+testRepo+"/releases/latest",
					"GET /repos/"+testRepo+"/releases/tags/v1.2.2", "accept=application/octet-stream")
				if len(f.github.objectAuth) != 6 {
					t.Fatalf("object downloads = %d, want 6", len(f.github.objectAuth))
				}
				for _, auth := range f.github.objectAuth {
					if auth != "" {
						t.Fatalf("the token was forwarded to the asset redirect host: %q", auth)
					}
				}
				for _, text := range []string{res.output, pinned.output, readFile(t, f.curlLog)} {
					if strings.Contains(text, testToken) {
						t.Fatalf("the token appeared in output or process arguments:\n%s", text)
					}
				}
				_ = filepath.WalkDir(f.root, func(path string, d fs.DirEntry, err error) error {
					if err == nil && d.Type().IsRegular() {
						if data, _ := os.ReadFile(path); strings.Contains(string(data), testToken) {
							t.Fatalf("the token was stored in %s", path)
						}
					}
					return nil
				})
			})
		}
	}
}

func TestInstallWithoutCredentialsRefuses(t *testing.T) {
	f := newInstallFixture(t, "Linux", "x86_64")
	f.withGH(false)
	f.publishRelease(newRelease("v1.2.3"), true)
	res := f.run()
	f.assertNothingInstalled(res)
	assertContains(t, res.output, "gh auth login", "GITHUB_TOKEN")
}

func TestInstallTokenBadCredentialsRefuses(t *testing.T) {
	f := newInstallFixture(t, "Linux", "x86_64")
	f.extraEnv = append(f.extraEnv, "GITHUB_TOKEN=ghp_wrongtoken")
	f.publishRelease(newRelease("v1.2.3"), true)
	res := f.run()
	f.assertNothingInstalled(res)
	if strings.Contains(res.output, "ghp_wrongtoken") {
		t.Fatalf("the token appeared in the output:\n%s", res.output)
	}
}

func TestInstallRejectsUntrustedAPIOverride(t *testing.T) {
	f := newInstallFixture(t, "Linux", "x86_64")
	f.extraEnv = append(f.extraEnv, "GITHUB_TOKEN="+testToken, "SHIPIT_INSTALL_API_URL=http://example.com:80")
	res := f.run()
	f.assertNothingInstalled(res)
	assertContains(t, res.output, "SHIPIT_INSTALL_API_URL")
	if exists(f.curlLog) {
		t.Fatal("the installer contacted an untrusted API override")
	}
}

func TestInstallVerificationRefusals(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(r release)
		state   string
		message string
	}{
		{"checksum mismatch", func(r release) {
			r.assets["shipit-linux-amd64"] = append(r.assets["shipit-linux-amd64"], '#')
		}, "", "Checksum mismatch for shipit-linux-amd64"},
		{"missing checksum entry", func(r release) {
			var kept []string
			for _, line := range strings.SplitAfter(string(r.assets["SHA256SUMS"]), "\n") {
				if !strings.HasSuffix(line, "  shipit-linux-amd64\n") {
					kept = append(kept, line)
				}
			}
			r.assets["SHA256SUMS"] = []byte(strings.Join(kept, ""))
		}, "", "SHA256SUMS has no single entry for shipit-linux-amd64"},
		{"duplicate checksum entry", func(r release) {
			lines := string(r.assets["SHA256SUMS"])
			for _, line := range strings.SplitAfter(lines, "\n") {
				if strings.HasSuffix(line, "  shipit-linux-amd64\n") {
					r.assets["SHA256SUMS"] = []byte(lines + line)
				}
			}
		}, "", "SHA256SUMS has no single entry for shipit-linux-amd64"},
		{"release manifest digest", func(r release) {
			r.assets["RELEASE.txt"] = append(r.assets["RELEASE.txt"], "extra=1\n"...)
		}, "", "Checksum mismatch for RELEASE.txt"},
		{"release manifest version", func(r release) {
			r.assets["RELEASE.txt"] = []byte(strings.Replace(string(r.assets["RELEASE.txt"]), "version=1.2.3", "version=1.2.4", 1))
			r.sign()
		}, "", "RELEASE.txt does not match v1.2.3"},
		{"release manifest tag", func(r release) {
			r.assets["RELEASE.txt"] = []byte(strings.Replace(string(r.assets["RELEASE.txt"]), "tag=v1.2.3", "tag=v1.2.4", 1))
			r.sign()
		}, "", "RELEASE.txt does not match v1.2.3"},
		{"executable version", nil, "1.2.4", "reports shipit 1.2.4, not shipit 1.2.3"},
	}
	for _, tc := range cases {
		for _, transport := range []string{"gh", "token"} {
			t.Run(tc.name+"-"+transport, func(t *testing.T) {
				f := newInstallFixture(t, "Linux", "x86_64")
				if transport == "gh" {
					f.withGH(true)
				} else {
					f.extraEnv = append(f.extraEnv, "GITHUB_TOKEN="+testToken)
				}
				r := newRelease("v1.2.3")
				if tc.mutate != nil {
					tc.mutate(r)
				}
				if tc.state != "" {
					writeFile(t, filepath.Join(f.state, "reported-version"), tc.state, 0o644)
				}
				f.publishRelease(r, true)
				res := f.run("--version", "1.2.3")
				f.assertNothingInstalled(res)
				assertContains(t, res.output, tc.message)
			})
		}
	}
}

func TestInstallRejectsInvalidArguments(t *testing.T) {
	for _, args := range [][]string{
		{"--version", "1.2"},
		{"--version", "v1.2.3-rc1"},
		{"--repo", "not a repo"},
		{"--unknown"},
		{"--prefix"},
	} {
		f := newInstallFixture(t, "Linux", "x86_64")
		f.withGH(true)
		f.publishRelease(newRelease("v1.2.3"), true)
		res := f.run(args...)
		if res.exitCode() != 2 {
			t.Fatalf("%v exit = %d, want 2", args, res.exitCode())
		}
		if exists(f.target()) {
			t.Fatalf("%v installed a binary", args)
		}
	}
}

func TestInstallRefusesMissingRelease(t *testing.T) {
	for _, transport := range []string{"gh", "token"} {
		f := newInstallFixture(t, "Linux", "x86_64")
		if transport == "gh" {
			f.withGH(true)
		} else {
			f.extraEnv = append(f.extraEnv, "GITHUB_TOKEN="+testToken)
		}
		f.publishRelease(newRelease("v1.2.3"), true)
		res := f.run("--version", "v9.9.9")
		f.assertNothingInstalled(res)
	}
}

func TestInstallUpgradeWithRunningServiceTakesSnapshot(t *testing.T) {
	for _, platform := range []struct{ os, arch string }{{"Linux", "x86_64"}, {"Darwin", "arm64"}} {
		t.Run(platform.os, func(t *testing.T) {
			f := newInstallFixture(t, platform.os, platform.arch)
			f.withGH(true)
			r := newRelease("v1.2.3")
			f.publishRelease(r, true)
			f.installExisting("0.1.0-dev", "running")
			old := readFile(t, f.target())
			definition := f.writeUnit(f.target())
			if platform.os == "Darwin" {
				definition = f.writePlist(f.target())
			}

			res := f.run()
			if res.exitCode() != 0 {
				t.Fatalf("upgrade failed: %v", res.err)
			}
			if readFile(t, f.target()) != string(r.assets["shipit-"+strings.ToLower(platform.os)+"-"+map[string]string{"x86_64": "amd64", "arm64": "arm64"}[platform.arch]]) {
				t.Fatal("the upgrade did not replace the executable")
			}
			calls := f.calls()
			want := []string{
				"0.1.0-dev|version",
				"0.1.0-dev|--json service status --unit-dir " + f.unitDir,
				"0.1.0-dev|service stop --unit-dir " + f.unitDir,
				"0.1.0-dev|--json service status --unit-dir " + f.unitDir,
				"1.2.3|service start --unit-dir " + f.unitDir,
				"1.2.3|--runtime-dir " + f.runtime + " health",
			}
			var lifecycle []string
			for _, call := range calls {
				if !strings.HasPrefix(call, "1.2.3|version") {
					lifecycle = append(lifecycle, call)
				}
			}
			if strings.Join(lifecycle, "\n") != strings.Join(want, "\n") {
				t.Fatalf("lifecycle calls:\n%s\nwant:\n%s", strings.Join(lifecycle, "\n"), strings.Join(want, "\n"))
			}
			snapshots := f.snapshots()
			if len(snapshots) != 1 {
				t.Fatalf("snapshots = %v", snapshots)
			}
			snapshot := snapshots[0]
			info, err := os.Stat(snapshot)
			if err != nil || info.Mode().Perm() != 0o700 {
				t.Fatalf("snapshot mode = %v, %v", info.Mode(), err)
			}
			if readFile(t, filepath.Join(snapshot, "shipit")) != old {
				t.Fatal("snapshot lacks the previous executable")
			}
			if readFile(t, filepath.Join(snapshot, "config", "config.json")) != `{"version":1}` ||
				readFile(t, filepath.Join(snapshot, "data", "shipit.db")) != "database" ||
				readFile(t, filepath.Join(snapshot, "data", "artifacts", "a", "file")) != "artifact" {
				t.Fatal("snapshot lacks the configuration or data")
			}
			if readFile(t, filepath.Join(snapshot, "service", filepath.Base(definition))) != readFile(t, definition) {
				t.Fatal("snapshot lacks the service definition")
			}
			manifest := readFile(t, filepath.Join(snapshot, "SNAPSHOT.txt"))
			assertContains(t, manifest, "previous=shipit 0.1.0-dev", "installed=shipit 1.2.3", "config_dir="+f.config, "data_dir="+f.data)
			assertContains(t, res.output, "Snapshot: "+snapshot, "To roll back", snapshot+"/shipit", "Upgraded shipit 0.1.0-dev to shipit 1.2.3")
			if readFile(t, filepath.Join(f.state, "service")) != "running" {
				t.Fatal("the service was not restarted")
			}
			f.assertNoStagedFiles()
		})
	}
}

func TestInstallUpgradeRefusesActiveWork(t *testing.T) {
	f := newInstallFixture(t, "Linux", "x86_64")
	f.withGH(true)
	r := newRelease("v1.2.3")
	f.publishRelease(r, true)
	f.installExisting("0.1.0-dev", "running")
	f.writeUnit(f.target())
	old := readFile(t, f.target())
	writeFile(t, filepath.Join(f.runtime, "tmux.sock"), "", 0o600)
	writeFile(t, filepath.Join(f.state, "tmux-sessions"), "shipit-1a2b3c4d\n", 0o644)

	res := f.run()
	if res.exitCode() == 0 {
		t.Fatal("upgrade with active work succeeded without --force")
	}
	assertContains(t, res.output, "active harness work", "--force")
	if readFile(t, f.target()) != old || readFile(t, filepath.Join(f.state, "service")) != "running" || len(f.snapshots()) != 0 {
		t.Fatal("a refused upgrade changed the installation")
	}
	assertContains(t, readFile(t, filepath.Join(f.state, "tmux-calls")), "-S "+filepath.Join(f.runtime, "tmux.sock")+" list-sessions")

	forced := f.run("--force")
	if forced.exitCode() != 0 {
		t.Fatalf("forced upgrade failed: %v", forced.err)
	}
	if readFile(t, f.target()) != string(r.assets["shipit-linux-amd64"]) || len(f.snapshots()) != 1 {
		t.Fatal("forced upgrade did not install with a snapshot")
	}
	assertContains(t, forced.output, "Continuing because of --force")
}

func TestInstallUpgradeKeepsStoppedServiceStopped(t *testing.T) {
	f := newInstallFixture(t, "Linux", "x86_64")
	f.withGH(true)
	f.publishRelease(newRelease("v1.2.3"), true)
	f.installExisting("0.1.0-dev", "stopped")
	f.writeUnit(f.target())
	res := f.run()
	if res.exitCode() != 0 {
		t.Fatalf("upgrade failed: %v", res.err)
	}
	for _, call := range f.calls() {
		if strings.Contains(call, "service st") && !strings.Contains(call, "status") {
			t.Fatalf("a stopped service was changed: %q", call)
		}
	}
	if readFile(t, filepath.Join(f.state, "service")) != "stopped" || len(f.snapshots()) != 1 {
		t.Fatal("stopped service upgrade did not keep the service stopped with a snapshot")
	}
	assertContains(t, res.output, "left stopped", "shipit service start")
}

func TestInstallUpgradeWithoutServiceUsesDirectories(t *testing.T) {
	f := newInstallFixture(t, "Linux", "x86_64")
	f.withGH(true)
	r := newRelease("v1.2.3")
	f.publishRelease(r, true)
	f.installExisting("0.1.0-dev", "")
	res := f.run("--config-dir", f.config, "--data-dir", f.data, "--runtime-dir", f.runtime)
	if res.exitCode() != 0 {
		t.Fatalf("upgrade failed: %v", res.err)
	}
	snapshots := f.snapshots()
	if len(snapshots) != 1 || readFile(t, filepath.Join(snapshots[0], "data", "shipit.db")) != "database" {
		t.Fatalf("snapshot missing: %v", snapshots)
	}
	assertContains(t, readFile(t, filepath.Join(f.state, "calls")), "0.1.0-dev|--runtime-dir "+f.runtime+" health")
	assertContains(t, res.output, "shipit service install")

	// The Shipit directory environment overrides select the same directories.
	f2 := newInstallFixture(t, "Linux", "x86_64")
	f2.withGH(true)
	f2.publishRelease(r, true)
	f2.installExisting("0.1.0-dev", "")
	f2.extraEnv = append(f2.extraEnv, "SHIPIT_CONFIG_DIR="+f2.config, "SHIPIT_DATA_DIR="+f2.data, "SHIPIT_RUNTIME_DIR="+f2.runtime)
	if res := f2.run(); res.exitCode() != 0 {
		t.Fatalf("environment upgrade failed: %v", res.err)
	}
	if snapshots := f2.snapshots(); len(snapshots) != 1 || readFile(t, filepath.Join(snapshots[0], "config", "config.json")) != `{"version":1}` {
		t.Fatalf("environment snapshot missing: %v", snapshots)
	}
}

func TestInstallUpgradeRefusals(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(f *installFixture)
		args    []string
		message string
	}{
		{"service status error", func(f *installFixture) {
			f.installExisting("0.1.0-dev", "running")
			writeFile(t, filepath.Join(f.state, "status-exit"), "3", 0o644)
		}, nil, "Unable to read the Shipit service status"},
		{"foreground daemon", func(f *installFixture) {
			f.installExisting("0.1.0-dev", "")
			writeFile(t, filepath.Join(f.state, "foreground"), "", 0o644)
		}, []string{"--config-dir", "CONFIG", "--data-dir", "DATA", "--runtime-dir", "RUNTIME"}, "A Shipit daemon is running"},
		{"definition for another executable", func(f *installFixture) {
			f.installExisting("0.1.0-dev", "running")
			f.writeUnit(filepath.Join(f.root, "elsewhere", "shipit"))
		}, nil, "runs " + "ELSEWHERE"},
		{"missing definition", func(f *installFixture) {
			f.installExisting("0.1.0-dev", "running")
		}, nil, "--config-dir, --data-dir and --runtime-dir"},
		{"escaped definition", func(f *installFixture) {
			f.installExisting("0.1.0-dev", "running")
			path := f.writeUnit(f.target())
			writeFile(t, path, strings.Replace(readFile(t, path), "--data-dir \"", "--data-dir \"\\x41", 1), 0o600)
		}, nil, "--config-dir, --data-dir and --runtime-dir"},
		{"flag contradicts definition", func(f *installFixture) {
			f.installExisting("0.1.0-dev", "running")
			f.writeUnit(f.target())
		}, []string{"--data-dir", "/other/data"}, "does not match the service definition"},
		{"symbolic link target", func(f *installFixture) {
			f.installExisting("0.1.0-dev", "")
			real := filepath.Join(f.root, "real-shipit")
			if err := os.Rename(f.target(), real); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, f.target()); err != nil {
				t.Fatal(err)
			}
		}, nil, "not a regular file"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newInstallFixture(t, "Linux", "x86_64")
			f.withGH(true)
			f.publishRelease(newRelease("v1.2.3"), true)
			tc.setup(f)
			before := map[string]string{}
			if info, err := os.Lstat(f.target()); err == nil && info.Mode().IsRegular() {
				before["target"] = readFile(t, f.target())
			}
			service, _ := os.ReadFile(filepath.Join(f.state, "service"))
			args := make([]string, len(tc.args))
			for i, arg := range tc.args {
				args[i] = strings.NewReplacer("CONFIG", f.config, "DATA", f.data, "RUNTIME", f.runtime).Replace(arg)
			}
			res := f.run(args...)
			if res.exitCode() == 0 {
				t.Fatal("refused upgrade succeeded")
			}
			assertContains(t, res.output, strings.Replace(tc.message, "ELSEWHERE", filepath.Join(f.root, "elsewhere", "shipit"), 1))
			if target, ok := before["target"]; ok && readFile(t, f.target()) != target {
				t.Fatal("a refused upgrade replaced the executable")
			}
			after, _ := os.ReadFile(filepath.Join(f.state, "service"))
			if string(after) != string(service) || len(f.snapshots()) != 0 {
				t.Fatal("a refused upgrade changed the service or took a snapshot")
			}
			f.assertNoStagedFiles()
		})
	}
}

func TestInstallUpgradeStartFailurePrintsRollback(t *testing.T) {
	f := newInstallFixture(t, "Linux", "x86_64")
	f.withGH(true)
	f.publishRelease(newRelease("v1.2.3"), true)
	f.installExisting("0.1.0-dev", "running")
	f.writeUnit(f.target())
	writeFile(t, filepath.Join(f.state, "start-fails"), "", 0o644)
	res := f.run()
	if res.exitCode() == 0 {
		t.Fatal("upgrade with a failed start succeeded")
	}
	snapshots := f.snapshots()
	if len(snapshots) != 1 {
		t.Fatalf("snapshots = %v", snapshots)
	}
	assertContains(t, res.output, "did not start", "To roll back", snapshots[0])
}

func TestInstallSameVersionIsNoOp(t *testing.T) {
	f := newInstallFixture(t, "Linux", "x86_64")
	f.withGH(true)
	r := newRelease("v1.2.3")
	f.publishRelease(r, true)
	writeFile(t, f.target(), string(r.assets["shipit-linux-amd64"]), 0o755)
	res := f.run()
	if res.exitCode() != 0 {
		t.Fatalf("reinstall failed: %v", res.err)
	}
	assertContains(t, res.output, "already installed")
	if len(f.snapshots()) != 0 {
		t.Fatal("a no-op reinstall took a snapshot")
	}
}

func TestInstallScriptIsPOSIX(t *testing.T) {
	data := readFile(t, filepath.Join(repoRoot(t), "scripts", "install.sh"))
	if !strings.HasPrefix(data, "#!/bin/sh\n") || !strings.Contains(data, "set -eu") {
		t.Fatal("install.sh must be a POSIX sh script with set -eu")
	}
}

func TestInstallUsesShasumWithoutSha256sum(t *testing.T) {
	f := newInstallFixture(t, "Darwin", "x86_64")
	if !exists(filepath.Join(f.bin, "shasum")) {
		t.Skip("shasum is not available on this host")
	}
	if err := os.Remove(filepath.Join(f.bin, "sha256sum")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	f.withGH(true)
	r := newRelease("v1.2.3")
	f.publishRelease(r, true)
	if res := f.run(); res.exitCode() != 0 {
		t.Fatalf("install with shasum failed: %v", res.err)
	}
	if readFile(t, f.target()) != string(r.assets["shipit-darwin-amd64"]) {
		t.Fatal("shasum install placed the wrong executable")
	}

	tampered := newInstallFixture(t, "Darwin", "x86_64")
	_ = os.Remove(filepath.Join(tampered.bin, "sha256sum"))
	tampered.withGH(true)
	bad := newRelease("v1.2.3")
	bad.assets["shipit-darwin-amd64"] = append(bad.assets["shipit-darwin-amd64"], '#')
	tampered.publishRelease(bad, true)
	res := tampered.run()
	tampered.assertNothingInstalled(res)
	assertContains(t, res.output, "Checksum mismatch for shipit-darwin-amd64")
}
