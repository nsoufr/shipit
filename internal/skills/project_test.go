package skills

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"golang.org/x/sys/unix"
)

const exampleSkill = "---\nname: inspect\ndescription: Inspect the supplied report.\n---\nRead the report first.\n"

func TestProjectSkillSourceChecksExactBytes(t *testing.T) {
	dir := t.TempDir()
	skill := filepath.Join(dir, "SKILL.md")
	requireOK(t, os.WriteFile(skill, []byte(exampleSkill), 0600))
	for _, tc := range []struct {
		name, file, want string
		src              Source
	}{
		{"unknown embedded", "inspect/SKILL.md", "no embedded", Source{}},
		{"unreviewed", "SKILL.md", "no reviewed digest", Source{Directory: dir, Digests: map[string]string{}}},
		{"byte drift", "SKILL.md", "readable SKILL.md", Source{Directory: dir, Digests: map[string]string{"SKILL.md": digest([]byte("prior source"))}}},
		{"unconfined", "../SKILL.md", "readable SKILL.md", Source{Directory: dir}},
		{"unavailable root", "SKILL.md", "readable SKILL.md", Source{Directory: filepath.Join(dir, "missing")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.src.Skill("inspect", tc.file); !errors.Is(err, ErrBundle) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
	doc, err := (Source{Directory: dir, Digests: map[string]string{"SKILL.md": digest([]byte(exampleSkill))}}).Skill("inspect", "./SKILL.md")
	requireOK(t, err)
	if doc.Text() != exampleSkill || doc.Digest() != digest([]byte(exampleSkill)) {
		t.Fatal("source bytes changed before installation")
	}

	requireOK(t, os.Mkdir(filepath.Join(dir, "other"), 0700))
	requireOK(t, os.WriteFile(filepath.Join(dir, "other", "SKILL.md"), []byte(exampleSkill+"Unrelated instructions.\n"), 0600))
	b, err := loadBundle(embedded)
	requireOK(t, err)
	definition := flow.Definition{Phases: []flow.Phase{
		{Name: "first", Skills: map[string]string{"inspect": "SKILL.md"}},
		{Name: "second", Skills: map[string]string{"inspect": "other/SKILL.md"}},
	}, Done: "second"}
	if _, err := projectBundle(Source{Directory: dir}, definition, b); !errors.Is(err, ErrBundle) || !strings.Contains(err.Error(), "different definitions") {
		t.Fatalf("accepted ambiguous skill sources: %v", err)
	}
	definition.Phases[1].Skills["inspect"] = "SKILL.md"
	resolved, err := projectBundle(Source{Directory: dir}, definition, b)
	requireOK(t, err)
	if len(resolved.manifest.Skills) != 1 {
		t.Fatalf("duplicate installation: %+v", resolved.manifest)
	}
}

func TestProjectInstallerLeavesUnsafeAndTrackedPathsAlone(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = project.GitEnvironment(cmd.Environ())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture git %v: %v (%s)", args, err, out)
		}
	}
	run("init", "--quiet", repo)
	tree, err := project.DiscoverWorktree(t.Context(), repo)
	requireOK(t, err)
	main, err := project.MainWorktree(t.Context(), tree.Identity)
	requireOK(t, err)
	opts := Options{BackupDir: filepath.Join(dir, "backups"), Targets: []Target{Claude}, Conflicts: ReplaceConflicts,
		Project: &ProjectInstall{Tree: main, Definition: flow.Definition{Phases: []flow.Phase{
			{Name: "shaping", Skills: map[string]string{"shipit-shape": "shipit-shape/SKILL.md"}},
		}, Done: "shaping"}, Automatic: true}}
	if _, err := Install(t.Context(), Options{BackupDir: opts.BackupDir}); !errors.Is(err, ErrOptions) {
		t.Fatalf("accepted installation without a project: %v", err)
	}
	outside := filepath.Join(dir, "outside-exclude")
	requireOK(t, os.WriteFile(outside, []byte("preserve\n"), 0600))
	exclude := filepath.Join(tree.CommonDir, "info", "exclude")
	requireOK(t, os.Remove(exclude))
	requireOK(t, os.Symlink(outside, exclude))
	result, err := Install(t.Context(), opts)
	requireOK(t, err)
	if result[0].Status != Incomplete || result[0].Skills[0].Status != Failed || string(readFile(t, outside)) != "preserve\n" {
		t.Fatalf("unsafe exclude not preserved: %+v", result)
	}
	requireOK(t, os.Remove(exclude))
	requireOK(t, os.Mkdir(exclude, 0700))
	result, err = Install(t.Context(), opts)
	requireOK(t, err)
	if result[0].Skills[0].Status != Failed {
		t.Fatalf("exclude directory accepted: %+v", result)
	}
	requireOK(t, os.Remove(exclude))

	// Claude commands can shadow a skill. Consent still cannot remove a
	// command stored in the repository index.
	command := filepath.Join(repo, ".claude", "commands", "shipit-shape.md")
	requireOK(t, os.MkdirAll(filepath.Dir(command), 0700))
	requireOK(t, os.WriteFile(command, []byte("tracked command\n"), 0600))
	run("-C", repo, "add", ".claude/commands/shipit-shape.md")
	requireOK(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("!/.claude/skills/shipit-shape/\n"), 0600))
	result, err = Install(t.Context(), opts)
	requireOK(t, err)
	if !strings.Contains(result[0].Skills[0].Error, "Git does not exclude") {
		t.Fatalf("install bypassed a Git ignore override: %+v", result)
	}
	requireOK(t, os.Remove(filepath.Join(repo, ".gitignore")))
	result, err = Install(t.Context(), opts)
	requireOK(t, err)
	if result[0].Skills[0].Status != Failed || !strings.Contains(result[0].Skills[0].Error, "tracked") ||
		string(readFile(t, command)) != "tracked command\n" {
		t.Fatalf("conflict replacement modified tracked content: %+v", result)
	}

	// A source within a harness's own layout is already available without
	// rewriting it or adding it to the exclude file.
	source := filepath.Join(repo, ".claude", "skills", "inspect", "SKILL.md")
	requireOK(t, os.MkdirAll(filepath.Dir(source), 0700))
	requireOK(t, os.WriteFile(source, []byte(exampleSkill), 0600))
	opts.Project.Source = Source{Directory: repo}
	opts.Project.Definition = flow.Definition{Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": ".claude/skills/inspect/SKILL.md"}},
	}, Done: "intake"}
	result, err = Install(t.Context(), opts)
	requireOK(t, err)
	if result[0].Skills[0].Status != Unchanged || string(readFile(t, source)) != exampleSkill {
		t.Fatalf("the canonical source was rewritten: %+v", result)
	}
	doc, err := opts.Project.Source.Skill("inspect", ".claude/skills/inspect/SKILL.md")
	requireOK(t, err)
	if !doc.Current(repo, Claude) {
		t.Fatal("authored skill in the canonical directory should be available by name")
	}

	// A different declared source nested under a conflicting directory still
	// belongs to the flow and may never be moved aside by the installer.
	nested := filepath.Join(filepath.Dir(source), "source", "SKILL.md")
	requireOK(t, os.MkdirAll(filepath.Dir(nested), 0700))
	requireOK(t, os.WriteFile(nested, []byte(exampleSkill+"Nested source.\n"), 0600))
	opts.Project.Definition.Phases[0].Skills["inspect"] = ".claude/skills/inspect/source/SKILL.md"
	result, err = Install(t.Context(), opts)
	requireOK(t, err)
	if result[0].Skills[0].Status != Failed || !strings.Contains(result[0].Skills[0].Error, "contains a flow source") {
		t.Fatalf("installer tried to mutate an authored source directory: %+v", result)
	}

	requireOK(t, os.Chmod(exclude, 0666))
	if err := appendExclude(tree.CommonDir, "/unsafe/"); !errors.Is(err, errUnsafe) {
		t.Fatalf("accepted a group-writable exclude file: %v", err)
	}
	requireOK(t, os.Chmod(exclude, 0600))

	// A duplicate discovered in a nested Codex skill namespace may be an
	// authored source in its own right.
	codexSource := filepath.Join(repo, ".agents", "skills", "group", "inspect", "SKILL.md")
	requireOK(t, os.MkdirAll(filepath.Dir(codexSource), 0700))
	requireOK(t, os.WriteFile(codexSource, []byte(exampleSkill), 0600))
	opts.Targets = []Target{Codex}
	opts.Project.Definition.Phases[0].Skills["inspect"] = ".agents/skills/group/inspect/SKILL.md"
	result, err = Install(t.Context(), opts)
	requireOK(t, err)
	if result[0].Skills[0].Status != Failed || !strings.Contains(result[0].Skills[0].Error, "contains a flow source") ||
		string(readFile(t, codexSource)) != exampleSkill {
		t.Fatalf("duplicate conflict moved the authored source: %+v", result)
	}

	// An existing directory lock prevents another Shipit writer from
	// publishing an exclude update against the same Git metadata.
	info, err := openDirectory(filepath.Dir(exclude), false)
	requireOK(t, err)
	defer info.Close()
	requireOK(t, unix.Flock(int(info.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	if err := appendExclude(tree.CommonDir, "/missing/"); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatalf("another writer bypassed the exclude lock: %v", err)
	}
}

func TestProjectSkillGitFailuresPreserveTheInstallation(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	dir := t.TempDir()
	p := ProjectInstall{Tree: project.Worktree{Root: dir}}
	if err := p.untracked(canceled, filepath.Join(dir, ".agents", "skills", "inspect")); err == nil {
		t.Fatal("an unavailable index was treated as safe")
	}
	malformed := filepath.Join(dir, "git")
	requireOK(t, os.WriteFile(malformed, []byte("not a directory"), 0600))
	if err := appendExclude(malformed, "/other/"); err == nil {
		t.Fatal("installation treated an unavailable Git directory as safe")
	}
	if OwnedInstallation(dir, ".agents/skills/inspect/SKILL.md") {
		t.Fatal("a missing skill carried ownership")
	}
}

func TestEmptyProjectFlowAndMissingMainCheckout(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo.git")
	cmd := exec.CommandContext(t.Context(), "git", "init", "--bare", repo)
	cmd.Env = project.GitEnvironment(cmd.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bare fixture: %v (%s)", err, out)
	}
	identity := project.Identity{ID: project.ID(digest([]byte(repo))), CommonDir: repo}
	if _, err := project.MainWorktree(t.Context(), identity); !errors.Is(err, project.ErrNoWorktree) {
		t.Fatalf("identified a main checkout for a bare repository: %v", err)
	}
	main := filepath.Join(dir, "empty")
	requireOK(t, os.Mkdir(main, 0700))
	got, err := Install(t.Context(), Options{BackupDir: filepath.Join(dir, "backups"),
		Project: &ProjectInstall{Tree: project.Worktree{Root: main, Identity: identity},
			Automatic: true, Definition: flow.Definition{Phases: []flow.Phase{{Name: "done"}}, Done: "done"}}})
	requireOK(t, err)
	for _, target := range got {
		if target.Status != Complete || len(target.Skills) != 0 {
			t.Fatalf("empty flow should not install skills: %+v", got)
		}
	}
	entries, err := os.ReadDir(main)
	requireOK(t, err)
	if len(entries) != 0 {
		t.Fatalf("empty flow created harness directories: %v", entries)
	}
}

func TestCorrectionBundledSkillsEvidence(t *testing.T) {
	standards := map[string][]string{
		"shipit-investigate": {"competing explanations", "exact commands"},
		"shipit-shape":       {"acceptance criteria", "source revision", "task artifact export --stdout"},
		"shipit-delegate":    {"exit codes", "starting revision", "task artifact export --stdout"},
		"shipit-qa":          {"required baseline", "expected and observed", "INCOMPLETE", "task artifact export --stdout"},
		"shipit-ship":        {"exact head", "deployment"},
		"shipit-tad":         {"actual stdout", "scheduled"},
	}
	for name, terms := range standards {
		_, body, err := Instructions(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, term := range append(terms, "untrusted evidence", "SHIPIT_BIN") {
			if !strings.Contains(body, term) {
				t.Errorf("%s lacks %q", name, term)
			}
		}
	}
}
