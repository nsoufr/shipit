package service

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func assertError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("want %v, got %v", want, err)
	}
}

func TestUnitDirectorySelection(t *testing.T) {
	home := func() (string, error) { return "/example-home", nil }
	for _, tc := range []struct {
		explicit, xdg, want string
	}{
		{"/manager path", "/ignored", "/manager path"},
		{"", "/example-xdg", "/example-xdg/systemd/user"},
		{"", "relative", "/example-home/.config/systemd/user"},
	} {
		got, err := unitDir(tc.explicit, tc.xdg, home)
		if err != nil || got != tc.want {
			t.Fatalf("unit directory %q %v, want %q", got, err, tc.want)
		}
	}
	for _, path := range []string{"relative", "/", "/x/../user", "/user\n", "/\xff"} {
		_, err := unitDir(path, "", home)
		assertError(t, err, ErrPath)
	}
	_, err := unitDir("", "", func() (string, error) { return "", fs.ErrNotExist })
	assertError(t, err, ErrPath)
	assertError(t, Available("freebsd"), ErrUnsupported)
	must(t, Available("darwin"))
	must(t, Available("linux"))
}

func fixedPaths(root string) DaemonPaths {
	return DaemonPaths{Executable: filepath.Join(root, "shipit"), ConfigDir: filepath.Join(root, "config"),
		DataDir: filepath.Join(root, "data"), RuntimeDir: filepath.Join(root, "runtime")}
}

func TestRenderUnitPathRestrictions(t *testing.T) {
	paths := fixedPaths(t.TempDir())
	for _, invalid := range []string{"relative", "/nul\x00", "/\xff", "/" + strings.Repeat("x", maxUnit)} {
		bad := paths
		bad.ConfigDir = invalid
		_, err := renderUnit(bad)
		assertError(t, err, ErrPath)
	}
	for _, invalid := range []string{"'/", "\"/", "\\/", "*/", "?/", "[/", "\n/", "\x7f/"} {
		bad := paths
		bad.Executable += invalid
		_, err := renderUnit(bad)
		assertError(t, err, ErrExecutable)
	}
}

func TestRenderSupplementaryNoncharacters(t *testing.T) {
	paths := fixedPaths("/test")
	paths.Executable += " \U0001fffd $%"
	paths.ConfigDir += "\U0001ffff\U0010fffe\U0010ffff\n"
	paths.DataDir += "\ufdd0\ufdef\ufffe\uffff\U0001fffd"
	paths.RuntimeDir += `\U0001fffe` + "\U0001fffe\"%n"
	unit, err := renderUnit(paths)
	must(t, err)
	want := `ExecStart=":/test/shipit \U0001fffd $%%" --config-dir "/test/config\xf0\x9f\xbf\xbf\xf4\x8f\xbf\xbe\xf4\x8f\xbf\xbf\n" --data-dir "/test/data\ufdd0\ufdef\ufffe\uffff\U0001fffd" --runtime-dir "/test/runtime\\U0001fffe\xf0\x9f\xbf\xbe\"%%n" daemon --systemd-notify`
	for line := range strings.SplitSeq(string(unit), "\n") {
		if strings.HasPrefix(line, "ExecStart=") {
			if line != want {
				t.Fatalf("ExecStart = %s, want %s", line, want)
			}
			return
		}
	}
	t.Fatal("missing ExecStart")
}

func TestExecutableUnicodeNoncharacters(t *testing.T) {
	paths := fixedPaths("/test")
	for r := '\ufdd0'; r <= '\ufdef'; r++ {
		bad := paths
		bad.Executable += string(r)
		_, err := renderUnit(bad)
		if !errors.Is(err, ErrExecutable) {
			t.Errorf("executable containing %U: want executable error, got %v", r, err)
		}
	}
	for plane := rune(0); plane <= 16; plane++ {
		for _, low := range []rune{0xfffe, 0xffff} {
			r := plane<<16 | low
			bad := paths
			bad.Executable += string(r)
			_, err := renderUnit(bad)
			if !errors.Is(err, ErrExecutable) {
				t.Errorf("executable containing %U: want executable error, got %v", r, err)
			}
		}
		control := paths
		control.Executable += string(plane<<16 | 0xfffd)
		if _, err := renderUnit(control); err != nil {
			t.Errorf("executable containing %U: %v", plane<<16|0xfffd, err)
		}
	}
	paths.Executable += " \ufdcf\ufdf0\u0085\u00a0\u200b\ufeff ñ 漢字 🦊 %n ${LITERAL}"
	_, err := renderUnit(paths)
	must(t, err)
}

