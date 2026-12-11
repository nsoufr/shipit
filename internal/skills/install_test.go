package skills

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

const codexProbe = `#!/bin/sh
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

const claudeProbe = `#!/bin/sh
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

func TestInstallerSmoke(t *testing.T) {
	opts := skillOptions(t)
	manifest, err := Manifest()
	requireOK(t, err)
	wantNames := []string{"shipit-delegate", "shipit-investigate", "shipit-qa", "shipit-shape", "shipit-ship", "shipit-tad"}
	var names []string
	for _, entry := range manifest.Skills {
		names = append(names, entry.Name)
	}
	if manifest.Version < 1 || !slices.Equal(names, wantNames) {
		t.Fatalf("unexpected embedded catalog: %+v", manifest)
	}

	first, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	for i, target := range []Target{Codex, Claude} {
		result := first[i]
		if result.Target != target || result.Status != Complete || result.Version == "" || len(result.Skills) != len(wantNames) {
			t.Fatalf("first install: %+v", first)
		}
		for j, skill := range result.Skills {
			data := readFile(t, skill.Path)
			if skill.Status != Installed || skill.Name != wantNames[j] ||
				!strings.HasPrefix(string(data), "---\nname: "+skill.Name+"\n") ||
				!strings.Contains(string(data), manifest.Skills[j].SHA256) {
				t.Fatalf("skill receipt: %+v", skill)
			}
		}
	}
	repeat, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	for _, result := range repeat {
		if result.Status != Complete {
			t.Fatalf("reinstall: %+v", result)
		}
		for _, skill := range result.Skills {
			if skill.Status != Unchanged || skill.BackupPath != "" {
				t.Fatalf("reinstall rewrote skill: %+v", skill)
			}
		}
	}
	assertAbsent(t, opts.BackupDir)
	t.Log("validated embedded bundle and receipts for both personal harnesses, with a no-write repeat")
}

func TestInstallerMixedOutcomesPreservePersonalContent(t *testing.T) {
	opts := skillOptions(t)
	claude := opts.Overrides[Claude]
	claude.Executable += "-missing"
	opts.Overrides[Claude] = claude
	codex := opts.Overrides[Codex]
	legacy := filepath.Join(codex.LegacyDir, "shipit-shape")
	shaPath := filepath.Join(legacy, skillFile)
	writeFile(t, shaPath, []byte("legacy shaping"), 0600)
	editedPath := filepath.Join(codex.SkillsDir, "shipit-qa", skillFile)
	writeFile(t, editedPath, []byte("my QA instructions"), 0600)
	foreign := filepath.Join(codex.SkillsDir, "unrelated", "my-file")
	writeFile(t, foreign, []byte("unrelated"), 0600)

	results, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	if len(results) != 2 || results[0].Status != Incomplete || results[1].Status != Unavailable ||
		results[1].Error == "" {
		t.Fatalf("mixed results: %+v", results)
	}
	byName := bySkill(results[0])
	if got := byName["shipit-shape"]; got.Status != Conflict || got.ConflictPath != legacy {
		t.Fatalf("legacy conflict: %+v", got)
	}
	if got := byName["shipit-qa"]; got.Status != Conflict || got.ConflictPath != editedPath {
		t.Fatalf("edited conflict: %+v", got)
	}
	if byName["shipit-delegate"].Status != Installed {
		t.Fatalf("independent install missing: %+v", byName)
	}
	for path, want := range map[string]string{shaPath: "legacy shaping", editedPath: "my QA instructions", foreign: "unrelated"} {
		if string(readFile(t, path)) != want {
			t.Fatalf("changed existing %s", path)
		}
	}
	assertAbsent(t, claude.SkillsDir)
	assertAbsent(t, filepath.Join(codex.SkillsDir, "shipit-shape"))
}

