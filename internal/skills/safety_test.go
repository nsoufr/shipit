package skills

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"golang.org/x/sys/unix"
)

func TestSupportedPersonalRoots(t *testing.T) {
	opts := skillOptions(t)
	home := filepath.Dir(filepath.Dir(opts.Overrides[Codex].SkillsDir))
	customCodex := filepath.Join(home, "codex config")
	customClaude := filepath.Join(home, "claude config")
	for _, tt := range []struct {
		name                    string
		vars                    map[string]string
		codexLegacy, claudeHome string
	}{
		{"default", nil, filepath.Join(home, ".codex"), filepath.Join(home, ".claude")},
		{"custom", map[string]string{"CODEX_HOME": customCodex, "CLAUDE_CONFIG_DIR": customClaude}, customCodex, customClaude},
		{"same Codex roots", map[string]string{"CODEX_HOME": filepath.Join(home, ".agents")}, filepath.Join(home, ".agents"), filepath.Join(home, ".claude")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := environment{homeDir: func() (string, error) { return home, nil }, getenv: func(name string) string { return tt.vars[name] }}
			opts := Options{BackupDir: opts.BackupDir}
			targets, roots, err := resolveOptions(opts, env)
			requireOK(t, err)
			if !slices.Equal(targets, []Target{Codex, Claude}) ||
				roots[Codex].SkillsDir != filepath.Join(home, ".agents", "skills") ||
				roots[Codex].LegacyDir != filepath.Join(tt.codexLegacy, "skills") ||
				roots[Claude].SkillsDir != filepath.Join(tt.claudeHome, "skills") ||
				roots[Claude].LegacyDir != filepath.Join(tt.claudeHome, "commands") {
				t.Fatalf("unexpected root resolution: %v %+v", targets, roots)
			}
		})
	}
}

func TestInvalidOptionsDoNotProbeOrCreateRoots(t *testing.T) {
	opts := skillOptions(t)
	claude := opts.Overrides[Claude]
	env := environment{homeDir: func() (string, error) { return "", fs.ErrPermission }, getenv: func(string) string { return "" }}
	for _, tt := range []struct {
		name   string
		change func(*Options)
	}{
		{"missing backup", func(o *Options) { o.BackupDir = "" }},
		{"unknown target", func(o *Options) { o.Targets = []Target{"other"} }},
		{"repeated target", func(o *Options) { o.Targets = []Target{Claude, Claude} }},
		{"unknown override", func(o *Options) { o.Overrides["other"] = claude }},
		{"incomplete override", func(o *Options) { o.Overrides[Claude] = Override{SkillsDir: claude.SkillsDir} }},
		{"missing home", func(o *Options) { delete(o.Overrides, Codex) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			candidate := Options{BackupDir: opts.BackupDir, Overrides: map[Target]Override{Codex: opts.Overrides[Codex], Claude: claude}}
			tt.change(&candidate)
			if _, _, err := resolveOptions(candidate, env); !errors.Is(err, ErrOptions) {
				t.Fatalf("invalid options accepted: %v", err)
			}
			assertAbsent(t, claude.SkillsDir)
		})
	}
	env.getenv = func(string) string { return "relative" }
	if _, err := resolveTarget(Claude, Override{}, env); !errors.Is(err, ErrOptions) {
		t.Fatalf("relative native config accepted: %v", err)
	}
}

func TestBackupRootAliasesAreRejected(t *testing.T) {
	opts := skillOptions(t)
	claude := opts.Overrides[Claude]
	requireOK(t, os.MkdirAll(claude.LegacyDir, 0700))
	alias := filepath.Join(filepath.Dir(claude.LegacyDir), "linked")
	requireOK(t, os.Symlink(claude.LegacyDir, alias))
	linkedBackup := opts
	linkedBackup.BackupDir = filepath.Join(alias, "backups")
	if _, err := installTestBundle(t.Context(), linkedBackup); !errors.Is(err, ErrOptions) {
		t.Fatalf("linked backup overlap allowed: %v", err)
	}
	assertAbsent(t, filepath.Join(claude.LegacyDir, "backups"))

	dangling := filepath.Join(filepath.Dir(claude.LegacyDir), "dangling")
	requireOK(t, os.Symlink(filepath.Join(dangling, "absent"), dangling))
	opts.BackupDir = dangling
	if _, err := installTestBundle(t.Context(), opts); !errors.Is(err, ErrOptions) {
		t.Fatalf("unresolvable alias allowed: %v", err)
	}
	assertAbsent(t, opts.Overrides[Codex].SkillsDir)
}