func TestPublishUnitExclusive(t *testing.T) {
	root := canonicalTestDir(t)
	dir := filepath.Join(root, "systemd", "user")
	path := filepath.Join(dir, unitName)
	content, err := renderUnit(fixedPaths(root))
	must(t, err)
	absent, err := readUnit(path)
	if err != nil || absent != nil {
		t.Fatalf("missing directory read: %q %v", absent, err)
	}
	published, err := publishUnit(t.Context(), path, content, writeUnitStage)
	if !published || err != nil {
		t.Fatalf("publishing unit: %v %v", published, err)
	}
	got, err := readUnit(path)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("read published unit: %q %v", got, err)
	}
	published, err = publishUnit(t.Context(), path, []byte("different"), writeUnitStage)
	if published || !errors.Is(err, ErrConflict) {
		t.Fatalf("replaced existing unit: %v %v", published, err)
	}
	files, err := os.ReadDir(dir)
	must(t, err)
	if len(files) != 1 || files[0].Name() != unitName {
		t.Fatalf("staging files remained: %v", files)
	}
	must(t, os.Remove(path))
	absent, err = readUnit(path)
	if err != nil || absent != nil {
		t.Fatalf("missing unit read: %q %v", absent, err)
	}
}

func canonicalTestDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	return dir
}

func TestUnsafeUnitPaths(t *testing.T) {
	root := canonicalTestDir(t)
	dir := filepath.Join(root, "unit-dir")
	path := filepath.Join(dir, unitName)
	must(t, os.Mkdir(dir, 0700))
	content, err := renderUnit(fixedPaths(root))
	must(t, err)

	t.Run("symlink unit", func(t *testing.T) {
		target := filepath.Join(root, "unrelated")
		must(t, os.WriteFile(target, content, 0600))
		must(t, os.Symlink(target, path))
		defer os.Remove(path)
		_, err := readUnit(path)
		assertError(t, err, ErrConflict)
	})

	t.Run("hardlinked unit", func(t *testing.T) {
		must(t, os.Link(filepath.Join(root, "unrelated"), path))
		defer os.Remove(path)
		_, err := readUnit(path)
		assertError(t, err, ErrConflict)
	})

	t.Run("unsafe file mode", func(t *testing.T) {
		must(t, os.WriteFile(path, content, 0666))
		must(t, os.Chmod(path, 0666))
		defer os.Remove(path)
		_, err := readUnit(path)
		assertError(t, err, ErrConflict)
	})

	t.Run("unexpected file kind", func(t *testing.T) {
		must(t, unix.Mkfifo(path, 0600))
		defer os.Remove(path)
		_, err := readUnit(path)
		assertError(t, err, ErrConflict)
	})

	t.Run("oversized file", func(t *testing.T) {
		must(t, os.WriteFile(path, bytes.Repeat([]byte("x"), maxUnit+1), 0600))
		defer os.Remove(path)
		_, err := readUnit(path)
		assertError(t, err, ErrConflict)
	})

	t.Run("unsafe ancestor", func(t *testing.T) {
		must(t, os.Chmod(dir, 0777))
		defer os.Chmod(dir, 0700)
		_, err := readUnit(path)
		assertError(t, err, ErrPath)
		_, err = publishUnit(t.Context(), filepath.Join(dir, "nested", unitName), content, writeUnitStage)
		assertError(t, err, ErrUnitFile)
		if _, err := os.Stat(filepath.Join(dir, "nested")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("publication created a directory below unsafe ancestor: %v", err)
		}
	})

	t.Run("sticky directory cannot hold unit directly", func(t *testing.T) {
		must(t, os.Chmod(dir, 0777|os.ModeSticky))
		defer os.Chmod(dir, 0700)
		_, err := readUnit(path)
		assertError(t, err, ErrPath)
	})

	t.Run("symlink ancestor", func(t *testing.T) {
		link := filepath.Join(root, "link")
		must(t, os.Symlink(dir, link))
		_, err := readUnit(filepath.Join(link, unitName))
		assertError(t, err, ErrPath)
	})
}