func TestInstallerManagedUpdateAndBackup(t *testing.T) {
	opts := skillOptions(t)
	opts.Targets = []Target{Claude}
	const name = "shipit-sample"
	oldBundle := fixtureBundle(t, 1, map[string]string{name: "original instructions"}, nil)
	old, err := install(t.Context(), opts, oldBundle, defaults())
	requireOK(t, err)
	path := old[0].Skills[0].Path
	oldData := readFile(t, path)
	companion := filepath.Join(filepath.Dir(path), "notes.txt")
	writeFile(t, companion, []byte("my notes"), 0600)

	newBundle := fixtureBundle(t, 2, map[string]string{name: "revised instructions"}, []BundleVersion{oldBundle.manifest.BundleVersion})
	result, err := install(t.Context(), opts, newBundle, defaults())
	requireOK(t, err)
	got := result[0].Skills[0]
	if got.Status != Updated || !strings.HasPrefix(got.BackupPath, opts.BackupDir+string(filepath.Separator)) ||
		string(readFile(t, got.BackupPath)) != string(oldData) ||
		!strings.Contains(string(readFile(t, path)), "revised instructions") ||
		string(readFile(t, companion)) != "my notes" {
		t.Fatalf("update did not preserve backup and companion: %+v", got)
	}
	repeat, err := install(t.Context(), opts, newBundle, defaults())
	requireOK(t, err)
	if got := repeat[0].Skills[0]; got.Status != Unchanged || got.BackupPath != "" {
		t.Fatalf("updated reinstallation: %+v", got)
	}
	downgrade, err := install(t.Context(), opts, oldBundle, defaults())
	requireOK(t, err)
	if got := downgrade[0].Skills[0]; got.Status != Conflict || got.ConflictPath != path {
		t.Fatalf("downgrade: %+v", got)
	}
}

func TestEmbeddedBundleUpgradesReviewedVersion(t *testing.T) {
	const name = "shipit-qa"
	const oldDigest = "2afd53ef11a944a64957aa99d5239619b5c009fa1386c54608d1578911f518e0"
	oldSkill := readFile(t, filepath.Join("testdata", "shipit-qa-v1.md"))
	if digest(oldSkill) != oldDigest {
		t.Fatal("fixture differs from the reviewed v1 bundle")
	}
	old := fmt.Appendf(oldSkill, "%s1 %s%s", receiptPrefix, oldDigest, receiptSuffix)
	edited := append(bytes.Clone(old), []byte("My QA instructions.\n")...)
	opts := skillOptions(t)
	intactPath := filepath.Join(opts.Overrides[Codex].SkillsDir, name, skillFile)
	editedPath := filepath.Join(opts.Overrides[Claude].SkillsDir, name, skillFile)
	writeFile(t, intactPath, old, 0600)
	writeFile(t, editedPath, edited, 0600)

	issued, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	intact, private := bySkill(issued[0])[name], bySkill(issued[1])[name]
	if issued[0].BundleVersion <= 1 || issued[0].Status != Complete || intact.Status != Updated ||
		filepath.Dir(intact.BackupPath) != opts.BackupDir || !bytes.Equal(readFile(t, intact.BackupPath), old) {
		t.Fatalf("reviewed v1 bytes did not update with an intact backup: %+v", issued)
	}
	if issued[1].Status != Incomplete || private.Status != Conflict || private.ConflictPath != editedPath ||
		!bytes.Equal(readFile(t, editedPath), edited) {
		t.Fatalf("locally edited v1 was overwritten or adopted: %+v", issued[1])
	}
	repeat, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	backups, err := os.ReadDir(opts.BackupDir)
	requireOK(t, err)
	if bySkill(repeat[0])[name].Status != Unchanged || bySkill(repeat[1])[name].Status != Conflict ||
		len(backups) != 1 || bytes.Equal(readFile(t, intactPath), old) {
		t.Fatalf("upgrade did not publish stable new bytes and retain one backup: %+v", repeat)
	}
}

func TestInstallerFailedBackupPreservesPrevious(t *testing.T) {
	opts := skillOptions(t)
	opts.Targets = []Target{Claude}
	oldBundle := fixtureBundle(t, 1, map[string]string{"shipit-sample": "old"}, nil)
	old, err := install(t.Context(), opts, oldBundle, defaults())
	requireOK(t, err)
	path := old[0].Skills[0].Path
	oldData := readFile(t, path)
	newBundle := fixtureBundle(t, 2, map[string]string{"shipit-sample": "new"}, []BundleVersion{oldBundle.manifest.BundleVersion})
	writeFile(t, opts.BackupDir, []byte("foreign backup obstruction"), 0600)

	result, err := install(t.Context(), opts, newBundle, defaults())
	requireOK(t, err)
	got := result[0].Skills[0]
	if got.Status != Failed || got.Error == "" || got.BackupPath != "" ||
		string(readFile(t, path)) != string(oldData) ||
		string(readFile(t, opts.BackupDir)) != "foreign backup obstruction" {
		t.Fatalf("failed backup changed files or claimed success: %+v", got)
	}
}

