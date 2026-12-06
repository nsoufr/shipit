package daemon

import (
	"bufio"
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func layout(t *testing.T) Config {
	t.Helper()
	root, err := os.MkdirTemp("", "sd-")
	check(t, err)
	t.Cleanup(func() { check(t, os.RemoveAll(root)) })
	root, err = filepath.EvalSymlinks(root)
	check(t, err)
	return Config{DataDir: filepath.Join(root, "data"), RuntimeDir: filepath.Join(root, "run")}
}

func start(t *testing.T, cfg Config) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	result := make(chan error, 1)
	go func() { result <- Run(ctx, cfg) }()
	ready := time.NewTimer(3 * time.Second)
	defer ready.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-result:
			t.Fatalf("daemon exited before startup: %v", err)
		case <-ready.C:
			t.Fatal("daemon did not start")
		case <-tick.C:
			health, err := (Client{RuntimeDir: cfg.RuntimeDir}).Health(ctx)
			if err == nil {
				if health != (Health{Version: 1, Status: "ready"}) {
					t.Fatalf("unexpected health: %+v", health)
				}
				return cancel, result
			}
		}
	}
}

func stopped(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		check(t, err)
	case <-time.After(time.Second):
		t.Fatal("daemon did not stop")
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func wantError(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestLifecycleOwnsStoreAndSocket(t *testing.T) {
	cfg := layout(t)
	client := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := client.Health(t.Context())
	wantError(t, err, ErrUnavailable)

	cancel, result := start(t, cfg)
	for path, mode := range map[string]fs.FileMode{
		cfg.DataDir: 0700, cfg.RuntimeDir: 0700,
		filepath.Join(cfg.DataDir, "shipit.db"):      0600,
		filepath.Join(cfg.RuntimeDir, "shipit.sock"): 0600 | os.ModeSocket,
	} {
		info, err := os.Lstat(path)
		check(t, err)
		if got := info.Mode() & (os.ModeSocket | os.ModePerm); got != mode {
			t.Errorf("%s mode = %v, want %v", filepath.Base(path), got, mode)
		}
	}
	dbPath := filepath.Join(cfg.DataDir, "shipit.db")
	_, err = store.Open(dbPath)
	wantError(t, err, store.ErrLocked)
	wantError(t, Run(t.Context(), cfg), ErrSocketInUse)

	path := filepath.Join(cfg.RuntimeDir, "shipit.sock")
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	check(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("{"))
	check(t, err)
	cancel()
	stopped(t, result)
	_, err = os.Lstat(path)
	wantError(t, err, os.ErrNotExist)
	db, err := store.Open(dbPath)
	check(t, err)
	check(t, db.Close())
}

func TestProtocolRoundTrips(t *testing.T) {
	cfg := layout(t)
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()
	for _, tt := range []struct {
		request string
		want    string
	}{
		{`{"version":1,"method":"health"}` + "\n", `{"version":1,"status":"ready"}` + "\n"},
		{`{"version":3,"method":"health"}` + "\n", `{"version":1,"error":"unsupported_version"}` + "\n"},
		{`{"version":1,"method":"exec"}` + "\n", `{"version":1,"error":"unknown_method"}` + "\n"},
		{`{"version":1,"method":"health","extra":true}` + "\n", `{"version":1,"error":"invalid_request"}` + "\n"},
		{`{"version":1,"version":2,"method":"health"}` + "\n", `{"version":1,"error":"invalid_request"}` + "\n"},
		{`{"Version":1,"method":"health"}` + "\n", `{"version":1,"error":"invalid_request"}` + "\n"},
		{`{"version":1}` + "\n", `{"version":1,"error":"invalid_request"}` + "\n"},
		{"null\n", `{"version":1,"error":"invalid_request"}` + "\n"},
		{"[{\n", `{"version":1,"error":"invalid_request"}` + "\n"},
		{strings.Repeat(" ", 4097), `{"version":1,"error":"invalid_request"}` + "\n"},
	} {
		addr := &net.UnixAddr{Name: filepath.Join(cfg.RuntimeDir, "shipit.sock"), Net: "unix"}
		conn, err := net.DialUnix("unix", nil, addr)
		check(t, err)
		check(t, conn.SetDeadline(time.Now().Add(time.Second)))
		_, err = conn.Write([]byte(tt.request))
		check(t, err)
		response, err := bufio.NewReader(conn).ReadString('\n')
		check(t, err)
		check(t, conn.Close())
		if response != tt.want {
			t.Errorf("response = %q, want %q", response, tt.want)
		}
	}
}

func TestUnsafePathsAndPreservation(t *testing.T) {
	t.Run("relative path", func(t *testing.T) {
		cfg := layout(t)
		cfg.RuntimeDir = "relative"
		wantError(t, Run(t.Context(), cfg), ErrUnsafePath)
		_, err := (Client{RuntimeDir: cfg.RuntimeDir}).Health(t.Context())
		wantError(t, err, ErrUnsafePath)
	})
	t.Run("public directory", func(t *testing.T) {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.RuntimeDir, 0755))
		check(t, os.Chmod(cfg.RuntimeDir, 0755))
		wantError(t, Run(t.Context(), cfg), ErrUnsafePath)
		_, err := (Client{RuntimeDir: cfg.RuntimeDir}).Health(t.Context())
		wantError(t, err, ErrUnsafePath)
	})
	t.Run("directory symlink", func(t *testing.T) {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.DataDir, 0700))
		check(t, os.Symlink(cfg.DataDir, cfg.RuntimeDir))
		wantError(t, Run(t.Context(), cfg), ErrUnsafePath)
	})
	t.Run("socket placeholder", func(t *testing.T) {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.RuntimeDir, 0700))
		path := filepath.Join(cfg.RuntimeDir, "shipit.sock")
		check(t, os.WriteFile(path, []byte("keep"), 0600))
		wantError(t, Run(t.Context(), cfg), ErrUnsafePath)
		_, err := (Client{RuntimeDir: cfg.RuntimeDir}).Health(t.Context())
		wantError(t, err, ErrUnsafePath)
		body, err := os.ReadFile(path)
		check(t, err)
		if string(body) != "keep" {
			t.Fatalf("socket placeholder content = %q", body)
		}
	})
	t.Run("live foreign socket", func(t *testing.T) {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.RuntimeDir, 0700))
		path := filepath.Join(cfg.RuntimeDir, "shipit.sock")
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		check(t, err)
		defer listener.Close()
		wantError(t, Run(t.Context(), cfg), ErrSocketInUse)
		conn, err := net.DialUnix("unix", nil, listener.Addr().(*net.UnixAddr))
		check(t, err)
		check(t, conn.Close())
	})
	t.Run("replacement after listen", func(t *testing.T) {
		cfg := layout(t)
		cancel, result := start(t, cfg)
		path := filepath.Join(cfg.RuntimeDir, "shipit.sock")
		check(t, os.Rename(path, filepath.Join(cfg.RuntimeDir, "moved")))
		check(t, os.WriteFile(path, []byte("replacement"), 0600))
		cancel()
		stopped(t, result)
		body, err := os.ReadFile(path)
		check(t, err)
		if string(body) != "replacement" {
			t.Fatalf("replacement content = %q", body)
		}
	})
	t.Run("live replacement after listen", func(t *testing.T) {
		cfg := layout(t)
		cancel, result := start(t, cfg)
		path := filepath.Join(cfg.RuntimeDir, socketName)
		check(t, os.Rename(path, filepath.Join(cfg.RuntimeDir, "moved")))
		replacement := fixtureListener(t, cfg, 0600)
		cancel()
		stopped(t, result)
		conn, err := net.DialUnix("unix", nil, replacement.Addr().(*net.UnixAddr))
		check(t, err)
		check(t, conn.Close())
	})
}

