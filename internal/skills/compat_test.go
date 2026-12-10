package skills

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		results, err := Install(t.Context(), opts)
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

func TestPersonalSkillInstalled(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	requireOK(t, err)
	home := filepath.Join(base, "home")
	config := filepath.Join(base, "claude config")
	vars := map[string]string{}
	env := environment{homeDir: func() (string, error) { return home, nil }, getenv: func(name string) string { return vars[name] }}

	writeFile(t, filepath.Join(home, ".agents", "skills", "shipit-shape", skillFile), []byte("codex"), 0600)
	writeFile(t, filepath.Join(home, ".claude", "skills", "shipit-qa", skillFile), []byte("claude"), 0600)
	writeFile(t, filepath.Join(config, "skills", "shipit-shape", skillFile), []byte("configured claude"), 0600)
	requireOK(t, os.MkdirAll(filepath.Join(home, ".agents", "skills", "shipit-qa", skillFile), 0700))

	for _, tc := range []struct {
		target Target
		name   string
		config string
		want   bool
	}{
		{Codex, "shipit-shape", "", true},
		{Codex, "shipit-qa", "", false}, // a directory, not a file
		{Codex, "shipit-delegate", "", false},
		{Claude, "shipit-qa", "", true},
		{Claude, "shipit-shape", "", false},
		{Claude, "shipit-shape", config, true},
		{Claude, "shipit-qa", config, false},
		{Claude, "shipit-shape", "relative", false},
		{Claude, "../claude config/skills/shipit-shape", "", false},
		{Claude, "", "", false},
		{Claude, ".hidden", "", false},
		{Target("other"), "shipit-shape", "", false},
	} {
		vars["CLAUDE_CONFIG_DIR"] = tc.config
		if got := personalSkillInstalled(tc.target, tc.name, "", env); got != tc.want {
			t.Fatalf("%s %q with config %q = %v", tc.target, tc.name, tc.config, got)
		}
	}
	failing := environment{homeDir: func() (string, error) { return "", fs.ErrPermission }, getenv: func(string) string { return "" }}
	if personalSkillInstalled(Codex, "shipit-shape", "", failing) {
		t.Fatal("unresolvable home reported an installed skill")
	}
	// An explicit root replaces the default personal root.
	explicit := filepath.Join(home, ".agents", "skills")
	if !PersonalSkillInstalled(Claude, "shipit-shape", explicit) || PersonalSkillInstalled(Claude, "shipit-qa", explicit) ||
		PersonalSkillInstalled(Codex, "shipit-shape", "relative") || PersonalSkillInstalled(Claude, "", "") {
		t.Fatal("explicit skills root misreported")
	}
}
