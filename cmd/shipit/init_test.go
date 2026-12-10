package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/service"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

const onboardingCodex = `#!/bin/sh
case "$*" in
	"--version") printf 'codex-cli 0.174.0\n' ;;
	"exec --help") cat <<'HELP'
Usage: codex exec [PROMPT]
  read from stdin
      --json
      --model
      --color
        [possible values: never]
      --sandbox
        [possible values: read-only, workspace-write]
HELP
	;;
	*) exit 81 ;;
esac
`

const onboardingClaude = `#!/bin/sh
case "$*" in
	"--version") printf '2.1.337 (Claude Code)\n' ;;
	"--help") cat <<'HELP'
Usage: claude [options] [command] [prompt]
  --input-format <format>     Input (choices: "text", "stream-json")
  --output-format <format>    Output (choices: "text", "stream-json")
  --permission-mode <mode>    Permission (choices: "acceptEdits", "dontAsk")
  --permission-prompts <mode> Prompts (choices: "host", "none")
  --model <model>
  --settings <settings>
  --print
  --verbose
HELP
	;;
	*) exit 82 ;;
esac
`

type observedOnboarding struct {
	Version int                       `json:"version"`
	Status  string                    `json:"status"`
	Owner   project.ID                `json:"project_id"`
	Project tracking.Project          `json:"project"`
	Control tracking.ExecutionControl `json:"execution"`
	Skills  []skills.TargetResult     `json:"skills"`
}

func prepareOnboardingRepo(t *testing.T, f cliFixture) (string, string) {
	t.Helper()
	repo, linked := filepath.Join(f.root, "onboard-source"), filepath.Join(f.root, "onboard-linked")
	gitFixture(t, f.root, "init", "-q", repo)
	gitFixture(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "fixture")
	gitFixture(t, repo, "worktree", "add", "--detach", "-q", linked)
	return repo, linked
}

func prepareOnboardingSkills(t *testing.T, f cliFixture) []string {
	t.Helper()
	var args []string
	for _, target := range []struct {
		name, script string
	}{{"codex", onboardingCodex}, {"claude", onboardingClaude}} {
		exe := filepath.Join(f.root, target.name)
		if err := os.WriteFile(exe, []byte(target.script), 0700); err != nil {
			t.Fatal(err)
		}
		args = append(args, "--"+target.name+"-executable", exe,
			"--"+target.name+"-skills-dir", exe+"-skills",
			"--"+target.name+"-legacy-dir", exe+"-legacy")
	}
	return append(args, "--skill-backup-dir", filepath.Join(f.root, "skill-backups"))
}

func TestRepositoryOnboardingCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	skillArgs := prepareOnboardingSkills(t, f)
	before := gitSnapshot(t, repo)
	stop := f.startDaemon(t, "daemon")
	init := func(dir string, extra ...string) observedOnboarding {
		t.Helper()
		args := append([]string{"--json", "init", "--no-service"}, skillArgs...)
		cmd := f.command(t, append(args, extra...)...)
		cmd.Dir = dir
		got := runCommand(t, cmd)
		var result observedOnboarding
		if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), &result) != nil {
			t.Fatalf("onboarding in %s: %#v", dir, got)
		}
		return result
	}

	first := init(linked, "--role", "build=codex:exact-model", "--global-role", "qa=claude-code")
	identity, err := project.Discover(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if first.Version != 1 || first.Status != "complete" || first.Owner != identity.ID ||
		first.Project.ID != identity.ID || first.Project.Name != filepath.Base(repo) ||
		first.Control.ProjectID != identity.ID || first.Control.State != tracking.ExecutionPaused || first.Control.Revision != 0 {
		t.Fatalf("first onboarding: %+v", first)
	}
	testSkillResults := func(result observedOnboarding, want skills.Status) {
		t.Helper()
		if len(result.Skills) != 2 || result.Skills[0].Target != skills.Codex || result.Skills[1].Target != skills.Claude {
			t.Fatalf("default installer decisions: %+v", result.Skills)
		}
		for _, target := range result.Skills {
			if target.Status != skills.Complete || target.BundleVersion < 1 || len(target.Skills) != 5 {
				t.Fatalf("target did not install all skills: %+v", target)
			}
			for _, skill := range target.Skills {
				if skill.Status != want {
					t.Fatalf("skill receipt: %+v", skill)
				}
			}
		}
	}
	testSkillResults(first, skills.Installed)
	cfg, err := config.Load(filepath.Join(f.config, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	settings, exists := cfg.Project(identity.ID)
	if !exists || settings.Backend != config.Local || settings.Concurrency != 20 || cfg.GlobalLimit() != 0 ||
		settings.Roles["build"] != (config.Route{Harness: config.Codex, Model: "exact-model"}) ||
		settings.Roles["qa"] != (config.Route{Harness: config.ClaudeCode}) {
		t.Fatalf("configuration: %+v, exists=%t", settings, exists)
	}
	task := successJSON[tracking.Task](t, f, "task", "create", "--repo", repo, "--title", "Keep existing task")
	repeat := init(repo, "--name", "keep the original name", "--role", "build=codex:exact-model", "--global-role", "qa=claude-code")
	testSkillResults(repeat, skills.Unchanged)
	if repeat.Project != first.Project || repeat.Control != first.Control {
		t.Fatalf("repeat modified project or execution control: %+v", repeat)
	}
	stop(syscall.SIGTERM)
	stop = f.startDaemon(t, "daemon")
	if got := successJSON[tracking.Task](t, f, "task", "get", "--repo", linked, "--task-id", string(task.ID)); !reflect.DeepEqual(got, task) {
		t.Fatalf("task did not survive onboarding and reopen: %+v", got)
	}
	stop(syscall.SIGTERM)
	if after := gitSnapshot(t, repo); after != before {
		t.Fatalf("repository changed: before %q, after %q", before, after)
	}
	if names, err := os.ReadDir(linked); err != nil || len(names) != 1 || names[0].Name() != ".git" {
		t.Fatalf("linked repository received setup files: %v, %v", names, err)
	}
}

func TestOnboardingRefusesForeignDaemonAndRepoWritePaths(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	args := append([]string{"init", "--no-service", "--repo", repo}, prepareOnboardingSkills(t, f)...)

	t.Run("different data root", func(t *testing.T) {
		stop := f.startDaemon(t, "daemon")
		defer stop(syscall.SIGTERM)
		got := f.call(t, append([]string{"--json", "--data-dir", f.data + "-other"}, args...)...)
		jsonError(t, got, 6, "daemon_configuration_mismatch")
		list := successJSON[tracking.Page[tracking.Project]](t, f, "project", "list")
		if len(list.Items) != 0 {
			t.Fatalf("registered in the wrong database: %+v", list)
		}
	})
	t.Run("repository config directory", func(t *testing.T) {
		before := gitSnapshot(t, repo)
		got := f.call(t, append([]string{"--json", "--config-dir", filepath.Join(repo, "setup")}, args...)...)
		jsonError(t, got, 1, "onboarding_repository_path")
		if after := gitSnapshot(t, repo); after != before || strings.Contains(after, "setup") {
			t.Fatalf("refused onboarding wrote into the repository: %q", after)
		}
	})
}

func TestOnboardingFreshService(t *testing.T) {
	m := newManagerFixture(t)
	testOnboardingFreshService(t, m)
}

func TestFedoraPolicyOnboarding(t *testing.T) {
	testOnboardingFreshService(t, newFedoraManagerFixture(t))
}

func TestFedoraPolicyOnboardingConflictAfterPublication(t *testing.T) {
	m := newFedoraManagerFixture(t)
	f := m.f
	repo, _ := prepareOnboardingRepo(t, f)
	extra := filepath.Join(t.TempDir(), "exec.conf")
	if err := os.WriteFile(extra, []byte("[Service]\nExecStart=\nExecStart=/bin/false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.dropIns += " " + extra
	m.mu.Unlock()
	args := append([]string{"--json", "init", "--repo", repo, "--unit-dir", m.unitDir}, prepareOnboardingSkills(t, f)...)
	call := func() cliResult {
		t.Helper()
		cmd := f.command(t, args...)
		cmd.Env = append(cmd.Env, "PATH="+m.binDir+":"+os.Getenv("PATH"), "SHIPIT_TEST_SYSTEMCTL_URL="+m.endpoint,
			"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
		return runCommand(t, cmd)
	}
	got := call()
	jsonError(t, got, 6, "service_conflict")
	receipt := partialInitReceipt(t, got)
	expectInstall := service.Result{Action: "install", Unit: "shipit.service", UnitFile: "published"}
	if receipt.Status != "partial" || receipt.Daemon.Status != "unavailable" ||
		receipt.Daemon.Install == nil || *receipt.Daemon.Install != expectInstall || receipt.Daemon.Start != nil ||
		receipt.Project != nil || receipt.Config != nil || len(receipt.Skills) != 0 {
		t.Fatalf("conflicting onboarding receipt: %+v", receipt)
	}
	for _, path := range []string{f.config, f.data, f.run, filepath.Join(f.root, "codex-skills")} {
		assertOnboardingAbsent(t, path)
	}
	published, err := os.Stat(m.unitPath())
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	calls := append([]string(nil), m.seen...)
	m.dropIns = fedoraPolicyFixture
	m.mu.Unlock()
	if !reflect.DeepEqual(calls, []string{"show", "daemon-reload", "show"}) {
		t.Fatalf("manager calls before conflict: %v", calls)
	}
	got = call()
	var result initResult
	if got.code != 0 || json.Unmarshal([]byte(got.out), &result) != nil || result.Status != "complete" ||
		result.Daemon.Install == nil || result.Daemon.Install.UnitFile != "present" ||
		result.Daemon.Start == nil || result.Daemon.Start.Status != "running" || result.Project == nil {
		t.Fatalf("onboarding retry: %#v, receipt %+v", got, result)
	}
	after, err := os.Stat(m.unitPath())
	if err != nil || !os.SameFile(published, after) {
		t.Fatalf("retry replaced published unit: %v", err)
	}
	assertServiceResult(t, m.call(t, "stop"), "stop", "stopped")
}

func testOnboardingFreshService(t *testing.T, m *managerFixture) {
	t.Helper()
	f := m.f
	repo, _ := prepareOnboardingRepo(t, f)
	args := append([]string{"--json", "init", "--repo", repo, "--unit-dir", m.unitDir}, prepareOnboardingSkills(t, f)...)
	call := func(f cliFixture, options ...string) cliResult {
		t.Helper()
		cmd := f.command(t, options...)
		cmd.Env = append(cmd.Env, "PATH="+m.binDir+":"+os.Getenv("PATH"), "SHIPIT_TEST_SYSTEMCTL_URL="+m.endpoint,
			"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
		return runCommand(t, cmd)
	}
	got := call(f, args...)
	var result struct {
		Status string
		Daemon initDaemon
	}
	if got.code != 0 || json.Unmarshal([]byte(got.out), &result) != nil || result.Status != "complete" ||
		result.Daemon.Status != "ready" || result.Daemon.Install == nil || result.Daemon.Install.UnitFile != "published" ||
		result.Daemon.Start == nil || result.Daemon.Start.Status != "running" {
		t.Fatalf("fresh service onboarding = %#v, receipt = %+v", got, result)
	}
	owner := successJSON[tracking.Project](t, f, "project", "get", "--repo", repo)
	if !owner.ID.Valid() {
		t.Fatal("project was never registered by the managed daemon")
	}
	if got := m.call(t, "stop"); got.code != 0 {
		t.Fatalf("stop synthetic service: %#v", got)
	}
	human := call(f, args[1:]...)
	if human.code != 0 || !strings.Contains(human.out, "Service definition present") {
		t.Fatalf("human service receipt: %#v", human)
	}
	if got := m.call(t, "stop"); got.code != 0 {
		t.Fatalf("stop reconciled synthetic service: %#v", got)
	}
	foreign := f
	foreign.data += "-foreign"
	got = call(foreign, args...)
	jsonError(t, got, 6, "service_conflict")
	if _, err := os.Stat(foreign.data); !os.IsNotExist(err) {
		t.Fatalf("conflicting service touched foreign data: %v", err)
	}

	f.gitOnlyPATH(t, func(path string) {
		missingArgs := append([]string(nil), args...)
		missingArgs[5] = m.unitDir + "-unavailable"
		cmd := f.command(t, missingArgs...)
		cmd.Env = append(cmd.Env, "PATH="+path)
		got := runCommand(t, cmd)
		jsonError(t, got, 3, "service_manager_unavailable")
		if _, err := os.Stat(m.unitDir + "-unavailable"); !os.IsNotExist(err) {
			t.Fatalf("missing manager wrote files: %v", err)
		}
	})
}

func TestOnboardingReportsServicePublicationOnManagerFailure(t *testing.T) {
	for _, tc := range []struct {
		name, code, status string
		exit               int
		failReload         func(http.ResponseWriter)
	}{
		{"rejected", "service_manager_command", "partial", 1, func(w http.ResponseWriter) {
			w.Header().Set("X-Exit-Code", "2")
		}},
		{"interrupted", "service_uncertain", "uncertain", 7, func(w http.ResponseWriter) {
			w.Header().Set("X-Terminate-Process", "yes")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newManagerFixture(t)
			f := m.f
			repo, _ := prepareOnboardingRepo(t, f)
			m.onCommand(func(w http.ResponseWriter, args []string) bool {
				if args[0] != "daemon-reload" {
					return false
				}
				tc.failReload(w)
				return true
			})
			args := append([]string{"--json", "init", "--repo", repo, "--unit-dir", m.unitDir}, prepareOnboardingSkills(t, f)...)
			cmd := f.command(t, args...)
			cmd.Env = append(cmd.Env, "PATH="+m.binDir+":"+os.Getenv("PATH"), "SHIPIT_TEST_SYSTEMCTL_URL="+m.endpoint,
				"GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
			got := runCommand(t, cmd)
			jsonError(t, got, tc.exit, tc.code)
			receipt := partialInitReceipt(t, got)
			expectInstall := service.Result{Action: "install", Unit: "shipit.service", UnitFile: "published"}
			if receipt.Status != tc.status || receipt.Daemon.Status != "unavailable" ||
				receipt.Daemon.Install == nil || *receipt.Daemon.Install != expectInstall || receipt.Daemon.Start != nil ||
				receipt.Project != nil || receipt.Config != nil || len(receipt.Skills) != 0 {
				t.Fatalf("service onboarding receipt = %+v", receipt)
			}
			if _, err := os.Stat(m.unitPath()); err != nil {
				t.Fatalf("confirmed service file is missing: %v", err)
			}
			for _, path := range []string{f.config, f.data, filepath.Join(f.root, "codex-skills")} {
				assertOnboardingAbsent(t, path)
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if !reflect.DeepEqual(m.seen, []string{"show", "daemon-reload"}) {
				t.Fatalf("unexpected manager calls: %v", m.seen)
			}
		})
	}
}

func (f cliFixture) gitOnlyPATH(t *testing.T, run func(string)) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.root, "git-only")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(git, filepath.Join(path, "git")); err != nil {
		t.Fatal(err)
	}
	run(path)
}

func TestOnboardingReplayAndPartialSkills(t *testing.T) {
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	skillArgs := prepareOnboardingSkills(t, f)
	args := append([]string{"--json", "init", "--no-service", "--repo", linked}, skillArgs...)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	proxy, listener := f.withPeer(t, "lost-onboarding")
	lost := servePeer(t, listener, func(_ *net.UnixConn, req requestFrame) error {
		if req.Method != "project.onboard" {
			return fmt.Errorf("unexpected onboarding wire request: %+v", req)
		}
		frame, err := forwardFrame(f.run, req)
		if err == nil && (!bytes.Contains(frame, []byte(`"registration":"created"`)) ||
			!bytes.Contains(frame, []byte(`"config_status":"published"`))) {
			return fmt.Errorf("unexpected forwarded reply: %s", frame)
		}
		return err
	})
	got := proxy.call(t, args...)
	jsonError(t, got, 7, "uncertain_write")
	receipt := partialInitReceipt(t, got)
	if receipt.Status != "uncertain" || receipt.Project != nil || len(receipt.Skills) != 0 || len(receipt.NextSteps) != 1 {
		t.Fatalf("uncertain reply reported an unverified state: %+v", receipt)
	}
	lost()
	assertOnboardingAbsent(t, filepath.Join(f.root, "codex-skills"))

	proxy, listener = f.withPeer(t, "unusable-onboarding")
	unusable := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
		if req.Method != "project.onboard" {
			return fmt.Errorf("unexpected onboarding wire request: %+v", req)
		}
		frame, err := forwardFrame(f.run, req)
		if err != nil {
			return err
		}
		if !bytes.Contains(frame, []byte(`"registration":"existing"`)) {
			return fmt.Errorf("unexpected forwarded reply: %s", frame)
		}
		return replyFrame(conn, []byte("{\"version\":1,\"error\":\"artifact_content\"}\n"))
	})
	got = proxy.call(t, args...)
	jsonError(t, got, 7, "uncertain_write")
	receipt = partialInitReceipt(t, got)
	if receipt.Status != "uncertain" || receipt.Daemon.Status != "uncertain" || receipt.Project != nil ||
		len(receipt.Skills) != 0 || len(receipt.NextSteps) != 1 || receipt.NextSteps[0].Code != "retry_onboarding" {
		t.Fatalf("unusable reply reported an unverified state: %+v", receipt)
	}
	unusable()
	assertOnboardingAbsent(t, filepath.Join(f.root, "codex-skills"))

	projectRecord := successJSON[tracking.Project](t, f, "project", "get", "--repo", repo)
	inbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--repo", repo)
	if len(inbox.Items) != 1 || inbox.Items[0].Kind != tracking.InboxNotification {
		t.Fatalf("lost reply did not retain the offer: %+v", inbox)
	}
	offerID := string(inbox.Items[0].ID)
	resolved := successJSON[tracking.InboxEntry](t, f, "inbox", "resolve", "--repo", repo, "--entry-id",
		offerID, "--revision", "1", "--actor", "Operator", "--disposition", "dismissed")
	args = append([]string{"init", "--no-service", "--repo", repo}, skillArgs...)
	first := successJSON[initResult](t, f, args...)
	if first.Status != "complete" || first.Project == nil || *first.Project != projectRecord || first.Registration != "existing" ||
		first.ConfigStatus != "unchanged" || first.OfferID != resolved.ID || len(first.NextSteps) != 2 ||
		first.NextSteps[1].Code != "configure_routing" {
		t.Fatalf("reconciliation result = %+v", first)
	}
	afterOffer := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--repo", repo)
	if len(afterOffer.Items) != 1 || !reflect.DeepEqual(afterOffer.Items[0], resolved) {
		t.Fatalf("replay duplicated or reopened the offer: %+v", afterOffer)
	}

	edit := filepath.Join(f.root, "codex-skills", "shipit-qa", "SKILL.md")
	writeOnboardingFile(t, edit, "Preserve my personal changes")
	if err := os.Remove(filepath.Join(f.root, "claude")); err != nil {
		t.Fatal(err)
	}
	enabled := successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable",
		"--repo", repo, "--revision", "0", "--actor", "Operator")
	got = f.call(t, append([]string{"--json"}, args...)...)
	jsonError(t, got, 1, "onboarding_skills")
	receipt = partialInitReceipt(t, got)
	if receipt.Status != "partial" || receipt.Project == nil || *receipt.Project != projectRecord ||
		receipt.Execution == nil || *receipt.Execution != enabled || len(receipt.Skills) != 2 ||
		receipt.Skills[0].Status != skills.Incomplete || receipt.Skills[1].Status != skills.Unavailable {
		t.Fatalf("partial skill failure lost usable registration: %+v", receipt)
	}
	if contents, err := os.ReadFile(edit); err != nil || string(contents) != "Preserve my personal changes" {
		t.Fatalf("skill was changed: %q, %v", contents, err)
	}
	human := f.call(t, args...)
	if human.code != 1 || human.out != "" || !strings.Contains(human.errOut, "Execution enabled") ||
		!strings.Contains(human.errOut, "claude skills unavailable") || !strings.Contains(human.errOut, edit) {
		t.Fatalf("human partial result: %#v", human)
	}
	writeOnboardingFile(t, filepath.Join(f.root, "claude"), onboardingClaude)
	if err := os.Chmod(filepath.Join(f.root, "claude"), 0700); err != nil {
		t.Fatal(err)
	}
	onlyClaude := successJSON[initResult](t, f, append(args, "--skill-target", "claude")...)
	if onlyClaude.Status != "complete" || len(onlyClaude.Skills) != 1 || onlyClaude.Skills[0].Target != skills.Claude {
		t.Fatalf("single target still counted the Codex conflict: %+v", onlyClaude)
	}

	// Init resolves conflicts with the same choices as skills sync.
	got = f.call(t, append([]string{"--json"}, args...)...)
	jsonError(t, got, 1, "onboarding_skills")
	if !strings.Contains(got.errOut, "--replace-conflicts") || !strings.Contains(got.errOut, "--keep-conflicts") {
		t.Fatalf("init hint: %s", got.errOut)
	}
	jsonError(t, f.call(t, append(append([]string{"--json"}, args...), "--keep-conflicts", "--replace-conflicts")...), 2, "invalid_arguments")
	kept := successJSON[initResult](t, f, append(args, "--keep-conflicts")...)
	if kept.Status != "complete" || kept.Skills[0].Status != skills.Complete {
		t.Fatalf("init keep: %+v", kept)
	}
	for _, skill := range kept.Skills[0].Skills {
		if skill.Name == "shipit-qa" && (skill.Status != skills.Kept || skill.KeptPath != filepath.Dir(edit)) {
			t.Fatalf("init kept skill: %+v", skill)
		}
	}
	writeOnboardingFile(t, edit, "Changed again")
	replaced := successJSON[initResult](t, f, append(args, "--replace-conflicts")...)
	for _, skill := range replaced.Skills[0].Skills {
		if skill.Name == "shipit-qa" && (skill.Status != skills.Replaced || len(skill.Replaced) != 1 ||
			filepath.Dir(skill.Replaced[0].BackupPath) != filepath.Join(f.root, "skill-backups")) {
			t.Fatalf("init replaced skill: %+v", skill)
		}
	}
}

func partialInitReceipt(t *testing.T, got cliResult) initResult {
	t.Helper()
	var result struct {
		Onboarding initResult
	}
	if err := json.Unmarshal([]byte(got.errOut), &result); err != nil {
		t.Fatalf("partial onboarding receipt %q: %v", got.errOut, err)
	}
	return result.Onboarding
}

func assertOnboardingAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected onboarding path %s: %v", path, err)
	}
}

func writeOnboardingFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestOnboardingArgumentsConfigAndRepositoryAliases(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	skillArgs := prepareOnboardingSkills(t, f)
	base := append([]string{"init", "--no-service", "--repo", repo}, skillArgs...)
	call := func(args ...string) cliResult {
		return f.call(t, append([]string{"--json"}, args...)...)
	}
	if got := f.call(t, "init", "--help"); got.code != 0 || !strings.Contains(got.out, "--global-role") {
		t.Fatalf("init help: %#v", got)
	}
	for _, bad := range [][]string{{"unexpected"}, {"--role", "no-spec"}, {"--role", "qa=codex:"},
		{"--role", "qa=codex", "--role", "qa=claude-code"}, {"--name", ""}, {"--unit-dir", f.root}} {
		jsonError(t, call(append(append([]string(nil), base...), bad...)...), 2, "invalid_arguments")
	}
	jsonError(t, call(append(base, "--name", " ")...), 4, "invalid_input")
	jsonError(t, call(append(base, "--skill-target", "unknown")...), 2, "onboarding_skill_options")
	jsonError(t, call(append(base, "--backend", "todoist")...), 1, "unsupported_backend")
	jsonError(t, call(append(base, "--backend", "bad")...), 1, "configuration_error")
	jsonError(t, call(append(base, "--role", "qa=claude")...), 1, "configuration_error")
	jsonError(t, call("init", "--no-service", "--repo", f.root), 1, "project_discovery")
	got := call(base...)
	jsonError(t, got, 3, "unavailable")
	if !strings.Contains(got.errOut, "separate terminal") {
		t.Fatalf("absent service instructions: %s", got.errOut)
	}
	for _, path := range []string{f.config, f.data, f.run, filepath.Join(f.root, "codex-skills")} {
		assertOnboardingAbsent(t, path)
	}

	alias := filepath.Join(f.root, "checkout")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	jsonError(t, call(append([]string{"--config-dir", filepath.Join(alias, "new-directory")}, base...)...), 1, "onboarding_repository_path")
	skillUnsafe := append([]string(nil), base...)
	skillUnsafe[7] = filepath.Join(alias, "new-skills")
	jsonError(t, call(skillUnsafe...), 1, "onboarding_repository_path")
	assertOnboardingAbsent(t, filepath.Join(repo, "new-directory"))
	assertOnboardingAbsent(t, filepath.Join(repo, "new-skills"))

	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	if err := os.Mkdir(f.config, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.config, "config.json")
	writeOnboardingFile(t, path, `{"version": 99}`)
	jsonError(t, call(base...), 1, "configuration_error")
	writeOnboardingFile(t, path, `{"version":1,"backend":"todoist"}`)
	jsonError(t, call(base...), 1, "unsupported_backend")
	external := filepath.Join(f.root, "personal-config.json")
	writeOnboardingFile(t, external, `{"version":1}`)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, path); err != nil {
		t.Fatal(err)
	}
	jsonError(t, call(base...), 1, "configuration_write")
	if contents, err := os.ReadFile(external); err != nil || string(contents) != `{"version":1}` {
		t.Fatalf("symlink target was changed: %q, %v", contents, err)
	}
	list := successJSON[tracking.Page[tracking.Project]](t, f, "project", "list")
	if len(list.Items) != 0 {
		t.Fatalf("invalid configuration created a project: %+v", list)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	foreign := strings.Repeat("c", 64)
	writeOnboardingFile(t, path, fmt.Sprintf(`{"version":1,"backend":"todoist","global_concurrency":3,"project_concurrency":8,"roles":{"shape":{"harness":"codex","model":"keep"}},"projects":{"%s":{"concurrency":2,"backend":"todoist","roles":{"build":{"harness":"claude-code","model":"other"}}}}}`, foreign))
	got = f.call(t, append(base, "--backend", "local", "--role", "build=claude-code:exact:variant")...)
	if got.code != 0 || !strings.Contains(got.out, "exact:variant") || !strings.Contains(got.out, "local tracking") || got.errOut != "" {
		t.Fatalf("human successful receipt: %#v", got)
	}
	settings, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	foreignCfg, exists := settings.Project(project.ID(foreign))
	if !exists || settings.GlobalLimit() != 3 || foreignCfg.Concurrency != 2 || foreignCfg.Backend != config.Todoist ||
		foreignCfg.Roles["shape"].Model != "keep" || foreignCfg.Roles["build"].Model != "other" {
		t.Fatalf("unrelated settings changed: %+v", foreignCfg)
	}
}

func TestOnboardingLateFailuresPreserveKnownState(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	args := append([]string{"--json", "init", "--no-service", "--repo", repo}, prepareOnboardingSkills(t, f)...)
	owner, err := project.Discover(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	uncertain, peer := f.withPeer(t, "uncertain-config")
	wait := servePeer(t, peer, func(conn *net.UnixConn, _ requestFrame) error {
		return replyFrame(conn, fmt.Appendf(nil, "{\"version\":1,\"result\":{\"project_id\":%q,\"config_status\":\"uncertain\",\"failure\":\"configuration_write_uncertain\"}}\n", owner.ID))
	})
	got := uncertain.call(t, args...)
	jsonError(t, got, 7, "configuration_write_uncertain")
	if found := partialInitReceipt(t, got); found.Status != "uncertain" || found.Config != nil || found.Project != nil {
		t.Fatalf("unconfirmed config effect: %+v", found)
	}
	wait()

	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	proxy, peer := f.withPeer(t, "late-skill-root")
	wait = servePeer(t, peer, func(conn *net.UnixConn, req requestFrame) error {
		frame, err := forwardFrame(f.run, req)
		if err != nil {
			return err
		}
		if err := os.Symlink(repo, filepath.Join(f.root, "codex-skills")); err != nil {
			return err
		}
		return replyFrame(conn, frame)
	})
	got = proxy.call(t, args...)
	jsonError(t, got, 1, "onboarding_repository_path")
	found := partialInitReceipt(t, got)
	if found.Status != "partial" || found.Project == nil || found.Project.ID != owner.ID || found.Registration != "created" ||
		found.ConfigStatus != "published" || !found.OfferID.Valid() || len(found.Skills) != 0 {
		t.Fatalf("late unsafe installer path hid successful registration: %+v", found)
	}
	wait()
	assertOnboardingAbsent(t, filepath.Join(repo, "shipit-qa"))
}

func TestOnboardingServicePathAndHostChecks(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	global := globalOptions{configDir: f.config, dataDir: f.data, runtimeDir: f.run}
	state := initDaemon{}
	opts := initOptions{unitDir: filepath.Join(f.root, "systemd")}
	if err := opts.startService(t.Context(), global, serviceHost{platform: "other"}, []string{repo}, &state); err != service.ErrUnsupported {
		t.Fatalf("unsupported manager: %v", err)
	}
	host := serviceHost{platform: "linux", executable: func() (string, error) { return "", os.ErrNotExist }}
	if err := opts.startService(t.Context(), global, host, []string{repo}, &state); err != service.ErrExecutable {
		t.Fatalf("invalid executable: %v", err)
	}
	opts.unitDir = "relative"
	if err := opts.startService(t.Context(), global, host, []string{repo}, &state); err != service.ErrPath {
		t.Fatalf("invalid unit directory: %v", err)
	}
	opts.unitDir = filepath.Join(repo, "unit")
	if err := opts.startService(t.Context(), global, host, []string{repo}, &state); err != initRepositoryPath {
		t.Fatalf("unit directory in repository: %v", err)
	}
	assertOnboardingAbsent(t, opts.unitDir)
}

func TestOnboardingConfigFailureAtRegistrationReceipt(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	args := append([]string{"--json", "init", "--no-service", "--repo", repo}, prepareOnboardingSkills(t, f)...)
	owner, err := project.Discover(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	proxy, listener := f.withPeer(t, "registration-failed")
	wait := servePeer(t, listener, func(conn *net.UnixConn, _ requestFrame) error {
		return replyFrame(conn, fmt.Appendf(nil, "{\"version\":1,\"result\":{\"project_id\":%q,\"config_status\":\"published\",\"config\":{\"backend\":\"local\",\"concurrency\":20,\"roles\":{}},\"failure\":\"onboarding_registration\"}}\n", owner.ID))
	})
	got := proxy.call(t, args...)
	jsonError(t, got, 1, "onboarding_registration")
	result := partialInitReceipt(t, got)
	if result.Status != "partial" || result.ConfigStatus != "published" || result.Project != nil || len(result.Skills) != 0 {
		t.Fatalf("configuration publication was lost in the report: %+v", result)
	}
	wait()

	got = f.call(t, append([]string{"--runtime-dir", "relative"}, args[1:]...)...)
	if got.code == 0 || !strings.Contains(got.errOut, "unsafe") {
		t.Fatalf("invalid runtime passed initial argument validation: %#v", got)
	}
}

func TestOnboardingUsesDefaultBackupDirectory(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	override := prepareOnboardingSkills(t, f)
	args := append([]string{"init", "--no-service", "--repo", repo}, override[:len(override)-2]...)
	legacy, err := os.ReadFile(filepath.Join("..", "..", "internal", "skills", "testdata", "shipit-qa-v1.md"))
	if err != nil {
		t.Fatal(err)
	}
	legacy = append(legacy, []byte("<!-- shipit-skill/v1 1 2afd53ef11a944a64957aa99d5239619b5c009fa1386c54608d1578911f518e0 -->\n")...)
	dest := filepath.Join(f.root, "codex-skills", "shipit-qa", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		t.Fatal(err)
	}
	writeOnboardingFile(t, dest, string(legacy))
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	got := f.call(t, args...)
	backupDir := filepath.Join(f.data, "skill-backups")
	if got.code != 0 || !strings.Contains(got.out, "shipit-qa updated (backup ") || !strings.Contains(got.out, backupDir) {
		t.Fatalf("managed upgrade did not report the default backup: %#v", got)
	}
	files, err := os.ReadDir(backupDir)
	if err != nil || len(files) != 1 {
		t.Fatalf("backup files: %v, %v", files, err)
	}
	preserved, err := os.ReadFile(filepath.Join(backupDir, files[0].Name()))
	if err != nil || !bytes.Equal(preserved, legacy) {
		t.Fatalf("backup lost previous managed bytes: %v", err)
	}
}

func TestOnboardingPersistsCanonicalRepositoryForLegacyProject(t *testing.T) {
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	args := append([]string{"init", "--no-service", "--repo"}, prepareOnboardingSkills(t, f)...)
	stop := f.startDaemon(t, "daemon")
	legacy := successJSON[tracking.Project](t, f, "project", "create", "--repo", repo,
		"--name", "Existing name", "--description", "Existing description")
	identity, err := project.Discover(t.Context(), linked)
	if err != nil {
		t.Fatal(err)
	}
	init := func(dir string) {
		t.Helper()
		current := append(append([]string(nil), args[:3]...), dir)
		current = append(current, args[3:]...)
		receipt := successJSON[struct {
			Registration string
			Project      tracking.Project
			Repository   struct {
				ProjectID project.ID `json:"project_id"`
				CommonDir string     `json:"common_dir"`
			}
		}](t, f, current...)
		if receipt.Registration != "existing" || receipt.Project != legacy ||
			receipt.Repository.ProjectID != legacy.ID || receipt.Repository.CommonDir != identity.CommonDir {
			t.Fatalf("onboarding must retain the canonical repository source: %+v", receipt)
		}
	}
	init(linked)
	stop(syscall.SIGTERM)
	gitFixture(t, repo, "worktree", "remove", linked)
	stop = f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	init(repo)
}
