package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/contribyard/shipit/internal/upgrade"
)

const upgradeTestRepo = "example-owner/shipit"

// upgradeGitHub is a loopback fake of the GitHub release API. Its asset
// download redirects to a separate storage server that must receive no
// credentials, as GitHub's signed asset URLs do.
type upgradeGitHub struct {
	t         *testing.T
	api       *httptest.Server
	storage   *httptest.Server
	installer string
	mu        sync.Mutex
	requests  []string
}

func newUpgradeGitHub(t *testing.T, installerExit int) *upgradeGitHub {
	t.Helper()
	g := &upgradeGitHub{t: t}
	// The stub installer records its arguments next to the executable it
	// would replace and exits with the chosen status.
	g.installer = "#!/bin/sh\nprintf 'installer output\\n'\nprintf 'installer diagnostic\\n' >&2\n" +
		"for arg in \"$@\"; do printf '%s\\n' \"$arg\"; done > \"$SHIPIT_UPGRADE_TEST_RECORD\"\n" +
		fmt.Sprintf("exit %d\n", installerExit)
	g.storage = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.record("storage " + r.URL.Path)
		if r.Header.Get("Authorization") != "" {
			t.Errorf("storage received credentials")
		}
		_, _ = w.Write([]byte(g.installer))
	}))
	g.api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.record("api " + r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		release := func(tag string) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": tag,
				"assets": []map[string]any{
					{"id": 11, "name": "shipit-linux-amd64"},
					{"id": 12, "name": "install.sh"},
				},
			})
		}
		switch r.URL.Path {
		case "/repos/" + upgradeTestRepo + "/releases/latest":
			release("v1.2.3")
		case "/repos/" + upgradeTestRepo + "/releases/tags/v1.1.0":
			release("v1.1.0")
		case "/repos/" + upgradeTestRepo + "/releases/assets/12":
			if r.Header.Get("Accept") != "application/octet-stream" {
				t.Errorf("asset Accept = %q", r.Header.Get("Accept"))
			}
			http.Redirect(w, r, g.storage.URL+"/objects/12", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(g.api.Close)
	t.Cleanup(g.storage.Close)
	return g
}

func (g *upgradeGitHub) record(request string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requests = append(g.requests, request)
}

func (g *upgradeGitHub) calls() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.requests...)
}

type upgradeCLI struct {
	f      cliFixture
	github *upgradeGitHub
	record string
	env    []string
}

func newUpgradeCLI(t *testing.T, installerExit int) upgradeCLI {
	t.Helper()
	f := newCLIFixture(t)
	empty := filepath.Join(f.root, "empty-path")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	c := upgradeCLI{f: f, github: newUpgradeGitHub(t, installerExit), record: filepath.Join(f.root, "installer-args")}
	// No gh on PATH: the token comes from GITHUB_TOKEN.
	c.env = []string{"PATH=" + empty, "GITHUB_TOKEN=fixture-token", "GH_TOKEN=",
		upgrade.APIOverrideEnv + "=" + c.github.api.URL, "SHIPIT_UPGRADE_TEST_RECORD=" + c.record}
	return c
}

func (c upgradeCLI) call(t *testing.T, args ...string) cliResult {
	t.Helper()
	cmd := c.f.command(t, args...)
	cmd.Env = append(cmd.Env, c.env...)
	return runCommand(t, cmd)
}

