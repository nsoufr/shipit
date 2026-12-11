package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestProjectSkillsSyncFromLinkedWorktree(t *testing.T) {
	f := newCLIFixture(t)
	main, linked := prepareOnboardingRepo(t, f)
	exclude := filepath.Join(main, ".git", "info", "exclude")
	writeOnboardingFile(t, exclude, "# keep this rule\n/private/")
	var args = []string{"skills", "sync"}
	for name, fixture := range map[string]string{"codex": onboardingCodex, "claude": onboardingClaude} {
		exe := filepath.Join(f.root, name)
		writeOnboardingFile(t, exe, fixture)
		sessionOK(t, os.Chmod(exe, 0700))
		args = append(args, "--"+name+"-executable", exe)
	}
	run := func(extra ...string) cliResult {
		t.Helper()
		cmd := f.command(t, append(args, extra...)...)
		cmd.Dir = linked
		return runCommand(t, cmd)
	}
	if got := run(); got.code != 0 {
		t.Fatalf("project sync: %#v", got)
	}
	for _, dir := range []string{".agents/skills", ".claude/skills"} {
		path := filepath.Join(dir, "shipit-shape", "SKILL.md")
		if _, err := os.Stat(filepath.Join(main, path)); err != nil {
			t.Fatal(err)
		}
		assertOnboardingAbsent(t, filepath.Join(linked, path))
		if got := buildFixtureGit(t, main, "check-ignore", path); !strings.Contains(got, path) {
			t.Fatalf("installation is visible to git add: %s", got)
		}
	}
	assertOnboardingAbsent(t, filepath.Join(main, ".gitignore"))
	before, err := os.ReadFile(exclude)
	sessionOK(t, err)
	if !strings.HasPrefix(string(before), "# keep this rule\n/private/\n") {
		t.Fatalf("existing Git exclude changed: %q", before)
	}
	if got := run(); got.code != 0 {
		t.Fatalf("second sync: %#v", got)
	}
	after, err := os.ReadFile(exclude)
	sessionOK(t, err)
	if string(before) != string(after) {
		t.Fatal("second sync duplicated exclude rules")
	}
}

func TestProjectSkillsUseAcceptedRepositoryBytes(t *testing.T) {
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	init := append([]string{"init", "--no-service", "--repo", repo}, prepareOnboardingSkills(t, f)...)
	record := successJSON[initResult](t, f, init...)
	sessionOK(t, os.Mkdir(filepath.Join(repo, "inspect"), 0700))
	source := filepath.Join(repo, "inspect", "SKILL.md")
	content := "---\nname: inspect\ndescription: Inspect the intake.\n---\nInspect the first revision.\n"
	writeOnboardingFile(t, source, content)
	writeOnboardingFile(t, filepath.Join(repo, "shipit.flow.json"),
		`{"phases":[{"name":"intake","skills":{"inspect":"inspect/SKILL.md"}}],"done":"intake"}`)
	args := syncSkillArgs(t, f)
	sync := func(extra ...string) cliResult {
		t.Helper()
		cmd := f.command(t, append(append([]string{"--json"}, args...), extra...)...)
		cmd.Dir = linked
		return runCommand(t, cmd)
	}
	accept := func() {
		t.Helper()
		view := successJSON[observedFlow](t, f, "flow", "show", "--project-id", string(record.ProjectID))
		successJSON[observedFlow](t, f, "flow", "accept", "--project-id", string(record.ProjectID), "--digest", view.Repository.Digest)
	}
	localPath := filepath.Join(repo, ".agents", "skills", "inspect", "SKILL.md")
	claudePath := filepath.Join(repo, ".claude", "skills", "inspect", "SKILL.md")
	jsonError(t, sync("--replace-conflicts"), 1, "skill_source")
	assertOnboardingAbsent(t, localPath)
	accept()
	if got := sync(); got.code != 0 {
		t.Fatalf("sync accepted skill: %#v", got)
	}
	old, err := os.ReadFile(localPath)
	sessionOK(t, err)
	if string(old) != string(projectReceiptForTest([]byte(content))) {
		t.Fatalf("unexpected installed bytes: %q", old)
	}
	revised := strings.Replace(content, "first", "second", 1)
	writeOnboardingFile(t, source, revised)
	jsonError(t, sync(), 1, "skill_source")
	still, err := os.ReadFile(localPath)
	sessionOK(t, err)
	if !bytes.Equal(still, old) {
		t.Fatal("unaccepted bytes displaced the installed skill")
	}
	accept()
	writeOnboardingFile(t, claudePath, "Local Claude edit\n")
	got := sync()
	jsonError(t, got, 1, "skills_sync")
	var partial struct{ Sync skillsSyncResult }
	sessionOK(t, json.Unmarshal([]byte(got.errOut), &partial))
	codex := byTargetSkill(partial.Sync, skills.Codex, "inspect")
	claude := byTargetSkill(partial.Sync, skills.Claude, "inspect")
	if codex.Status != skills.Updated || claude.Status != skills.Conflict {
		t.Fatalf("expected independent outcomes: %+v", partial.Sync)
	}
	backup, err := os.ReadFile(codex.BackupPath)
	sessionOK(t, err)
	if !bytes.Equal(backup, old) {
		t.Fatal("update did not preserve the prior accepted bytes")
	}
	if got := sync("--replace-conflicts"); got.code != 0 {
		t.Fatalf("replace Claude conflict: %#v", got)
	}
	for _, path := range []string{claudePath, localPath} {
		data, err := os.ReadFile(path)
		sessionOK(t, err)
		if string(data) != string(projectReceiptForTest([]byte(revised))) {
			t.Fatalf("sync did not install the new version in %s: %q", path, data)
		}
	}

	// Even with replacement consent, a skill already in the index is untouched.
	gitFixture(t, repo, "add", "-f", ".agents/skills/inspect/SKILL.md")
	jsonError(t, sync("--target", "codex", "--replace-conflicts"), 1, "skills_sync")
	indexed := buildFixtureGit(t, repo, "show", ":.agents/skills/inspect/SKILL.md")
	if !strings.Contains(indexed, "Inspect the second revision.") {
		t.Fatalf("sync changed the user's index: %q", indexed)
	}
}

func TestOverviewFlowSkillPickerCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	record := successJSON[initResult](t, f, append([]string{"init", "--no-service", "--repo", repo}, prepareOnboardingSkills(t, f)...)...)
	for _, name := range []string{"audit", "investigate", "ship"} {
		dir := filepath.Join(repo, "author", name)
		sessionOK(t, os.MkdirAll(dir, 0700))
		writeOnboardingFile(t, filepath.Join(dir, "SKILL.md"), "---\nname: "+name+"\ndescription: Flow skill.\n---\nExact instructions for "+name+".\n")
	}
	writeOnboardingFile(t, filepath.Join(repo, "shipit.flow.json"), `{"phases":[{"name":"intake","skills":{"audit":"author/audit/SKILL.md","investigate":"author/investigate/SKILL.md"},"autopilot":{"skill":"investigate","harness":"codex"}},{"name":"dispatch","skills":{"ship":"author/ship/SKILL.md"}},{"name":"done"}],"done":"done"}`)
	scope := []string{"--project-id", string(record.ProjectID)}
	view := successJSON[observedFlow](t, f, append([]string{"flow", "show"}, scope...)...)
	successJSON[observedFlow](t, f, append(append([]string{"flow", "accept"}, scope...), "--digest", view.Repository.Digest)...)
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Custom intake card"}, scope...)...)
	sync := f.command(t, syncSkillArgs(t, f)...)
	sync.Dir = repo
	if got := runCommand(t, sync); got.code != 0 {
		t.Fatalf("sync accepted flow: %#v", got)
	}

	bin := dispatchPath(t, f, "flow-harness-bin", map[string]string{"claude": dispatchHarness, "codex": dispatchHarness})
	cmd := f.command(t)
	cmd.Dir = linked // main is synced, this user-owned linked worktree is not
	cmd.Env = append(cmd.Env, "PATH="+bin)
	expect, send, resize, wait := runOverviewTTY(t, cmd)
	resize(29, 120)
	expect("choose a phase skill")
	send("s")
	expect("Choose a phase skill")
	// Enter selects the first item. The declared autopilot skill sorts first.
	send("\r")
	expect("Run investigate in Codex (sent inline)")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	send("done\r")
	expect("Codex session ended")
	raw, err := os.ReadFile(filepath.Join(bin, "codex.log"))
	sessionOK(t, err)
	if !strings.Contains(string(raw), "---\nname: investigate\ndescription: Flow skill.\n---\nExact instructions for investigate.") {
		t.Fatalf("inline launch did not include the exact authored skill: %q", raw)
	}
	send("q")
	wait(0)

	for _, phase := range []string{"dispatch", "done"} {
		task = successJSON[struct{ Task tracking.Task }](t, f, append(append([]string{"task", "move"}, scope...),
			"--task-id", string(task.ID), "--revision", strconv.FormatUint(task.Revision, 10), "--phase", phase, "--status", "queued", "--actor", "fixture", "--summary", "picker fixture")...).Task
		cmd = f.command(t)
		cmd.Dir, cmd.Env = repo, append(cmd.Env, "PATH="+bin)
		expect, send, resize, wait = runOverviewTTY(t, cmd)
		resize(29, 120)
		expect("Custom intake card")
		send("s")
		if phase == "dispatch" {
			expect("Run ship in Claude")
			// An edit after review must be caught before any new launch.
			writeOnboardingFile(t, filepath.Join(repo, "author", "ship", "SKILL.md"),
				"---\nname: ship\ndescription: Flow skill.\n---\nUnexpected changed source.\n")
			send("\r")
			expect("The phase skill changed since review.")
		} else {
			expect("done has no phase skill. Press c for a custom prompt.")
		}
		send("q")
		wait(0)
	}
}