func TestLegacyAndAliasedNamesPreserveEvidence(t *testing.T) {
	opts := skillOptions(t)
	codex, claude := opts.Overrides[Codex], opts.Overrides[Claude]
	nested := filepath.Join(codex.LegacyDir, "category", "old name", skillFile)
	writeFile(t, nested, []byte("---\r\nname: 'shipit-investigate'\r\ndescription: old report\r\n---\r\nlegacy"), 0600)
	aliased := filepath.Join(codex.SkillsDir, "my other folder", skillFile)
	writeFile(t, aliased, []byte("---\nname: shipit-qa\ndescription: customized\n---\ncustom QA"), 0600)
	mismatched := filepath.Join(codex.SkillsDir, "shipit-shape", skillFile)
	writeFile(t, mismatched, []byte("---\nname: shipit-delegate\ndescription: customized\n---\ncustom delegation"), 0600)
	hidden := filepath.Join(codex.LegacyDir, ".old", "shipit-tad", skillFile)
	writeFile(t, hidden, []byte("hidden"), 0600)
	regular := filepath.Join(codex.LegacyDir, "regular-file")
	writeFile(t, regular, []byte("handwritten note"), 0600)
	requireOK(t, os.Symlink(regular, filepath.Join(codex.LegacyDir, "not-a-skill")))
	writeFile(t, filepath.Join(codex.LegacyDir, ".ordinary-file"), []byte("hidden file"), 0600)
	command := filepath.Join(claude.LegacyDir, "shipit-shape.md")
	writeFile(t, command, []byte("existing private shaping command"), 0600)
	namespaced := filepath.Join(claude.LegacyDir, "team", "shipit-qa.md")
	writeFile(t, namespaced, []byte("existing team QA command"), 0600)
	support := filepath.Join(claude.SkillsDir, "unrelated", "references", "shipit-delegate", skillFile)
	writeFile(t, support, []byte("support file in a Claude skill"), 0600)

	results, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	for i, expected := range []map[string]string{
		{"shipit-investigate": nested, "shipit-qa": aliased, "shipit-shape": mismatched, "shipit-delegate": mismatched},
		{"shipit-shape": command},
	} {
		for _, item := range results[i].Skills {
			if path := expected[item.Name]; path != "" {
				if item.Status != Conflict || item.ConflictPath != path {
					t.Fatalf("missed conflicting %s: %+v", path, item)
				}
			} else if item.Status != Installed {
				t.Fatalf("unrelated skill prevented installation: %+v", item)
			}
		}
	}
	if string(readFile(t, command)) != "existing private shaping command" {
		t.Fatal("changed legacy command")
	}
	if string(readFile(t, namespaced)) != "existing team QA command" {
		t.Fatal("changed namespaced command")
	}
}