func TestReservedPathsRejectConflictingDirectoriesWithoutMutation(t *testing.T) {
	for _, reserved := range []struct {
		name      string
		inRuntime bool
	}{
		{"shipit.db", false},
		{"shipit.db.lock", false},
		{"shipit.sock", true},
		{"shipit.lock", true},
	} {
		for _, suffix := range []string{"", "one/two"} {
			base := "data"
			if reserved.inRuntime {
				base = "run"
			}
			for _, conflict := range []string{
				filepath.Join(base, reserved.name, suffix),
				filepath.Join(strings.ToUpper(base), strings.ToUpper(reserved.name), suffix),
			} {
				t.Run(conflict, func(t *testing.T) {
					cfg := layout(t)
					root := filepath.Dir(cfg.DataDir)
					bad := cfg
					if reserved.inRuntime {
						bad.DataDir = filepath.Join(root, conflict)
					} else {
						bad.RuntimeDir = filepath.Join(root, conflict)
					}
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					if err := Run(ctx, bad); !errors.Is(err, ErrUnsafePath) {
						t.Errorf("conflicting paths returned %v, want %v", err, ErrUnsafePath)
					}
					entries, err := os.ReadDir(root)
					check(t, err)
					if len(entries) != 0 {
						t.Errorf("conflicting paths created entries: %v", entries)
					}
					cancelDaemon, result := start(t, cfg)
					cancelDaemon()
					stopped(t, result)
				})
			}
		}
	}
}

func TestReservedPathsAllowOrdinaryDirectoryNesting(t *testing.T) {
	for _, tt := range []struct{ data, runtime string }{
		{"shared", "shared"},
		{"data", "data/run"},
		{"run/data", "run"},
		{"data", "data/shipit.db-other"},
		{"data", "data/shipit.db.lock-other"},
		{"run/shipit.sock-other", "run"},
		{"run/shipit.lock-other", "run"},
		{"data", "data/SHIPIT.DB-other"},
		{"run/SHIPIT.SOCK-other", "run"},
	} {
		t.Run(tt.data+"+"+tt.runtime, func(t *testing.T) {
			root := filepath.Dir(layout(t).DataDir)
			cfg := Config{DataDir: filepath.Join(root, tt.data), RuntimeDir: filepath.Join(root, tt.runtime)}
			cancel, result := start(t, cfg)
			cancel()
			stopped(t, result)
		})
	}
}
