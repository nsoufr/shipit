package skills

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDirectoryAndBackupPermissions(t *testing.T) {
	opts := skillOptions(t)
	requireOK(t, os.MkdirAll(opts.BackupDir, 0700))
	requireOK(t, os.Chmod(opts.BackupDir, 0500))
	if _, err := openDirectory(filepath.Join(opts.BackupDir, "cannot-create"), true); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("created under read-only directory: %v", err)
	}
	if path, err := retainBackup(opts.BackupDir, "shipit-test", []byte("precious")); path != "" || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("failed backup claims retained path %q: %v", path, err)
	}
}

func TestStageFailuresAndPublicationTruth(t *testing.T) {
	opts := skillOptions(t)
	dir, err := openDirectory(opts.BackupDir, true)
	requireOK(t, err)
	t.Cleanup(func() { _ = dir.Close() })
	diskError := errors.New("synthetic write failure")
	if err := writeStaged(dir, "stage", func(file *os.File) error {
		_, err := file.WriteString("partial")
		requireOK(t, err)
		return diskError
	}); !errors.Is(err, diskError) {
		t.Fatalf("misreported staging error: %v", err)
	}
	assertAbsent(t, filepath.Join(opts.BackupDir, "stage"))
	requireOK(t, writePrivate(dir, skillFile, []byte("old skill")))
	if status, err := publishNew(dir, skillFile, []byte("skill")); status != Conflict || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("fresh publication accepted a foreign entry: %s %v", status, err)
	}
	if status, err := publishSkill(dir, []byte("new skill"), Installed, func(parent int, stage string) error {
		return unix.Linkat(parent, stage, parent, skillFile, 0)
	}); status != Conflict || !errors.Is(err, fs.ErrExist) {
		t.Fatalf("fresh publication clobbered existing entry: %s %v", status, err)
	}
	if string(readFile(t, filepath.Join(opts.BackupDir, skillFile))) != "old skill" {
		t.Fatal("conflict replaced previous skill")
	}

	// Publish the whole file, then lose the handle before the directory
	// acknowledgment. The observed effect is real but durability is uncertain.
	status, err := publishSkill(dir, []byte("committed skill"), Updated, func(parent int, stage string) error {
		if err := unix.Renameat(parent, stage, parent, skillFile); err != nil {
			return err
		}
		return dir.Close()
	})
	if status != Uncertain || err == nil || string(readFile(t, filepath.Join(opts.BackupDir, skillFile))) != "committed skill" {
		t.Fatalf("lost acknowledgment claimed success or rolled back: %s %v", status, err)
	}
	if status, err := publishSkill(dir, []byte("again"), Updated, nil); status != Failed || err == nil {
		t.Fatalf("closed stage: %s %v", status, err)
	}
	if _, err := readSkillFile(dir, true); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("closed skill read: %v", err)
	}
	if _, err := readSkillContent(bytes.NewReader(bytes.Repeat([]byte("x"), maxInstalled+1)), maxInstalled); !errors.Is(err, errUnsafe) {
		t.Fatalf("oversized read after stat: %v", err)
	}
}

func TestManagedReplacementRechecksBytesAndDirectory(t *testing.T) {
	for _, scenario := range []string{"canceled", "changed", "missing skill", "missing directory", "replaced directory"} {
		t.Run(scenario, func(t *testing.T) {
			opts := skillOptions(t)
			base := opts.Overrides[Codex].SkillsDir
			const name = "shipit-test"
			path := filepath.Join(base, name, skillFile)
			old := []byte("recorded previous version")
			expected := path
			expectedContent := old
			writeFile(t, path, old, 0600)
			root, err := openDirectory(base, false)
			requireOK(t, err)
			defer root.Close()
			dir, err := openChild(root, name)
			requireOK(t, err)
			defer dir.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantErr := errChanged
			wantStatus := Conflict
			switch scenario {
			case "canceled":
				cancel()
				wantErr = context.Canceled
				wantStatus = Failed
			case "changed":
				expectedContent = []byte("edit after backup")
				writeFile(t, path, expectedContent, 0600)
			case "missing skill":
				expected = filepath.Join(base, "moved-file")
				requireOK(t, os.Rename(path, expected))
				wantErr = fs.ErrNotExist
			case "missing directory", "replaced directory":
				expected = filepath.Join(base, "moved-dir", skillFile)
				requireOK(t, os.Rename(filepath.Dir(path), filepath.Dir(expected)))
				if scenario == "replaced directory" {
					writeFile(t, path, []byte("new owner's file"), 0600)
				} else {
					wantErr = fs.ErrNotExist
				}
			}
			status, err := publishUpdate(ctx, root, dir, name, old, []byte("updated"))
			if status != wantStatus || !errors.Is(err, wantErr) {
				t.Fatalf("publication for %s: %s %v", scenario, status, err)
			}
			if found := readFile(t, expected); !bytes.Equal(found, expectedContent) {
				t.Fatalf("edited or displaced bytes were lost: %q", found)
			}
			if scenario == "replaced directory" && string(readFile(t, path)) != "new owner's file" {
				t.Fatal("replaced a concurrently published file")
			}
		})
	}
}