func TestUnreadableNamespacesFailClosedAndPreserveOtherTargets(t *testing.T) {
	for _, problem := range []string{"opaque link", "unreadable nested skill", "unsafe personal directory", "legacy read failure", "concurrent installer", "linked loop", "linked nested namespace", "unreadable linked file"} {
		t.Run(problem, func(t *testing.T) {
			opts := skillOptions(t)
			codex := opts.Overrides[Codex]
			requireOK(t, os.MkdirAll(codex.LegacyDir, 0700))
			requireOK(t, os.MkdirAll(codex.SkillsDir, 0700))
			switch problem {
			case "opaque link":
				requireOK(t, os.Symlink(t.TempDir(), filepath.Join(codex.LegacyDir, "unknown")))
			case "unreadable nested skill":
				big := filepath.Join(codex.LegacyDir, "unknown", skillFile)
				writeFile(t, big, bytes.Repeat([]byte("x"), maxPersonalSkillBytes+1), 0600)
			case "unsafe personal directory":
				requireOK(t, os.Chmod(codex.SkillsDir, 0777))
			case "legacy read failure":
				sub := filepath.Join(codex.LegacyDir, "sub")
				requireOK(t, os.Mkdir(sub, 0))
				t.Cleanup(func() { requireOK(t, os.Chmod(sub, 0700)) })
			case "linked loop":
				link := filepath.Join(codex.LegacyDir, "shipit-qa")
				requireOK(t, os.Symlink(link, link))
			case "linked nested namespace":
				other := t.TempDir()
				requireOK(t, os.Symlink(t.TempDir(), filepath.Join(other, "shipit-tad")))
				requireOK(t, os.Symlink(other, filepath.Join(codex.LegacyDir, "shipit-qa")))
			case "unreadable linked file":
				target := filepath.Join(t.TempDir(), "large")
				writeFile(t, target, bytes.Repeat([]byte("x"), maxPersonalSkillBytes+1), 0600)
				dir := filepath.Join(codex.SkillsDir, "shipit-qa")
				requireOK(t, os.MkdirAll(dir, 0700))
				requireOK(t, os.Symlink(target, filepath.Join(dir, skillFile)))
			case "concurrent installer":
				root, err := openDirectory(codex.SkillsDir, false)
				requireOK(t, err)
				t.Cleanup(func() { requireOK(t, root.Close()) })
				requireOK(t, unix.Flock(int(root.Fd()), unix.LOCK_EX|unix.LOCK_NB))
			}
			got, err := installTestBundle(t.Context(), opts)
			requireOK(t, err)
			if got[0].Status != Incomplete || got[0].Error == "" || len(got[0].Skills) != 0 || got[1].Status != Complete {
				t.Fatalf("unsafe target must not block independent target: %+v", got)
			}
			assertAbsent(t, filepath.Join(codex.SkillsDir, "shipit-tad"))
		})
	}
}

func TestDiscoveryRefusesTruncatedInventory(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < maxDiscoveryEntries; i++ {
		file, err := os.Create(filepath.Join(root, fmt.Sprintf("foreign-%05d", i)))
		requireOK(t, err)
		requireOK(t, file.Close())
	}
	if err := scanConflicts(root, false, Codex, nil, nil, ""); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("accepted truncated duplicate scan: %v", err)
	}
}

func TestInstallDoesNotRecognizeArbitraryReceiptOrUnsafeFile(t *testing.T) {
	opts := skillOptions(t)
	opts.Targets = []Target{Claude}
	roots := opts.Overrides[Claude]
	b, err := loadBundle(embedded)
	requireOK(t, err)
	for _, entry := range b.manifest.Skills {
		dir := filepath.Join(roots.SkillsDir, entry.Name)
		path := filepath.Join(dir, skillFile)
		switch entry.Name {
		case "shipit-delegate":
			foreign := []byte("---\nname: shipit-delegate\ndescription: owned content\n---\nowned\n")
			writeFile(t, path, fmt.Appendf(foreign, "%s%d %s%s", receiptPrefix, b.manifest.Version, digest(foreign), receiptSuffix), 0600)
		case "shipit-investigate":
			writeFile(t, path, b.installedData(entry), 0600)
			requireOK(t, os.Link(path, filepath.Join(dir, "hardlink")))
		case "shipit-qa":
			owned := filepath.Join(t.TempDir(), "real file")
			writeFile(t, owned, []byte("private QA"), 0600)
			requireOK(t, os.MkdirAll(dir, 0700))
			requireOK(t, os.Symlink(owned, path))
		case "shipit-shape":
			writeFile(t, path, b.installedData(entry), 0600)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			requireOK(t, err)
			_, err = f.WriteString("local edit")
			requireOK(t, err)
			requireOK(t, f.Close())
		case "shipit-ship":
			writeFile(t, path, []byte("personal ship skill"), 0600)
		case "shipit-tad":
			// Empty destination left by an interrupted reservation is
			// ambiguous. A reinstall must leave it empty.
			requireOK(t, os.MkdirAll(dir, 0700))
		}
	}
	result, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	for _, item := range result[0].Skills {
		if item.Status != Conflict || item.ConflictPath != item.Path {
			t.Fatalf("unknown or linked file adopted: %+v", item)
		}
	}
	if result[0].Skills[1].Companions[0] != filepath.Join(roots.SkillsDir, "shipit-investigate", "hardlink") {
		t.Fatalf("unreported companion: %+v", result[0].Skills[1])
	}
	assertAbsent(t, filepath.Join(roots.SkillsDir, "shipit-tad", skillFile))
	assertAbsent(t, opts.BackupDir)
}