func TestProjectSkillsOfflineNamedFlowAndSourceErrors(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	args := syncSkillArgs(t, f)
	jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 1, "project_discovery")
	f.checkout = repo
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	sessionOK(t, os.Mkdir(f.config, 0700))
	cfg := filepath.Join(f.config, "config.json")
	writeOnboardingFile(t, cfg, `{"version":99}`)
	jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 1, "configuration_error")
	writeOnboardingFile(t, cfg, `{"version":1,"flows":{"named":{"phases":[{"name":"triage","skills":{"inspect":"SKILL.md"}}],"done":"triage"}},"projects":{"`+string(owner.ID)+`":{"flow":"named"}}}`)
	authored := "---\nname: inspect\ndescription: Named flow.\n---\nReview the original report.\n"
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), authored)
	result := successJSON[skillsSyncResult](t, f, args...)
	for _, target := range result.Skills {
		if len(target.Skills) != 1 || target.Skills[0].Name != "inspect" {
			t.Fatalf("installed skills outside the selected flow: %+v", result)
		}
	}
	doc, err := phaseSkillDocument(tracking.FlowView{Source: "user", Definition: flow.Definition{
		Phases: []flow.Phase{{Name: "triage", Skills: map[string]string{"inspect": "SKILL.md"}}},
		Done:   "triage",
	}}, "triage", "inspect", cfg)
	sessionOK(t, err)
	if doc.Text() != authored || !doc.Current(repo, skills.Codex) {
		t.Fatal("dispatch did not resolve the same named flow as sync")
	}
	if _, err := phaseSkillDocument(tracking.FlowView{Source: "user"}, "triage", "inspect", cfg); err == nil {
		t.Fatal("dispatch resolved a skill outside the effective phase")
	}

	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "missing skill metadata")
	jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 1, "skill_source")
	sessionOK(t, os.Mkdir(filepath.Join(repo, "inspect"), 0700))
	writeOnboardingFile(t, filepath.Join(repo, "shipit.flow.json"), `{"phases":[{"name":"review","skills":{"inspect":"inspect/SKILL.md"}}],"done":"review"}`)
	jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 1, "skill_source")
	writeOnboardingFile(t, filepath.Join(repo, "inspect", "SKILL.md"), authored)
	got := f.call(t, append([]string{"--json"}, args...)...)
	jsonError(t, got, 1, "skill_source")
	if !strings.Contains(got.errOut, "accept") {
		t.Fatalf("offline repository sync did not explain the trust requirement: %#v", got)
	}

	got = f.call(t, append(append([]string{"--json"}, args...), "--codex-skills-dir", filepath.Join(f.root, "personal-copy"))...)
	jsonError(t, got, 2, "skills_options")
	assertOnboardingAbsent(t, filepath.Join(f.root, "personal-copy"))
}

