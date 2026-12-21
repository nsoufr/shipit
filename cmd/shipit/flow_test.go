package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

type observedFlow struct {
	Source     string `json:"source"`
	Name       string `json:"name"`
	Repository *struct {
		Digest string `json:"digest"`
	} `json:"repository"`
	Problem           string              `json:"problem"`
	Paused            []string            `json:"paused_phases"`
	EffectiveStatuses map[string][]string `json:"effective_statuses"`
}

func TestFlowCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	stop := f.startDaemon(t, "daemon")
	cmd := f.command(t, append([]string{"--json", "init", "--no-service"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = linked
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	scope := []string{"--project-id", string(registered.Owner)}
	read := func(action string) observedFlow {
		return successJSON[observedFlow](t, f, append([]string{"flow", action}, scope...)...)
	}
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got := read("show"); got.Source != "default" || got.Name != "default" {
		t.Fatalf("legacy flow: %+v", got)
	}
	user := `{"version":1,"flows":{"personal":{"phases":[{"name":"triage","skills":{"inspect":"skills/SKILL.md"}}],"done":"triage"}},"projects":{"` + string(registered.Owner) + `":{"flow":"personal"}}}`
	write(f.config, "config.json", user)
	jsonError(t, f.call(t, append([]string{"--json", "flow", "validate"}, scope...)...), 4, "invalid_flow")
	if err := os.Mkdir(filepath.Join(f.config, "skills"), 0700); err != nil {
		t.Fatal(err)
	}
	write(f.config, "skills/SKILL.md", "user skill")
	read("validate")
	if got := read("show"); got.Source != "user" || got.Name != "personal" {
		t.Fatalf("user flow: %+v", got)
	}
	sessionOK(t, os.Mkdir(filepath.Join(repo, "inspect"), 0700))
	write(repo, "inspect/SKILL.md", "fixture skill\n")
	write(repo, "watch", "#!/bin/sh\nexit 91\n")
	def := `{"phases":[{"name":"intake","statuses":["queued","running","failed","blocked","em_revisao"],"skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on"}},{"name":"done","watchers":[{"script":"./watch","interval":"5m"}]}],"done":"done"}`
	write(repo, "shipit.flow.json", def)
	if got := read("show"); got.Source != "user" || got.Repository == nil {
		t.Fatalf("unaccepted repo displaced user flow: %+v", got)
	}
	digest := read("validate").Repository.Digest
	accept := func(hash string) observedFlow {
		return successJSON[observedFlow](t, f, append(append([]string{"flow", "accept"}, scope...), "--digest", hash)...)
	}
	decline := f.command(t, append(append([]string{"--json", "flow", "accept"}, scope...), "--digest", digest)...)
	jsonError(t, runConfirmedCommand(t, decline, "no\n"), 4, "confirmation_declined")
	if current := read("show"); current.Source == "repository" {
		t.Fatal("declining consent changed repository trust")
	}
	if got := accept(digest); got.Source != "repository" || len(got.Paused) != 0 {
		t.Fatalf("accept: %+v", got)
	}
	card := successJSON[tracking.Task](t, f, append(append([]string{"task", "create"}, scope...), "--title", "Custom flow card")...)
	if card.Phase != "intake" || card.Status != tracking.StatusQueued {
		t.Fatalf("new card: %+v", card)
	}
	if got := read("show"); !slices.Equal(got.EffectiveStatuses["intake"], []string{"queued", "running", "failed", "blocked", "em_revisao"}) {
		t.Fatalf("effective intake statuses: %+v", got)
	}
	move := func(phase string) []string {
		return append(append([]string{"task", "move"}, scope...), "--task-id", string(card.ID), "--revision", "1", "--actor", "fixture", "--phase", phase, "--status", "em_revisao")
	}
	if refused := f.call(t, append([]string{"--json"}, move("done")...)...); refused.code == 0 {
		t.Fatalf("accepted custom status in wrong phase: %+v", refused)
	}
	moved := successJSON[tracking.CardReceipt](t, f, move("intake")...)
	if moved.Task.Status != "em_revisao" || moved.Audit.PreviousStatus != tracking.StatusQueued {
		t.Fatalf("custom move receipt: %+v", moved)
	}
	board := f.command(t)
	board.Dir = linked
	expect, send, resize, wait := runOverviewTTY(t, board)
	resize(29, 120)
	expect("Custom flow card")
	expect("em_revisao")
	expect("done 0")
	send("q")
	wait(0)
	if err := os.Remove(filepath.Join(repo, "watch")); err != nil {
		t.Fatal(err)
	}
	jsonError(t, f.call(t, append([]string{"--json", "flow", "validate"}, scope...)...), 4, "invalid_flow")
	if got := read("show"); !slices.Equal(got.Paused, []string{"done"}) {
		t.Fatalf("watcher change: %+v", got)
	}
	write(repo, "watch", "#!/bin/sh\nexit 92\n")
	write(repo, "inspect/SKILL.md", "changed skill\n")
	if got := read("show"); !slices.Equal(got.Paused, []string{"intake", "done"}) {
		t.Fatalf("skill change: %+v", got)
	}
	write(repo, "shipit.flow.json", def+"\n")
	if got := read("show"); got.Repository.Digest == digest {
		t.Fatalf("raw flow edit was ignored: %+v", got)
	}
	stale := append(append([]string{"--json", "flow", "accept"}, scope...), "--digest", digest)
	jsonError(t, f.call(t, stale...), 6, "conflict")
	human := f.call(t, "flow", "show", "--repo", linked)
	if human.code != 0 || !strings.Contains(human.out, "Paused phases: intake, done") || !strings.Contains(human.out, "SKILL.md") {
		t.Fatalf("human review: %+v", human)
	}
	entries := successJSON[tracking.Page[tracking.InboxEntry]](t, f, append([]string{"inbox", "list"}, scope...)...)
	count := 0
	for _, entry := range entries.Items {
		if strings.Contains(entry.Message, "Repository flow") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("flow inbox count %d: %+v", count, entries)
	}
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("stop: %+v", got)
	}
	stop = f.startDaemon(t, "daemon")
	if got := read("show"); !slices.Equal(got.Paused, []string{"intake", "done"}) {
		t.Fatalf("restart lost pause: %+v", got)
	}
	if got := accept(read("validate").Repository.Digest); len(got.Paused) != 0 {
		t.Fatalf("reaccept: %+v", got)
	}
	unresolved := successJSON[tracking.Page[tracking.InboxEntry]](t, f, append(append([]string{"inbox", "list"}, scope...), "--unresolved")...)
	for _, entry := range unresolved.Items {
		if strings.Contains(entry.Message, "Repository flow") {
			t.Fatalf("accepted flow left an unresolved notice: %+v", entry)
		}
	}
	withoutReview := strings.Replace(def, `,"em_revisao"`, "", 1)
	write(repo, "shipit.flow.json", withoutReview)
	refused := read("show")
	if !strings.Contains(refused.Problem, "em_revisao") || !strings.Contains(refused.Problem, string(card.ID)) {
		t.Fatalf("repository status removal lost its diagnostic: %+v", refused)
	}
	refuse := append(append([]string{"--json", "flow", "accept"}, scope...), "--digest", refused.Repository.Digest)
	jsonError(t, f.call(t, refuse...), 6, "conflict")
	repaired := successJSON[tracking.CardReceipt](t, f, append(append([]string{"task", "move"}, scope...),
		"--task-id", string(card.ID), "--revision", "2", "--actor", "fixture", "--phase", "intake", "--status", "queued")...)
	if repaired.Audit.PreviousStatus != "em_revisao" {
		t.Fatalf("repair lost previous position: %+v", repaired)
	}
	accept(refused.Repository.Digest)
	write(repo, "shipit.flow.json", def)
	accept(read("validate").Repository.Digest)
	report := append(append([]string{"task", "report"}, scope...), "--task-id", string(card.ID), "--revision", "3",
		"--actor", "fixture", "--status", "em_revisao", "--summary", "Manual review", "--to-phase", "done")
	if got := f.call(t, append([]string{"--json"}, report...)...); got.code == 0 {
		t.Fatalf("inherited report status accepted outside its declared phase: %+v", got)
	}
	reported := successJSON[tracking.CardReceipt](t, f, append(report, "--to-status", "queued")...)
	if reported.Audit.ReportedStatus != "em_revisao" || reported.Task.Phase != "done" || reported.Task.Status != tracking.StatusQueued {
		t.Fatalf("report did not preserve both statuses: %+v", reported)
	}
	write(repo, "shipit.flow.json", `{"phases":[{"name":"intake","unrecognized":true}],"done":"intake"}`)
	broken := f.call(t, append([]string{"flow", "show"}, scope...)...)
	if broken.code != 0 || !strings.Contains(broken.out, "unknown or mistyped field") || !strings.Contains(broken.out, "Paused phases: intake, done") {
		t.Fatalf("malformed changed flow: %+v", broken)
	}
	badDir := filepath.Join(f.root, "bad-flow-config")
	if err := os.Mkdir(badDir, 0700); err != nil {
		t.Fatal(err)
	}
	write(badDir, "config.json", `{"version":1,"flows":{"broken":{"phases":[],"done":"bad"}}}`)
	bad := f.call(t, append([]string{"--config-dir", badDir, "flow", "show"}, scope...)...)
	if bad.code != 1 || !strings.Contains(bad.errOut, "requires 1 to 32 phases") {
		t.Fatalf("named flow validation: %+v", bad)
	}
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("stop restarted daemon: %+v", got)
	}
}

