package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"golang.org/x/sys/unix"
)

func TestOnboardingConfigSnapshotPublication(t *testing.T) {
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	path := filepath.Join(dir.Name(), "config.json")
	owner := project.ID(strings.Repeat("a", 64))
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"version":1}`)
	before, file, err := configSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	write(`{"version":1,"roles":{"qa":{"harness":"codex","model":"edited"}}}`)
	assertWriteError := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrWrite) {
			t.Fatalf("wanted write error, got %v", err)
		}
	}
	assertWriteError(publishConfig(dir, file, before, []byte("must not replace")))
	assertWriteError(publishConfig(dir, nil, nil, []byte("must not replace")))
	change := ProjectChange{Roles: map[string]Route{"qa": {Harness: ClaudeCode}}}
	_, _, err = configureProject(dir, owner, change, func(dir *os.File, info fs.FileInfo, before, staged []byte) error {
		write(`{"version":1,"roles":{"qa":{"harness":"codex","model":"new edit"}}}`)
		return publishConfig(dir, info, before, staged)
	})
	assertWriteError(err)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := cfg.Project(owner)
	if settings.Roles["qa"].Model != "new edit" {
		t.Fatalf("changed snapshot replaced the user's edit: %+v", settings)
	}
	oldStage := ".shipit-config-test-collision"
	if err := stageConfig(dir, oldStage, func(file *os.File) error {
		_, err := file.WriteString("already exists")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := stageConfig(dir, oldStage, func(_ *os.File) error {
		t.Fatal("stage was opened over a conflicting file")
		return nil
	}); !errors.Is(err, os.ErrExist) {
		t.Fatalf("exclusive staging = %v", err)
	}
	injected := errors.New("staging write interrupted")
	failedStage := ".shipit-config-test-incomplete"
	if err := stageConfig(dir, failedStage, func(file *os.File) error {
		if _, err := file.WriteString("a partial document"); err != nil {
			t.Fatal(err)
		}
		return injected
	}); !errors.Is(err, injected) {
		t.Fatalf("interrupted stage = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir.Name(), failedStage)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed stage still visible: %v", err)
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	_, _, err = ConfigureProject(path, owner, ProjectChange{})
	assertWriteError(err)
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := dir.Close(); err != nil {
		t.Fatal(err)
	}
	assertWriteError(publishConfig(dir, file, before, []byte("closed directory")))
	if err := finishConfig(dir, nil, nil); !errors.Is(err, ErrPublishUncertain) {
		t.Fatalf("sync failure cannot be claimed as confirmed: %v", err)
	}
}

func TestOnboardingConfigRejectsUnusableDocument(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.json")
	owner := project.ID(strings.Repeat("b", 64))
	for _, tc := range []struct {
		name, content string
		owner         project.ID
		change        ProjectChange
		want          error
	}{
		{"wrong filename", "{}", owner, ProjectChange{}, ErrWrite},
		{"malformed data", "{", owner, ProjectChange{}, ErrInvalid},
		{"invalid project", `{"version":1}`, "invalid", ProjectChange{}, ErrInvalid},
		{"invalid route", `{"version":1}`, owner, ProjectChange{Roles: map[string]Route{"qa": {Harness: "unknown"}}}, ErrInvalid},
		{"oversized read", strings.Repeat(" ", maxConfigSize+1), owner, ProjectChange{}, ErrRead},
		{"oversized publication", `{"version":1}`, owner, ProjectChange{Roles: map[string]Route{"qa": {Harness: Codex, Model: strings.Repeat("x", maxConfigSize)}}}, ErrWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := path
			if tc.name == "wrong filename" {
				file += ".other"
			}
			if err := os.WriteFile(file, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			settings, changed, err := ConfigureProject(file, tc.owner, tc.change)
			if settings.Backend != "" || changed || !errors.Is(err, tc.want) {
				t.Fatalf("got %+v %t %v, want %v", settings, changed, err, tc.want)
			}
			if after, err := os.ReadFile(file); err != nil || string(after) != tc.content {
				t.Fatalf("configuration failure altered %s: %v", file, err)
			}
		})
	}
	if _, _, err := ConfigureProject(filepath.Join(path, "config.json"), owner, ProjectChange{}); !errors.Is(err, ErrWrite) {
		t.Fatalf("non-directory accepted: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ConfigureProject(path, owner, ProjectChange{}); !errors.Is(err, ErrWrite) {
		t.Fatalf("directory accepted as a configuration file: %v", err)
	}
	broken := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "missing"), broken); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ConfigureProject(filepath.Join(broken, "config.json"), owner, ProjectChange{}); !errors.Is(err, ErrWrite) {
		t.Fatalf("dangling parent accepted: %v", err)
	}
}

func TestOnboardingConfigCreatesAbsentDirectoryInFilesystemOrder(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	if err := os.MkdirAll("actual/child", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("actual/child", "alias"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", "dangling"); err != nil {
		t.Fatal(err)
	}
	owner := project.ID(strings.Repeat("c", 64))
	for path, effective := range map[string]string{
		"./config/config.json":       "config/config.json",
		"alias/../fresh/config.json": "actual/fresh/config.json",
	} {
		if settings, changed, err := ConfigureProject(path, owner, ProjectChange{}); err != nil || !changed || !settings.ValidLocal() {
			t.Fatalf("configure %q: %+v %t %v", path, settings, changed, err)
		}
		cfg, err := Load(effective)
		if settings, exists := cfg.Project(owner); err != nil || !exists || !settings.ValidLocal() {
			t.Fatalf("configuration at %q: %+v %t %v", effective, settings, exists, err)
		}
	}
	for _, path := range []string{"absent/../fresh/config.json", "dangling/../fresh/config.json"} {
		if _, _, err := ConfigureProject(path, owner, ProjectChange{}); !errors.Is(err, ErrWrite) {
			t.Fatalf("untraversable directory in %q: %v", path, err)
		}
	}
	for _, path := range []string{"fresh", "absent", "missing"} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected write to %q: %v", path, err)
		}
	}
	fileParent := "not-a-directory"
	if err := os.WriteFile(fileParent, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ConfigureProject(fileParent+"/../fresh/config.json", owner, ProjectChange{}); !errors.Is(err, ErrWrite) {
		t.Fatalf("non-directory traversal: %v", err)
	}
	if contents, err := os.ReadFile(fileParent); err != nil || string(contents) != "keep" {
		t.Fatalf("non-directory parent changed: %q, %v", contents, err)
	}
}