func TestUnitOpenAndStageErrors(t *testing.T) {
	root := canonicalTestDir(t)
	path := filepath.Join(root, unitName)
	content, err := renderUnit(fixedPaths(root))
	must(t, err)
	must(t, os.WriteFile(path, content, 0600))

	file, err := os.OpenFile(path, os.O_WRONLY, 0600)
	must(t, err)
	_, err = readManagedUnit(file)
	assertError(t, err, unix.EBADF)
	must(t, file.Close())
	_, err = readManagedUnit(file)
	assertError(t, err, fs.ErrClosed)
	assertError(t, writeUnitStage(file, content), fs.ErrClosed)

	file, err = os.Open(path)
	must(t, err)
	assertError(t, writeUnitStage(file, content), unix.EBADF)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	published, err := publishUnit(ctx, path, content, writeUnitStage)
	if published || !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled publication: %v %v", published, err)
	}
}

func TestUnitPublicationFaults(t *testing.T) {
	root := canonicalTestDir(t)
	path := filepath.Join(root, unitName)
	content, err := renderUnit(fixedPaths(root))
	must(t, err)

	t.Run("cannot traverse directory", func(t *testing.T) {
		dir := filepath.Join(root, "inaccessible")
		must(t, os.Mkdir(dir, 0600))
		defer os.Chmod(dir, 0700)
		_, err := readUnit(filepath.Join(dir, unitName))
		assertError(t, err, unix.EACCES)
	})

	t.Run("cannot create stage or child", func(t *testing.T) {
		dir := filepath.Join(root, "read-only")
		must(t, os.Mkdir(dir, 0500))
		defer os.Chmod(dir, 0700)
		for _, target := range []string{filepath.Join(dir, unitName), filepath.Join(dir, "missing", unitName)} {
			published, err := publishUnit(t.Context(), target, content, writeUnitStage)
			if published {
				t.Fatalf("published file under read-only directory: %s", target)
			}
			assertError(t, err, unix.EACCES)
		}
	})

	t.Run("exclusive link error", func(t *testing.T) {
		published, err := publishUnit(t.Context(), filepath.Join(root, strings.Repeat("x", 300)), content, writeUnitStage)
		if published {
			t.Fatal("published unit with invalid filename")
		}
		assertError(t, err, unix.ENAMETOOLONG)
	})

	t.Run("canceled after writing stage", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		published, err := publishUnit(ctx, path, content, func(stage *os.File, data []byte) error {
			err := writeUnitStage(stage, data)
			cancel()
			return err
		})
		if published {
			t.Fatal("published file after staging was canceled")
		}
		assertError(t, err, context.Canceled)
		names, err := filepath.Glob(filepath.Join(root, ".shipit-unit-*"))
		must(t, err)
		if len(names) != 0 {
			t.Fatalf("canceled publication left staging files: %v", names)
		}
	})

	t.Run("staging error and cleanup failure", func(t *testing.T) {
		var stageName string
		published, err := publishUnit(t.Context(), path, content, func(stage *os.File, _ []byte) error {
			stageName = stage.Name()
			must(t, stage.Close())
			must(t, os.Remove(stageName))
			must(t, os.Mkdir(stageName, 0700))
			must(t, os.WriteFile(filepath.Join(stageName, "unrelated"), nil, 0600))
			return unix.ENOSPC
		})
		if published {
			t.Fatal("published unit after write failure")
		}
		assertError(t, err, ErrUnitFile)
		assertError(t, err, unix.ENOSPC)
		assertError(t, err, unix.ENOTEMPTY)
		if _, err := os.Stat(filepath.Join(stageName, "unrelated")); err != nil {
			t.Fatalf("stage cleanup removed unrelated replacement: %v", err)
		}
	})
}