func (c upgradeCLI) installerArgs(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(c.record)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func upgradeJSON(t *testing.T, got cliResult) upgradeResult {
	t.Helper()
	var result upgradeResult
	if got.code != 0 || json.Unmarshal([]byte(got.out), &result) != nil {
		t.Fatalf("upgrade did not return a JSON result: %#v", got)
	}
	return result
}

func TestUpgradeCLICheckReportsAvailableRelease(t *testing.T) {
	c := newUpgradeCLI(t, 0)
	executable := filepath.Join(c.f.root, "shipit")

	got := c.call(t, "upgrade", "--check", "--repo", upgradeTestRepo)
	want := "shipit 0.1.0-dev is installed at " + executable + ".\nRelease v1.2.3 is available. Run shipit upgrade to install it.\n"
	if got.code != 0 || got.out != want || got.errOut != "" {
		t.Fatalf("check = %#v, want stdout %q", got, want)
	}
	result := upgradeJSON(t, c.call(t, "--json", "upgrade", "--check", "--repo", upgradeTestRepo))
	if result != (upgradeResult{Installed: "0.1.0-dev", Release: "v1.2.3", Status: "available", Executable: executable}) {
		t.Fatalf("check JSON = %#v", result)
	}
	if args := c.installerArgs(t); args != nil {
		t.Fatalf("check ran the installer with %q", args)
	}
	for _, call := range c.github.calls() {
		if strings.Contains(call, "assets") || strings.HasPrefix(call, "storage") {
			t.Fatalf("check downloaded the installer: %q", c.github.calls())
		}
	}
}

func TestUpgradeCLIRunsReleaseInstallerForItsOwnExecutable(t *testing.T) {
	c := newUpgradeCLI(t, 0)
	backups := filepath.Join(c.f.root, "backups")
	config := filepath.Join(c.f.root, "explicit-config")

	got := c.call(t, "--json", "--config-dir", config, "upgrade", "--yes", "--force", "--repo", upgradeTestRepo,
		"--backup-dir", backups)
	result := upgradeJSON(t, got)
	if result != (upgradeResult{Installed: "0.1.0-dev", Release: "v1.2.3", Status: "upgraded", Executable: filepath.Join(c.f.root, "shipit")}) {
		t.Fatalf("upgrade JSON = %#v", result)
	}
	// The installer's own output goes to stderr so stdout stays the result.
	if got.errOut != "installer output\ninstaller diagnostic\n" {
		t.Fatalf("stderr = %q", got.errOut)
	}
	want := []string{"--version", "v1.2.3", "--repo", upgradeTestRepo, "--prefix", c.f.root, "--force",
		"--backup-dir", backups, "--config-dir", config}
	if args := c.installerArgs(t); strings.Join(args, "|") != strings.Join(want, "|") {
		t.Fatalf("installer args = %q, want %q", args, want)
	}
	calls := strings.Join(c.github.calls(), "\n")
	if !strings.Contains(calls, "api /repos/"+upgradeTestRepo+"/releases/assets/12") || !strings.Contains(calls, "storage /objects/12") {
		t.Fatalf("GitHub calls = %s", calls)
	}

	human := c.call(t, "upgrade", "--yes", "--repo", upgradeTestRepo, "--version", "1.1.0")
	if human.code != 0 || human.out != "Shipit upgraded from 0.1.0-dev to v1.1.0 at "+filepath.Join(c.f.root, "shipit")+".\nRun shipit to start the daemon.\n" {
		t.Fatalf("human upgrade = %#v", human)
	}
	if args := c.installerArgs(t); strings.Join(args, " ") != "--version v1.1.0 --repo "+upgradeTestRepo+" --prefix "+c.f.root {
		t.Fatalf("pinned installer args = %q", args)
	}
}

func TestUpgradeCLIConfirmsOnTerminal(t *testing.T) {
	c := newUpgradeCLI(t, 0)

	got := c.call(t, "--json", "upgrade", "--repo", upgradeTestRepo)
	jsonError(t, got, 4, "interactive_confirmation_required")

	cmd := c.f.command(t, "--json", "upgrade", "--repo", upgradeTestRepo)
	cmd.Env = append(cmd.Env, c.env...)
	jsonError(t, runConfirmedCommand(t, cmd, "no\n"), 4, "confirmation_declined")
	if args := c.installerArgs(t); args != nil {
		t.Fatalf("declined upgrade ran the installer with %q", args)
	}

	cmd = c.f.command(t, "upgrade", "--repo", upgradeTestRepo)
	cmd.Env = append(cmd.Env, c.env...)
	confirmed := runConfirmedCommand(t, cmd)
	if confirmed.code != 0 || !strings.Contains(confirmed.out, "Shipit upgraded from 0.1.0-dev to v1.2.3") {
		t.Fatalf("confirmed upgrade = %#v", confirmed)
	}
	if args := c.installerArgs(t); len(args) < 2 || args[1] != "v1.2.3" {
		t.Fatalf("confirmed installer args = %q", args)
	}
}

func TestUpgradeCLIInstallerFailure(t *testing.T) {
	c := newUpgradeCLI(t, 1)
	got := c.call(t, "--json", "upgrade", "--yes", "--repo", upgradeTestRepo)
	if got.code != 1 || !strings.HasPrefix(got.errOut, "installer output\ninstaller diagnostic\n") ||
		!strings.Contains(got.errOut, `"code":"upgrade_failed"`) || got.out != "" {
		t.Fatalf("failed installer = %#v", got)
	}
}

func TestUpgradeCLIRefusals(t *testing.T) {
	c := newUpgradeCLI(t, 0)
	for _, tt := range []struct {
		name string
		env  []string
		args []string
		code int
		want string
	}{
		{name: "delegated run", env: []string{"SHIPIT_FLOW_CREDENTIAL=fixture"}, code: 4, want: "flow_credential_denied"},
		{name: "no credentials", env: []string{"GITHUB_TOKEN="}, code: 1, want: "github_credentials"},
		{name: "refused credentials", env: []string{"GITHUB_TOKEN=wrong"}, code: 1, want: "github_unauthorized"},
		{name: "missing release", args: []string{"--version", "v9.9.9"}, code: 5, want: "release_not_found"},
		{name: "foreign API override", env: []string{upgrade.APIOverrideEnv + "=https://example.com"}, code: 2, want: "invalid_api_override"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := c.f.command(t, append([]string{"--json", "upgrade", "--check", "--repo", upgradeTestRepo}, tt.args...)...)
			cmd.Env = append(append(cmd.Env, c.env...), tt.env...)
			jsonError(t, runCommand(t, cmd), tt.code, tt.want)
		})
	}
	if args := c.installerArgs(t); args != nil {
		t.Fatalf("refusal ran the installer with %q", args)
	}
	for _, call := range c.github.calls() {
		if strings.Contains(call, "assets") {
			t.Fatalf("refusal downloaded the installer: %q", c.github.calls())
		}
	}

	for _, args := range [][]string{
		{"upgrade", "extra"},
		{"upgrade", "--version", "1.2"},
		{"upgrade", "--version", ""},
		{"upgrade", "--repo", "not a repo"},
		{"upgrade", "--backup-dir", ""},
		{"upgrade", "--check", "--yes"},
		{"upgrade", "--unit-dir", "/tmp/units"},
	} {
		if got := c.call(t, append([]string{"--json"}, args...)...); got.code != 2 || !strings.Contains(got.errOut, "invalid_arguments") {
			t.Errorf("%q = %#v", args, got)
		}
	}
	if got := c.call(t, "upgrade", "--help"); got.code != 0 || got.out != upgradeHelp {
		t.Errorf("help = %#v", got)
	}
}