func TestInstallRejectsIncompleteBundleBeforeMutation(t *testing.T) {
	opts := skillOptions(t)
	b, err := loadBundle(embedded)
	requireOK(t, err)
	name := b.manifest.Skills[0].Name
	data := b.files[name]
	header := fmt.Sprintf(`{"version":1,"skills":[{"name":"%s","sha256":"%s"}]}`, name, digest(data))
	for _, tree := range []fstest.MapFS{
		nil,
		{"bundle/manifest.json": {Data: []byte(`{"unexpected": true}`)}},
		{"bundle/manifest.json": {Data: []byte(header)}},
		{"bundle/manifest.json": {Data: []byte(header)}, "bundle/other/extra": {Data: data}},
		{"bundle/manifest.json": {Data: []byte(header)}, "bundle/" + name + "/SKILL.md": {Data: []byte("altered")}},
	} {
		if _, err := installBundle(t.Context(), opts, tree, defaults()); !errors.Is(err, ErrBundle) {
			t.Fatalf("accepted incomplete payload: %v", err)
		}
	}
	assertAbsent(t, opts.Overrides[Codex].SkillsDir)
	assertAbsent(t, opts.Overrides[Claude].SkillsDir)
}

func TestCanceledSkillKeepsExistingFile(t *testing.T) {
	opts := skillOptions(t)
	rootPath := opts.Overrides[Codex].SkillsDir
	root, err := openDirectory(rootPath, true)
	requireOK(t, err)
	defer root.Close()
	b, err := loadBundle(embedded)
	requireOK(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result := installSkill(ctx, root, opts.BackupDir, b, b.manifest.Skills[0], SkillResult{})
	if result.Status != Failed || result.Error != context.Canceled.Error() {
		t.Fatalf("expected honest canceled result: %+v", result)
	}
	assertAbsent(t, filepath.Join(rootPath, b.manifest.Skills[0].Name))
}

func TestOversizedDestinationIsAnIndividualConflict(t *testing.T) {
	opts := skillOptions(t)
	opts.Targets = []Target{Codex}
	target := filepath.Join(opts.Overrides[Codex].SkillsDir, "shipit-qa", skillFile)
	large := bytes.Repeat([]byte("x"), maxInstalled+1)
	writeFile(t, target, large, 0600)
	foreign := filepath.Join(opts.Overrides[Codex].SkillsDir, "shipit-delegate")
	writeFile(t, foreign, []byte("owned path"), 0600)
	got, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	skills := bySkill(got[0])
	if skills["shipit-qa"].Status != Conflict || skills["shipit-delegate"].Status != Conflict ||
		skills["shipit-tad"].Status != Installed || string(readFile(t, foreign)) != "owned path" ||
		!bytes.Equal(readFile(t, target), large) {
		t.Fatalf("unsafe exact destination blocked or was overwritten: %+v", got)
	}
}

func TestCodexIdentityBeyondInspectionLimitBlocksAmbiguousInstall(t *testing.T) {
	opts := skillOptions(t)
	opts.Targets = []Target{Codex}
	root := opts.Overrides[Codex].SkillsDir
	path := filepath.Join(root, "shipit-qa", skillFile)
	data := []byte("---\n#" + strings.Repeat("x", 192<<10) +
		"\nname: shipit-tad\ndescription: Personal verification\n---\nMy instructions.\n")
	writeFile(t, path, data, 0600)

	got, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	if got[0].Status != Incomplete || !strings.Contains(got[0].Error, path) ||
		!bytes.Equal(readFile(t, path), data) {
		t.Fatalf("unverifiable namespace did not preserve the personal skill with a discovery gap: %+v", got[0])
	}
	assertAbsent(t, filepath.Join(root, "shipit-tad"))
}

func TestCodexPersonalHeaderInspection(t *testing.T) {
	for _, scenario := range []struct {
		name, content string
		uncertain     bool
	}{
		{"unclosed frontmatter", "---\nname: shipit-tad\ndescription: Personal check\n", false},
		{"provider scalar repair", "---\nname: shipit-tad\ndescription: Review release: inspect health\n---\nPersonal check\n", true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			opts := skillOptions(t)
			opts.Targets = []Target{Codex}
			root := opts.Overrides[Codex]
			path := filepath.Join(root.LegacyDir, "my-check", skillFile)
			writeFile(t, path, []byte(scenario.content), 0600)
			got, err := installTestBundle(t.Context(), opts)
			requireOK(t, err)
			if scenario.uncertain {
				if got[0].Status != Incomplete || !strings.Contains(got[0].Error, path) ||
					strings.Contains(got[0].Error, "inspect health") {
					t.Fatalf("expected a discovery gap without personal contents: %+v", got[0])
				}
				assertAbsent(t, filepath.Join(root.SkillsDir, "shipit-tad"))
			} else if got[0].Status != Complete || bySkill(got[0])["shipit-tad"].Status != Installed {
				t.Fatalf("unclosed frontmatter does not declare an active alias: %+v", got[0])
			}
			if string(readFile(t, path)) != scenario.content {
				t.Fatal("personal content changed")
			}
		})
	}
}