func TestFlowCLIArguments(t *testing.T) {
	f := newCLIFixture(t)
	for _, args := range [][]string{{"flow"}, {"flow", "validate", "--help"}} {
		got := f.call(t, args...)
		if got.code != 0 || !strings.Contains(got.out, "show|validate|accept") {
			t.Fatalf("%v: %+v", args, got)
		}
	}
	for _, args := range [][]string{
		{"flow", "other"}, {"flow", "accept"}, {"flow", "accept", "--digest", "invalid"},
		{"flow", "show", "--repo", f.root, "--project-id", strings.Repeat("a", 64)},
	} {
		jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 2, "invalid_arguments")
	}
	jsonError(t, f.call(t, "--json", "--runtime-dir", "relative", "flow", "show"), 1, "unsafe_path")
	jsonError(t, f.call(t, "--json", "flow", "validate", "--project-id", "bad"), 4, "invalid_input")
	jsonError(t, f.call(t, "--json", "flow", "show", "--project-id", strings.Repeat("a", 64)), 3, "unavailable")
}

func TestCorrectionControlCommandsRequireTTY(t *testing.T) {
	f := newCLIFixture(t)
	f.startDaemon(t, "daemon")
	owner := successJSON[tracking.Project](t, f, "project", "create", "--project-id", strings.Repeat("a", 64), "--name", "Fixture").ID
	for _, action := range [][]string{
		{"flow", "accept", "--digest", strings.Repeat("a", 64)},
		{"project", "execution", "enable", "--revision", "0", "--actor", "fixture"},
		{"project", "execution", "pause", "--revision", "0", "--actor", "fixture"},
		{"flow", "autopilot", "on", "--phase", "backlog"},
		{"flow", "run", "--phase", "backlog", "--input", "{}"},
	} {
		args := append([]string{"--json"}, action...)
		args = append(args, "--project-id", string(owner))
		got := runCommand(t, f.command(t, args...))
		if !strings.Contains(got.out+got.errOut, "interactive terminal") {
			t.Errorf("%v: %+v", action, got)
		}
	}
}

func TestCorrectionPhaseHelperWithoutDescriptors(t *testing.T) {
	f := newCLIFixture(t)
	got := f.call(t, "__phase-script", "/missing")
	if got.code != 2 || strings.Contains(got.errOut, "runtime:") {
		t.Fatalf("helper adopted ambient descriptors: %+v", got)
	}
	ordinary, err := os.CreateTemp(f.root, "ordinary")
	sessionOK(t, err)
	defer ordinary.Close()
	cmd := f.command(t, "__phase-script", "/bin/true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.ExtraFiles = []*os.File{ordinary, ordinary, ordinary}
	if got := runCommand(t, cmd); got.code != 2 || strings.Contains(got.errOut, "runtime:") {
		t.Fatalf("helper adopted regular descriptors: %+v", got)
	}
	reader, writer, err := os.Pipe()
	sessionOK(t, err)
	defer reader.Close()
	defer writer.Close()
	cmd = f.command(t, "__phase-script", "relative")
	cmd.ExtraFiles = []*os.File{reader, ordinary, writer}
	if got := runCommand(t, cmd); got.code != 2 {
		t.Fatalf("helper accepted invalid path or group: %+v", got)
	}
}