func TestUpgradeCLIRefusesExecutableNotNamedShipit(t *testing.T) {
	c := newUpgradeCLI(t, 0)
	data, err := os.ReadFile(c.f.binary)
	if err != nil {
		t.Fatal(err)
	}
	renamed := filepath.Join(c.f.root, "shipit-linux-amd64")
	if err := os.WriteFile(renamed, data, 0o700); err != nil {
		t.Fatal(err)
	}
	c.f.binary = renamed
	jsonError(t, c.call(t, "--json", "upgrade", "--check", "--repo", upgradeTestRepo), 4, "unsupported_executable")
	if calls := c.github.calls(); len(calls) != 0 {
		t.Fatalf("GitHub calls = %q", calls)
	}
}

func TestUpgradeStatus(t *testing.T) {
	for _, tt := range []struct {
		installed, release string
		pinned             bool
		want               string
	}{
		{"0.1.0-dev", "v1.2.3", false, "available"},
		{"0.1.0-dev", "v1.2.3", true, "available"},
		{"1.2.2", "v1.2.3", false, "available"},
		{"1.2.3", "v1.2.3", false, "up_to_date"},
		{"1.2.3", "v1.2.3", true, "up_to_date"},
		{"1.3.0", "v1.2.3", false, "newer_installed"},
		{"1.3.0", "v1.2.3", true, "available"},
	} {
		if got := upgradeStatus(tt.installed, tt.release, tt.pinned); got != tt.want {
			t.Errorf("upgradeStatus(%q, %q, %v) = %q, want %q", tt.installed, tt.release, tt.pinned, got, tt.want)
		}
	}
}

