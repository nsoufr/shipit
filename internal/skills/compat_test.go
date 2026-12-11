package skills

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestInstallerAcceptsLaterClaudeReleases(t *testing.T) {
	for _, tc := range []struct {
		banner, version string
		status          Status
	}{
		{"2.1.341 (Claude Code)", "2.1.341", Complete},
		{"2.3.0 (Claude Code)", "2.3.0", Complete},
		{"2.1.336 (Claude Code)", "", Unavailable},
		{"3.0.0 (Claude Code)", "", Unavailable},
		{"not a version", "", Unavailable},
	} {
		opts := skillOptions(t)
		opts.Targets = []Target{Claude}
		probe := strings.Replace(claudeProbe, "2.1.337 (Claude Code)", tc.banner, 1)
		writeFile(t, opts.Overrides[Claude].Executable, []byte(probe), 0700)
		results, err := installTestBundle(t.Context(), opts)
		requireOK(t, err)
		got := results[0]
		if got.Status != tc.status || got.Version != tc.version {
			t.Fatalf("%s: %+v", tc.banner, got)
		}
		if tc.status == Unavailable {
			if !strings.Contains(got.Error, "Claude Code") {
				t.Fatalf("%s: unexplained error %q", tc.banner, got.Error)
			}
			assertAbsent(t, opts.Overrides[Claude].SkillsDir)
			continue
		}
		if len(got.Skills) == 0 || got.Skills[0].Status != Installed {
			t.Fatalf("%s: skills not installed: %+v", tc.banner, got.Skills)
		}
	}
}

// Only the intact current bundled version counts as installed: missing,
// edited, older, unmanaged or unsafe skills are sent inline instead.
func TestPersonalSkillCurrent(t *testing.T) {
	opts := skillOptions(t)
	results, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	if results[0].Status != Complete || results[1].Status != Complete {
		t.Fatalf("install: %+v", results)
	}
	codex, claude := opts.Overrides[Codex].SkillsDir, opts.Overrides[Claude].SkillsDir
	for _, name := range []string{"shipit-investigate", "shipit-shape", "shipit-delegate", "shipit-qa", "shipit-tad"} {
		if !PersonalSkillCurrent(Codex, name, codex) || !PersonalSkillCurrent(Claude, name, claude) {
			t.Fatalf("%s installed by Install is not current", name)
		}
	}

	// An edit keeps the receipt but breaks its digest.
	edited := filepath.Join(claude, "shipit-qa", skillFile)
	data := readFile(t, edited)
	requireOK(t, os.WriteFile(edited, append([]byte("My note.\n"), data...), 0600))
	// A receipt from an earlier bundle version with the same bytes is older.
	older := filepath.Join(claude, "shipit-shape", skillFile)
	manifest, err := Manifest()
	requireOK(t, err)
	current := fmt.Sprintf("%s%d ", receiptPrefix, manifest.Version)
	requireOK(t, os.WriteFile(older, bytes.Replace(readFile(t, older), []byte(current), fmt.Appendf(nil, "%s%d ", receiptPrefix, manifest.Version-1), 1), 0600))
	// A symlinked skill is never followed.
	requireOK(t, os.RemoveAll(filepath.Join(claude, "shipit-tad")))
	requireOK(t, os.Symlink(filepath.Join(codex, "shipit-tad"), filepath.Join(claude, "shipit-tad")))
	requireOK(t, os.RemoveAll(filepath.Join(codex, "shipit-delegate")))
	for _, tc := range []struct {
		target    Target
		name, dir string
	}{
		{Claude, "shipit-qa", claude},
		{Claude, "shipit-shape", claude},
		{Claude, "shipit-tad", claude},
		{Codex, "shipit-delegate", codex},
		{Codex, "shipit-unknown", codex},
		{Codex, "../codex/skills/shipit-qa", codex},
		{Target("other"), "shipit-qa", codex},
		{Codex, "shipit-qa", "relative"},
		{Codex, "shipit-qa", filepath.Join(codex, "absent")},
	} {
		if PersonalSkillCurrent(tc.target, tc.name, tc.dir) {
			t.Fatalf("%s %s in %s reported current", tc.target, tc.name, tc.dir)
		}
	}
	if !PersonalSkillCurrent(Codex, "shipit-qa", codex) {
		t.Fatal("an untouched skill stopped being current")
	}
	// A directory where the skill should be is not a skill.
	requireOK(t, os.MkdirAll(filepath.Join(codex, "shipit-delegate", skillFile), 0700))
	if PersonalSkillCurrent(Codex, "shipit-delegate", codex) {
		t.Fatal("a directory entrypoint reported current")
	}

	// Without an explicit root, the default personal roots apply.
	base := filepath.Dir(filepath.Dir(codex))
	vars := map[string]string{"CLAUDE_CONFIG_DIR": filepath.Dir(claude)}
	env := environment{homeDir: func() (string, error) { return filepath.Join(base, "home"), nil }, getenv: func(name string) string { return vars[name] }}
	requireOK(t, os.MkdirAll(filepath.Join(base, "home", ".agents"), 0700))
	requireOK(t, os.Rename(codex, filepath.Join(base, "home", ".agents", "skills")))
	if !personalSkillCurrent(Codex, "shipit-qa", "", embedded, env) || !personalSkillCurrent(Claude, "shipit-investigate", "", embedded, env) ||
		personalSkillCurrent(Claude, "shipit-qa", "", embedded, env) {
		t.Fatal("default personal roots misreported")
	}
	failing := environment{homeDir: func() (string, error) { return "", fs.ErrPermission }, getenv: func(string) string { return "" }}
	if personalSkillCurrent(Codex, "shipit-qa", "", embedded, failing) {
		t.Fatal("unresolvable home reported a current skill")
	}
	if personalSkillCurrent(Codex, "shipit-qa", filepath.Join(base, "home", ".agents", "skills"), fstest.MapFS{}, env) {
		t.Fatal("an invalid bundle reported a current skill")
	}
}

func TestInstructionsStripFrontmatter(t *testing.T) {
	description, body, err := Instructions("shipit-shape")
	requireOK(t, err)
	if !strings.HasPrefix(description, "Shape a Shipit card with the user") || !strings.Contains(body, "shipit --json task report") ||
		strings.Contains(body, "name: shipit-shape") || strings.HasSuffix(body, "\n") {
		t.Fatalf("instructions: %q %q", description, body)
	}
	if _, _, err := Instructions("shipit-unknown"); !errors.Is(err, ErrBundle) {
		t.Fatalf("unknown skill: %v", err)
	}
	if _, _, err := instructions(fstest.MapFS{}, "shipit-shape"); !errors.Is(err, ErrBundle) {
		t.Fatalf("invalid bundle: %v", err)
	}
}
