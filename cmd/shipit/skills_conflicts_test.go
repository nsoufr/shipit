package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/skills"
)

func TestSkillsSyncConflictChoicesCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	f.checkout = repo
	args := syncSkillArgs(t, f)
	successJSON[skillsSyncResult](t, f, args...)
	codexRoot := filepath.Join(repo, ".agents", "skills")
	edit := filepath.Join(codexRoot, "shipit-qa", "SKILL.md")
	writeOnboardingFile(t, edit, "My QA")

	for _, extra := range [][]string{{"--replace-conflicts", "--keep-conflicts"}, {"--keep-conflicts", "--keep-conflicts"}} {
		jsonError(t, f.call(t, append(append([]string{"--json"}, args...), extra...)...), 2, "invalid_arguments")
	}
	// Without a terminal or a flag, conflicts stay partial and the hint
	// names the flags.
	got := f.call(t, append([]string{"--json"}, args...)...)
	jsonError(t, got, 1, "skills_sync")
	if !strings.Contains(got.errOut, "--replace-conflicts") || !strings.Contains(got.errOut, "--keep-conflicts") {
		t.Fatalf("hint: %s", got.errOut)
	}
	if human := f.call(t, args...); human.code != 1 || !strings.Contains(human.errOut, "(unmanaged skill with the same name)") {
		t.Fatalf("non-terminal sync: %#v", human)
	}

	kept := successJSON[skillsSyncResult](t, f, append(args, "--keep-conflicts")...)
	qa := byTargetSkill(kept, skills.Codex, "shipit-qa")
	if kept.Status != "complete" || qa.Status != skills.Kept || qa.KeptPath != filepath.Dir(edit) || qa.Reason != skills.ReasonUnmanaged {
		t.Fatalf("kept: %+v", kept)
	}
	// The kept choice is remembered and the overview still sends the
	// bundled text inline.
	again := f.call(t, args...)
	if again.code != 0 || !strings.Contains(again.out, fmt.Sprintf("  shipit-qa kept at %q (unmanaged skill with the same name)\n", filepath.Dir(edit))) {
		t.Fatalf("remembered keep: %#v", again)
	}
	if testDefaultSkillCurrent(t, repo, skills.Codex, "shipit-qa") {
		t.Fatal("a kept skill counted as the bundled version")
	}

	writeOnboardingFile(t, edit, "My QA, revised")
	replaced := successJSON[skillsSyncResult](t, f, append(args, "--replace-conflicts")...)
	qa = byTargetSkill(replaced, skills.Codex, "shipit-qa")
	if replaced.Status != "complete" || qa.Status != skills.Replaced || len(qa.Replaced) != 1 ||
		filepath.Dir(qa.Replaced[0].BackupPath) != filepath.Join(f.data, "skill-backups") {
		t.Fatalf("replaced: %+v", replaced)
	}
	if contents, err := os.ReadFile(filepath.Join(qa.Replaced[0].BackupPath, "SKILL.md")); err != nil || string(contents) != "My QA, revised" {
		t.Fatalf("backup: %q %v", contents, err)
	}
	if !testDefaultSkillCurrent(t, repo, skills.Codex, "shipit-qa") {
		t.Fatal("replacement is not the bundled version")
	}
	// The human result names the replaced entry and its backup.
	writeOnboardingFile(t, edit, "My QA, third")
	human := f.call(t, append(args, "--replace-conflicts", "--target", "codex")...)
	if human.code != 0 || !strings.Contains(human.out, "  shipit-qa replaced\n    "+fmt.Sprintf("%q", filepath.Dir(edit))+" (unmanaged skill with the same name) backed up to ") {
		t.Fatalf("human replace: %#v", human)
	}
}

func TestSkillsSyncConflictPromptCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	f.checkout = repo
	args := syncSkillArgs(t, f)
	successJSON[skillsSyncResult](t, f, args...)
	codexRoot, claudeRoot := filepath.Join(repo, ".agents", "skills"), filepath.Join(repo, ".claude", "skills")
	qa := filepath.Join(codexRoot, "shipit-qa", "SKILL.md")
	data, err := os.ReadFile(qa)
	sessionOK(t, err)
	writeOnboardingFile(t, qa, "My note.\n"+string(data))
	writeOnboardingFile(t, filepath.Join(codexRoot, "shipit-shape", "SKILL.md"), "My shaping")
	sessionOK(t, os.Remove(filepath.Join(codexRoot, "shipit-tad", "SKILL.md")))
	writeOnboardingFile(t, filepath.Join(claudeRoot, "shipit-qa", "SKILL.md"), "My Claude QA")
	writeOnboardingFile(t, filepath.Join(claudeRoot, "shipit-tad", "SKILL.md"), "My Claude TAD")

	expect, send, _, wait := runOverviewTTY(t, f.command(t, args...))
	expect("codex skill shipit-qa conflicts with an edited managed skill.")
	expect(fmt.Sprintf("Project destination %q", qa))
	expect(fmt.Sprintf("Existing %q", filepath.Dir(qa)))
	expect("r = replace, k = keep, ra = replace all, ka = keep all [k]: ")
	send("\r")
	expect("codex skill shipit-shape conflicts with an unmanaged skill with the same name.")
	send("r\r")
	expect("codex skill shipit-tad conflicts with an unrecognized directory.")
	send("maybe\r")
	expect("Answer r, k, ra or ka.")
	send("ka\r")
	wait(0)
	result := successJSON[skillsSyncResult](t, f, args...)
	for _, want := range []struct {
		target skills.Target
		name   string
		status skills.Status
	}{
		{skills.Codex, "shipit-qa", skills.Kept}, {skills.Codex, "shipit-shape", skills.Unchanged},
		{skills.Codex, "shipit-tad", skills.Kept}, {skills.Claude, "shipit-qa", skills.Kept}, {skills.Claude, "shipit-tad", skills.Kept},
	} {
		if got := byTargetSkill(result, want.target, want.name); got.Status != want.status {
			t.Fatalf("%s %s after prompt: %+v", want.target, want.name, got)
		}
	}
	if contents, err := os.ReadFile(filepath.Join(claudeRoot, "shipit-qa", "SKILL.md")); err != nil || string(contents) != "My Claude QA" {
		t.Fatalf("kept Claude skill: %q %v", contents, err)
	}

	// An edit asks again; replace all answers the rest, and a remembered
	// keep is not asked about.
	writeOnboardingFile(t, qa, "My note, revised.\n"+string(data))
	writeOnboardingFile(t, filepath.Join(claudeRoot, "shipit-qa", "SKILL.md"), "My Claude QA, revised")
	expect, send, _, wait = runOverviewTTY(t, f.command(t, args...))
	expect("codex skill shipit-qa conflicts with an edited managed skill.")
	send("ra\r")
	wait(0)
	result = successJSON[skillsSyncResult](t, f, args...)
	if got := byTargetSkill(result, skills.Claude, "shipit-qa"); got.Status != skills.Unchanged {
		t.Fatalf("replace all: %+v", got)
	}
	if got := byTargetSkill(result, skills.Claude, "shipit-tad"); got.Status != skills.Kept {
		t.Fatalf("remembered keep asked again: %+v", got)
	}

	// An interrupt while asking leaves the conflict reported.
	writeOnboardingFile(t, qa, "Mine again")
	cmd := f.command(t, args...)
	expect, _, _, wait = runOverviewTTY(t, cmd)
	expect("[k]: ")
	sessionOK(t, cmd.Process.Signal(syscall.SIGINT))
	wait(1)
	if contents, err := os.ReadFile(qa); err != nil || string(contents) != "Mine again" {
		t.Fatalf("interrupted prompt changed the skill: %q %v", contents, err)
	}
}

func TestConflictPromptAnswers(t *testing.T) {
	conflict := skills.SkillConflict{Target: skills.Claude, Skill: "shipit-qa", Destination: "/d/shipit-qa/SKILL.md", Path: "/l/shipit-qa.md", Reason: skills.ReasonDuplicate}
	var out bytes.Buffer
	prompt := &conflictPrompt{in: strings.NewReader("k\nreplace\nkeep all\n"), out: &out}
	for _, want := range []skills.Decision{skills.Keep, skills.Replace, skills.Keep, skills.Keep} {
		if got := prompt.ask(t.Context(), conflict); got != want {
			t.Fatalf("answer %v, want %v", got, want)
		}
	}
	if !strings.Contains(out.String(), "claude skill shipit-qa conflicts with a legacy or duplicate skill with the same name.\n") {
		t.Fatalf("prompt: %q", out.String())
	}
	// Without input, nothing is decided.
	prompt = &conflictPrompt{in: strings.NewReader(""), out: io.Discard}
	if got := prompt.ask(t.Context(), conflict); got != skills.Undecided {
		t.Fatalf("end of input: %v", got)
	}
	reader, writer := io.Pipe()
	defer writer.Close()
	prompt = &conflictPrompt{in: bufio.NewReader(reader), out: io.Discard}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if got := prompt.ask(canceled, conflict); got != skills.Undecided {
		t.Fatalf("canceled: %v", got)
	}
}

func byTargetSkill(result skillsSyncResult, target skills.Target, name string) skills.SkillResult {
	for _, candidate := range result.Skills {
		if candidate.Target == target {
			for _, skill := range candidate.Skills {
				if skill.Name == name {
					return skill
				}
			}
		}
	}
	return skills.SkillResult{}
}