func TestUpgradeHumanResults(t *testing.T) {
	for _, tt := range []struct {
		result upgradeResult
		want   string
	}{
		{upgradeResult{Installed: "1.2.3", Release: "v1.2.3", Status: "up_to_date", Executable: "/bin/shipit"}, "shipit 1.2.3 is installed at /bin/shipit and matches release v1.2.3.\n"},
		{upgradeResult{Installed: "1.3.0", Release: "v1.2.3", Status: "newer_installed", Executable: "/bin/shipit"}, "shipit 1.3.0 is installed at /bin/shipit, newer than the latest release v1.2.3. Use --version to install another release.\n"},
		{upgradeResult{Installed: "1.0.0", Release: "v1.2.3", Status: "available", Executable: "/bin/shipit"}, "shipit 1.0.0 is installed at /bin/shipit.\nRelease v1.2.3 is available. Run shipit upgrade to install it.\n"},
		{upgradeResult{Installed: "1.3.0", Release: "v1.2.3", Status: "available", Executable: "/bin/shipit", pinned: true}, "shipit 1.3.0 is installed at /bin/shipit.\nRelease v1.2.3 is available. Run shipit upgrade --version v1.2.3 to install it.\n"},
		{upgradeResult{Installed: "1.3.0", Release: "v1.2.3", Status: "upgraded", Executable: "/bin/shipit"}, "Shipit downgraded from 1.3.0 to v1.2.3 at /bin/shipit.\nRun shipit to start the daemon.\n"},
		{upgradeResult{Installed: "0.1.0-dev", Release: "v1.2.3", Status: "upgraded", Executable: "/bin/shipit"}, "Shipit upgraded from 0.1.0-dev to v1.2.3 at /bin/shipit.\nRun shipit to start the daemon.\n"},
	} {
		if got := humanResult(tt.result); got != tt.want {
			t.Errorf("humanResult(%#v) = %q, want %q", tt.result, got, tt.want)
		}
	}
}

func TestUpgradeProblems(t *testing.T) {
	for _, tt := range []struct {
		err  error
		code string
		exit int
	}{
		{upgrade.ErrNoCredentials, "github_credentials", 1},
		{upgrade.ErrUnauthorized, "github_unauthorized", 1},
		{upgrade.ErrNoRelease, "release_not_found", 5},
		{upgrade.ErrInvalidRelease, "invalid_release", 1},
		{upgrade.ErrUnavailable, "github_unavailable", 3},
		{upgrade.ErrAPIOverride, "invalid_api_override", 2},
		{os.ErrPermission, "upgrade_error", 1},
	} {
		got := diagnose(upgradeProblem(tt.err))
		if got.Code != tt.code || got.exit != tt.exit || got.Message == "" {
			t.Errorf("upgradeProblem(%v) = %#v", tt.err, got)
		}
	}
	if !errors.Is(upgradeProblem(context.Canceled), context.Canceled) {
		t.Error("cancellation was not preserved")
	}
}

func TestUpgradeRunFailuresBeforeTheInstaller(t *testing.T) {
	plan := upgradeResult{Installed: "1.3.0", Release: "v1.2.3", Status: "available", Executable: "/bin/shipit"}
	// A downgrade still needs confirmation on a terminal; go test has none.
	_, err := upgradeRun{plan: plan}.run(t.Context(), io.Discard)
	if got := diagnose(err); got.Code != "interactive_confirmation_required" {
		t.Errorf("unconfirmed downgrade = %#v", got)
	}
	// A release without an installer asset fails before anything runs.
	_, err = upgradeRun{plan: plan, release: upgrade.Release{Tag: "v1.2.3"}, confirmed: true}.run(t.Context(), io.Discard)
	if got := diagnose(err); got.Code != "invalid_release" {
		t.Errorf("missing installer = %#v", got)
	}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	_, err = upgradeRun{plan: plan, confirmed: true}.run(t.Context(), io.Discard)
	if got := diagnose(err); got.Code != "upgrade_error" {
		t.Errorf("missing temporary directory = %#v", got)
	}
}

func TestUpgradeInstallerProblems(t *testing.T) {
	exit := exec.Command("/bin/sh", "-c", "exit 3").Run()
	if got := diagnose(installerProblem(exit)); got.Code != "upgrade_failed" || got.exit != 1 || !strings.Contains(got.Message, "exit status 3") {
		t.Errorf("installer exit = %#v", got)
	}
	if got := diagnose(installerProblem(exec.ErrNotFound)); got.Code != "upgrade_error" {
		t.Errorf("installer start = %#v", got)
	}
}