func TestInstallerRejectsAliasesAndOverlaps(t *testing.T) {
	opts := skillOptions(t)
	codex := opts.Overrides[Codex]
	opts.Targets = []Target{Codex}
	for _, backup := range []string{codex.SkillsDir, filepath.Join(codex.LegacyDir, "backup"), filepath.Dir(codex.SkillsDir)} {
		invalid := opts
		invalid.BackupDir = backup
		if _, err := installTestBundle(t.Context(), invalid); !errors.Is(err, ErrOptions) {
			t.Fatalf("accepted overlapping backup directory %s: %v", backup, err)
		}
	}
	assertAbsent(t, codex.SkillsDir)
	assertAbsent(t, codex.LegacyDir)

	outside := t.TempDir()
	target := filepath.Join(outside, skillFile)
	writeFile(t, target, []byte("preserve me"), 0600)
	requireOK(t, os.MkdirAll(codex.SkillsDir, 0700))
	requireOK(t, os.Symlink(outside, filepath.Join(codex.SkillsDir, "shipit-investigate")))
	results, err := installTestBundle(t.Context(), opts)
	requireOK(t, err)
	got := bySkill(results[0])["shipit-investigate"]
	if got.Status != Conflict || string(readFile(t, target)) != "preserve me" {
		t.Fatalf("linked destination: %+v", got)
	}
}

func TestInstallerRejectsMalformedBundle(t *testing.T) {
	opts := skillOptions(t)
	for _, candidate := range []fstest.MapFS{
		{"bundle/manifest.json": {Data: []byte(`{"version":1,"skills":[{"name":"../outside","sha256":"bad"}]}`)}},
		{"bundle/manifest.json": {Data: []byte(`{"version":0,"skills":[]}`)}},
	} {
		if _, err := loadBundle(candidate); !errors.Is(err, ErrBundle) {
			t.Fatalf("malformed bundle: %v", err)
		}
	}
	for _, roots := range opts.Overrides {
		assertAbsent(t, roots.SkillsDir)
	}
}

func skillOptions(t *testing.T) Options {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	requireOK(t, err)
	dir := func(parts ...string) string { return filepath.Join(base, filepath.Join(parts...)) }
	codex := Override{Executable: dir("bin", "codex"), SkillsDir: dir("codex", "skills"), LegacyDir: dir("codex-old", "skills")}
	claude := Override{Executable: dir("bin", "claude"), SkillsDir: dir("claude", "skills"), LegacyDir: dir("claude", "commands")}
	writeFile(t, codex.Executable, []byte(codexProbe), 0700)
	writeFile(t, claude.Executable, []byte(claudeProbe), 0700)
	return Options{BackupDir: dir("shipit data", "skill-backups"), Overrides: map[Target]Override{Codex: codex, Claude: claude}}
}

func fixtureBundle(t *testing.T, version int, contents map[string]string, history []BundleVersion) bundle {
	t.Helper()
	files := make(fstest.MapFS)
	manifest := BundleManifest{BundleVersion: BundleVersion{Version: version}, Previous: history}
	for name, content := range contents {
		data := []byte("---\nname: " + name + "\ndescription: Use this during installer fixtures.\n---\n\n" + content + "\n")
		files[filepath.ToSlash(filepath.Join(bundleDir, name, skillFile))] = &fstest.MapFile{Data: data}
		manifest.Skills = append(manifest.Skills, SkillDigest{Name: name, SHA256: digest(data)})
	}
	data, err := json.Marshal(manifest)
	requireOK(t, err)
	files["bundle/manifest.json"] = &fstest.MapFile{Data: data}
	b, err := loadBundle(files)
	requireOK(t, err)
	return b
}

func bySkill(result TargetResult) map[string]SkillResult {
	byName := make(map[string]SkillResult)
	for _, skill := range result.Skills {
		byName[skill.Name] = skill
	}
	return byName
}

func writeFile(t *testing.T, path string, contents []byte, mode fs.FileMode) {
	t.Helper()
	requireOK(t, os.MkdirAll(filepath.Dir(path), 0700))
	requireOK(t, os.WriteFile(path, contents, mode))
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	requireOK(t, err)
	return data
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected %s absent, got %v", path, err)
	}
}

func requireOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func installTestBundle(ctx context.Context, opts Options) ([]TargetResult, error) {
	return installBundle(ctx, opts, embedded, defaults())
}