func TestConventionalLinksDiscloseAliasedLegacySkillNames(t *testing.T) {
	opts := skillOptions(t)
	codex, claude := opts.Overrides[Codex], opts.Overrides[Claude]
	aliasTarget := t.TempDir()
	writeFile(t, filepath.Join(aliasTarget, "nested", skillFile), []byte("---\nname: shipit-tad\ndescription: old check\n---\nbody"), 0600)
	requireOK(t, os.MkdirAll(codex.LegacyDir, 0700))
	link := filepath.Join(codex.LegacyDir, "shipit-investigate")
	requireOK(t, os.Symlink(aliasTarget, link))
	missing := filepath.Join(codex.LegacyDir, "shipit-shape")
	requireOK(t, os.Symlink(filepath.Join(aliasTarget, "absent"), missing))

	fileAlias := filepath.Join(t.TempDir(), "my alternative skill")
	writeFile(t, fileAlias, []byte("---\nname: shipit-tad\ndescription: personal style\n---\nbody"), 0600)
	dir := filepath.Join(claude.SkillsDir, "shipit-qa")
	requireOK(t, os.MkdirAll(dir, 0700))
	linkedFile := filepath.Join(dir, skillFile)
	requireOK(t, os.Symlink(fileAlias, linkedFile))

	got, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	for i, expected := range []map[string]string{
		{"shipit-investigate": link, "shipit-tad": link, "shipit-shape": missing},
		{"shipit-tad": linkedFile, "shipit-qa": linkedFile},
	} {
		for _, item := range got[i].Skills {
			if path := expected[item.Name]; path != "" {
				if item.Status != Conflict || item.ConflictPath != path {
					t.Fatalf("missing linked alias conflict %s: %+v", path, item)
				}
			} else if item.Status != Installed {
				t.Fatalf("recognizable aliases blocked unrelated files: %+v", item)
			}
		}
	}
	if _, err := os.Readlink(link); err != nil {
		t.Fatalf("legacy link changed: %v", err)
	}
}