func TestProjectSkillsRefuseMissingMainWorktreeAndUnavailableFlow(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	bare := filepath.Join(f.root, "bare.git")
	linked := filepath.Join(f.root, "bare-linked")
	gitFixture(t, f.root, "clone", "--bare", "-q", repo, bare)
	gitFixture(t, bare, "worktree", "add", "--detach", "-q", linked)
	args := syncSkillArgs(t, f)
	f.checkout = linked
	successJSON[skillsSyncResult](t, f, args...)
	if path := filepath.Join(linked, ".agents", "skills", "shipit-shape", "SKILL.md"); !strings.Contains(buildFixtureGit(t, linked, "check-ignore", path), path) {
		t.Fatalf("bare repository did not exclude %s", path)
	}

	// Simulate the Git registration disappearing after the current checkout
	// is resolved. Neither init nor standalone sync may pick a write root.
	git, err := exec.LookPath("git")
	sessionOK(t, err)
	bin := filepath.Join(f.root, "no-worktree-list")
	sessionOK(t, os.Mkdir(bin, 0700))
	wrapper := filepath.Join(bin, "git")
	writeOnboardingFile(t, wrapper, `#!/bin/sh
case "$*" in
  'worktree list --porcelain -z') exit 0 ;;
esac
exec "$SHIPIT_TEST_GIT" "$@"
`)
	sessionOK(t, os.Chmod(wrapper, 0700))
	for _, argv := range [][]string{args, {"init", "--no-service"}} {
		cmd := f.command(t, append([]string{"--json"}, argv...)...)
		cmd.Env = append(cmd.Env, "PATH="+bin+":"+os.Getenv("PATH"), "SHIPIT_TEST_GIT="+git)
		jsonError(t, runCommand(t, cmd), 1, "skill_source")
	}

	f.checkout = repo
	proxy, listener := f.withPeer(t, "flow-conflict")
	wait := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
		if req.Method != "flow.show" {
			return fmt.Errorf("unexpected request %s", req.Method)
		}
		return replyFrame(conn, []byte("{\"version\":1,\"error\":\"conflict\"}\n"))
	})
	jsonError(t, proxy.call(t, append([]string{"--json"}, args...)...), 6, "conflict")
	wait()
	assertOnboardingAbsent(t, filepath.Join(repo, ".agents"))
}

func TestInitPreservesRegistrationWhenFlowSkillsNeedAttention(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	def := filepath.Join(repo, "shipit.flow.json")
	sessionOK(t, os.Mkdir(filepath.Join(repo, "inspect"), 0700))
	source := filepath.Join(repo, "inspect", "SKILL.md")
	writeOnboardingFile(t, def, `{"phases":[{"name":"intake","skills":{"inspect":"inspect/SKILL.md"}}],"done":"intake"}`)
	writeOnboardingFile(t, source, "missing frontmatter\n")
	init := append([]string{"--json", "init", "--no-service", "--repo", repo}, prepareOnboardingSkills(t, f)...)
	jsonError(t, f.call(t, init...), 1, "skill_source")
	owner := successJSON[tracking.Project](t, f, "project", "get", "--repo", repo)
	view := successJSON[observedFlow](t, f, "flow", "show", "--repo", repo)
	successJSON[observedFlow](t, f, "flow", "accept", "--repo", repo, "--digest", view.Repository.Digest)
	jsonError(t, f.call(t, init...), 1, "skill_source")
	assertOnboardingAbsent(t, filepath.Join(repo, ".agents"))
	if again := successJSON[tracking.Project](t, f, "project", "get", "--repo", repo); again != owner {
		t.Fatal("skill-source failure changed the registered project")
	}
	sessionOK(t, os.Remove(source))
	cmd := f.command(t, append([]string{"--json"}, syncSkillArgs(t, f)...)...)
	cmd.Dir = repo
	jsonError(t, runCommand(t, cmd), 1, "skill_source")

	// The daemon can report an accepted declaration that is now missing,
	// including when this checkout no longer has a repository flow file.
	sessionOK(t, os.Remove(def))
	cmd = f.command(t, append([]string{"--json"}, syncSkillArgs(t, f)...)...)
	cmd.Dir = repo
	jsonError(t, runCommand(t, cmd), 1, "skill_source")
}

func TestOverviewDefaultFlowCardOffersItsDeclaredTADSkill(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	record := successJSON[initResult](t, f, append([]string{"init", "--no-service", "--repo", repo}, prepareOnboardingSkills(t, f)...)...)
	scope := []string{"--project-id", string(record.ProjectID)}
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Verify delivery"}, scope...)...)
	successJSON[struct{ Task tracking.Task }](t, f, append(append([]string{"task", "move"}, scope...),
		"--task-id", string(task.ID), "--revision", strconv.FormatUint(task.Revision, 10), "--phase", "tad",
		"--status", "queued", "--actor", "fixture")...)
	bin := dispatchPath(t, f, "flow-harness-bin", map[string]string{"claude": dispatchHarness, "codex": dispatchHarness})
	cmd := f.command(t)
	cmd.Dir, cmd.Env = repo, append(cmd.Env, "PATH="+bin)
	expect, send, resize, wait := runOverviewTTY(t, cmd)
	resize(29, 120)
	expect("shipit-tad")
	expect(" in Claude")
	send("h")
	expect("odex")
	send("s")
	expect("Run shipit-tad in Codex")
	send("q")
	wait(0)
}
