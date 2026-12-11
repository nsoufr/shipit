package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/skills"
)

// syncSkillArgs supplies only isolated synthetic harness executables.
func syncSkillArgs(t *testing.T, f cliFixture) []string {
	t.Helper()
	args := []string{"skills", "sync"}
	for name, script := range map[string]string{"codex": onboardingCodex, "claude": onboardingClaude} {
		exe := filepath.Join(f.root, "bin-"+name)
		writeOnboardingFile(t, exe, script)
		sessionOK(t, os.Chmod(exe, 0700))
		args = append(args, "--"+name+"-executable", exe)
	}
	return args
}

func projectReceiptForTest(data []byte) []byte {
	return fmt.Appendf(append([]byte(nil), data...), "<!-- shipit-project-skill/v1 %x -->\n", sha256.Sum256(data))
}

func testDefaultSkillCurrent(t *testing.T, repo string, target skills.Target, name string) bool {
	t.Helper()
	doc, err := (skills.Source{}).Skill(name, name+"/SKILL.md")
	sessionOK(t, err)
	return doc.Current(repo, target)
}

func TestSkillsSyncCLI(t *testing.T) {
	f := newCLIFixture(t)
	for _, args := range [][]string{{"skills"}, {"skills", "--help"}} {
		if got := f.call(t, args...); got.code != 0 || !strings.Contains(got.out, "sync    Install or update") {
			t.Fatalf("%v help: %#v", args, got)
		}
	}
	if got := f.call(t, "skills", "sync", "--help"); got.code != 0 || !strings.Contains(got.out, "[--target codex|claude ...]") {
		t.Fatalf("sync help: %#v", got)
	}
	if got := f.call(t, "--help"); !strings.Contains(got.out, "skills       Sync the project's flow skills") {
		t.Fatalf("root help: %#v", got)
	}
	for _, args := range [][]string{{"skills", "status"}, {"skills", "--help", "sync"}, {"skills", "sync", "extra"},
		{"skills", "sync", "--skill-backup-dir="}, {"skills", "sync", "--codex-skills-dir", "/a", "--codex-skills-dir", "/b"}} {
		jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 2, "invalid_arguments")
	}

	repo, _ := prepareOnboardingRepo(t, f)
	f.checkout = repo
	args := syncSkillArgs(t, f)
	jsonError(t, f.call(t, append([]string{"--json"}, append(args, "--target", "other")...)...), 2, "skills_options")
	codexRoot := filepath.Join(repo, ".agents", "skills")

	first := successJSON[skillsSyncResult](t, f, args...)
	if first.Status != "complete" || len(first.Skills) != 2 || first.Skills[0].Target != skills.Codex || first.Skills[1].Target != skills.Claude {
		t.Fatalf("first sync: %+v", first)
	}
	for _, target := range first.Skills {
		if target.Status != skills.Complete || len(target.Skills) != 6 {
			t.Fatalf("first sync target: %+v", target)
		}
		for _, skill := range target.Skills {
			if skill.Status != skills.Installed || !testDefaultSkillCurrent(t, repo, target.Target, skill.Name) {
				t.Fatalf("first sync skill: %+v", skill)
			}
		}
	}
	// Standalone sync registers nothing and creates no Shipit configuration or data.
	for _, path := range []string{f.config, f.data, f.run} {
		assertOnboardingAbsent(t, path)
	}

	// Rerunning changes nothing and says so.
	again := f.call(t, args...)
	if again.code != 0 || again.errOut != "" || !strings.HasPrefix(again.out, "Skills sync complete\ncodex skills complete (0.174.0, bundle version ") ||
		!strings.Contains(again.out, "\n  shipit-qa unchanged\n") || strings.Contains(again.out, "installed") {
		t.Fatalf("second sync: %#v", again)
	}

	// A local edit is preserved and reported; the other target completes.
	edit := filepath.Join(codexRoot, "shipit-qa", "SKILL.md")
	writeOnboardingFile(t, edit, "Preserve my personal changes")
	got := f.call(t, append([]string{"--json"}, args...)...)
	jsonError(t, got, 1, "skills_sync")
	var partial struct{ Sync skillsSyncResult }
	sessionOK(t, json.Unmarshal([]byte(got.errOut), &partial))
	if partial.Sync.Status != "partial" || partial.Sync.Skills[0].Status != skills.Incomplete || partial.Sync.Skills[1].Status != skills.Complete {
		t.Fatalf("partial sync: %+v", partial.Sync)
	}
	human := f.call(t, args...)
	if human.code != 1 || human.out != "" || !strings.HasPrefix(human.errOut, "Skills sync partial\n") ||
		!strings.Contains(human.errOut, fmt.Sprintf("shipit-qa conflict at %q", edit)) ||
		!strings.HasSuffix(human.errOut, "shipit: "+skillsSyncProblem.Message+"\n") {
		t.Fatalf("human partial sync: %#v", human)
	}
	if contents, err := os.ReadFile(edit); err != nil || string(contents) != "Preserve my personal changes" {
		t.Fatalf("sync changed an edited skill: %q, %v", contents, err)
	}
	if only := successJSON[skillsSyncResult](t, f, append(args, "--target", "claude")...); only.Status != "complete" || len(only.Skills) != 1 {
		t.Fatalf("single target sync: %+v", only)
	}

	// An intact previous copy is updated, with its prior bytes backed up.
	sessionOK(t, os.RemoveAll(filepath.Dir(edit)))
	shape := filepath.Join(codexRoot, "shipit-tad", "SKILL.md")
	older := projectReceiptForTest([]byte("---\nname: shipit-tad\ndescription: Older guide\n---\nReview prior evidence.\n"))
	writeOnboardingFile(t, shape, string(older))
	if testDefaultSkillCurrent(t, repo, skills.Codex, "shipit-tad") {
		t.Fatal("an older receipt counted as current")
	}
	updated := successJSON[skillsSyncResult](t, f, append(args, "--target", "codex")...)
	var statuses []string
	for _, skill := range updated.Skills[0].Skills {
		statuses = append(statuses, skill.Name+" "+string(skill.Status))
		if skill.Name == "shipit-tad" && filepath.Dir(skill.BackupPath) != filepath.Join(f.data, "skill-backups") {
			t.Fatalf("backup outside Shipit data: %+v", skill)
		}
	}
	if strings.Join(statuses, ",") != "shipit-delegate unchanged,shipit-investigate unchanged,shipit-qa installed,shipit-shape unchanged,shipit-ship unchanged,shipit-tad updated" {
		t.Fatalf("update sync: %v", statuses)
	}

	// The default backup directory needs a resolvable data directory.
	if _, err := skillsCommand(t.Context(), globalOptions{dataDir: "bad\x00dir"}, []string{"sync"}); !errors.Is(err, config.ErrPath) {
		t.Fatalf("unresolvable data directory: %v", err)
	}
}
