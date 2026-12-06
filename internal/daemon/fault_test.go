package daemon

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestStartFailuresReleaseResources(t *testing.T) {
	t.Run("canceled before readiness notification", func(t *testing.T) {
		cfg := layout(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cfg.OnReady = func(context.Context) error {
			t.Error("canceled startup notified the manager")
			return nil
		}
		check(t, run(ctx, cfg, func(network string, addr *net.UnixAddr) (*net.UnixListener, error) {
			listener, err := net.ListenUnix(network, addr)
			cancel()
			return listener, err
		}))
		_, err := os.Lstat(filepath.Join(cfg.RuntimeDir, socketName))
		wantError(t, err, os.ErrNotExist)
		db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
		check(t, err)
		check(t, db.Close())
	})

	t.Run("canceled before startup", func(t *testing.T) {
		cfg := layout(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		check(t, Run(ctx, cfg))
		_, err := os.Lstat(cfg.RuntimeDir)
		wantError(t, err, os.ErrNotExist)
		_, err = (Client{RuntimeDir: cfg.RuntimeDir}).Health(ctx)
		wantError(t, err, context.Canceled)
	})
	t.Run("malformed data path", func(t *testing.T) {
		cfg := layout(t)
		cfg.DataDir += "/../data"
		wantError(t, Run(t.Context(), cfg), ErrUnsafePath)
	})
	t.Run("long socket path", func(t *testing.T) {
		cfg := layout(t)
		cfg.RuntimeDir = filepath.Join(cfg.RuntimeDir, strings.Repeat("x", maxSocketPath))
		wantError(t, Run(t.Context(), cfg), ErrUnsafePath)
		_, err := os.Lstat(filepath.Dir(cfg.RuntimeDir))
		wantError(t, err, os.ErrNotExist)
	})
	t.Run("create denied", func(t *testing.T) {
		cfg := layout(t)
		parent := filepath.Dir(cfg.RuntimeDir)
		check(t, os.Chmod(parent, 0500))
		defer os.Chmod(parent, 0700)
		wantError(t, Run(t.Context(), cfg), os.ErrPermission)
		cfg.RuntimeDir = filepath.Join(cfg.RuntimeDir, "child")
		wantError(t, Run(t.Context(), cfg), os.ErrPermission)
	})
	t.Run("unsafe data directory releases runtime lock", func(t *testing.T) {
		cfg := layout(t)
		check(t, os.WriteFile(cfg.DataDir, []byte("keep"), 0600))
		wantError(t, Run(t.Context(), cfg), ErrUnsafePath)
		check(t, os.Remove(cfg.DataDir))
		cancel, result := start(t, cfg)
		cancel()
		stopped(t, result)
	})
	t.Run("corrupt store releases runtime lock", func(t *testing.T) {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.DataDir, 0700))
		database := filepath.Join(cfg.DataDir, dbName)
		check(t, os.WriteFile(database, nil, 0600))
		wantError(t, Run(t.Context(), cfg), store.ErrCorrupt)
		check(t, os.Remove(database))
		cancel, result := start(t, cfg)
		cancel()
		stopped(t, result)
	})
	t.Run("lock symlink", func(t *testing.T) {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.RuntimeDir, 0700))
		target := filepath.Join(cfg.RuntimeDir, "target")
		check(t, os.WriteFile(target, []byte("keep"), 0600))
		path := filepath.Join(cfg.RuntimeDir, lockName)
		check(t, os.Symlink(target, path))
		wantError(t, Run(t.Context(), cfg), ErrUnsafePath)
		got, err := os.Readlink(path)
		check(t, err)
		if got != target {
			t.Fatalf("lock path changed to %q", got)
		}
	})
	t.Run("unreadable lock", func(t *testing.T) {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.RuntimeDir, 0700))
		check(t, os.WriteFile(filepath.Join(cfg.RuntimeDir, lockName), nil, 0))
		wantError(t, Run(t.Context(), cfg), os.ErrPermission)
	})
	t.Run("hard-linked lock", func(t *testing.T) {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.RuntimeDir, 0700))
		target := filepath.Join(cfg.RuntimeDir, "target")
		check(t, os.WriteFile(target, []byte("keep"), 0600))
		path := filepath.Join(cfg.RuntimeDir, lockName)
		check(t, os.Link(target, path))
		wantError(t, Run(t.Context(), cfg), ErrUnsafePath)
		got, err := os.ReadFile(path)
		check(t, err)
		if string(got) != "keep" {
			t.Fatalf("lock contents changed to %q", got)
		}
	})
	t.Run("closed lock descriptor", func(t *testing.T) {
		file, err := os.CreateTemp(t.TempDir(), "closed")
		check(t, err)
		check(t, file.Close())
		wantError(t, acquireRuntimeLock(file), os.ErrClosed)
	})
	t.Run("datagram socket", func(t *testing.T) {
		cfg := layout(t)
		check(t, os.Mkdir(cfg.RuntimeDir, 0700))
		path := filepath.Join(cfg.RuntimeDir, socketName)
		conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
		check(t, err)
		defer conn.Close()
		wantError(t, Run(t.Context(), cfg), ErrSocketInUse)
		_, err = os.Lstat(path)
		check(t, err)
	})
	t.Run("bind collision", func(t *testing.T) {
		cfg := layout(t)
		bind := func(network string, addr *net.UnixAddr) (*net.UnixListener, error) {
			check(t, os.WriteFile(addr.Name, []byte("keep"), 0600))
			return net.ListenUnix(network, addr)
		}
		if err := run(t.Context(), cfg, bind); err == nil {
			t.Fatal("bind accepted a file that arrived after the socket probe")
		}
		path := filepath.Join(cfg.RuntimeDir, socketName)
		body, err := os.ReadFile(path)
		check(t, err)
		if string(body) != "keep" {
			t.Fatalf("bind removed replacement: %q", body)
		}
		check(t, os.Remove(path))
		db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
		check(t, err)
		check(t, db.Close())
		cancel, result := start(t, cfg)
		cancel()
		stopped(t, result)
	})
	t.Run("bind followed by replacement", func(t *testing.T) {
		cfg := layout(t)
		var listener *net.UnixListener
		bind := func(network string, addr *net.UnixAddr) (*net.UnixListener, error) {
			var err error
			listener, err = net.ListenUnix(network, addr)
			check(t, err)
			t.Cleanup(func() { _ = listener.Close() })
			check(t, os.Remove(addr.Name))
			check(t, os.WriteFile(addr.Name, []byte("keep"), 0600))
			return listener, nil
		}
		wantError(t, run(t.Context(), cfg, bind), ErrUnsafePath)
		_, err := listener.AcceptUnix()
		wantError(t, err, net.ErrClosed)
		body, err := os.ReadFile(filepath.Join(cfg.RuntimeDir, socketName))
		check(t, err)
		if string(body) != "keep" {
			t.Fatalf("startup removed replacement: %q", body)
		}
	})
	t.Run("serve failure", func(t *testing.T) {
		cfg := layout(t)
		bind := func(network string, addr *net.UnixAddr) (*net.UnixListener, error) {
			listener, err := net.ListenUnix(network, addr)
			check(t, err)
			listener.SetUnlinkOnClose(false)
			check(t, listener.Close())
			return listener, nil
		}
		wantError(t, run(t.Context(), cfg, bind), net.ErrClosed)
		_, err := os.Lstat(filepath.Join(cfg.RuntimeDir, socketName))
		wantError(t, err, os.ErrNotExist)
		db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
		check(t, err)
		check(t, db.Close())
	})
}

func TestSocketCleanupPathErrors(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	listener := fixtureListener(t, cfg, 0600)
	path := listener.Addr().String()
	info, err := os.Lstat(path)
	check(t, err)
	check(t, os.Remove(path))
	check(t, removeSocket(path, info))
	cycle := filepath.Join(cfg.RuntimeDir, "cycle")
	check(t, os.Symlink("cycle", cycle))
	if err := removeSocket(cycle+"/socket", info); err == nil {
		t.Fatal("cleanup concealed a path lookup failure")
	}
}

func TestStartRecoversOwnedStaleSocket(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	listener := fixtureListener(t, cfg, 0700)
	listener.SetUnlinkOnClose(false)
	check(t, listener.Close())
	path := filepath.Join(cfg.RuntimeDir, socketName)
	_, err := os.Lstat(path)
	check(t, err)
	cancel, result := start(t, cfg)
	cancel()
	stopped(t, result)
	_, err = os.Lstat(path)
	wantError(t, err, os.ErrNotExist)
}

func fixtureListener(t *testing.T, cfg Config, mode os.FileMode) *net.UnixListener {
	t.Helper()
	path := filepath.Join(cfg.RuntimeDir, socketName)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	check(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	check(t, listener.SetDeadline(time.Now().Add(3*time.Second)))
	check(t, os.Chmod(path, mode))
	return listener
}

func TestClientRejectsUnsafeSocketMode(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	fixtureListener(t, cfg, 0666)
	_, err := (Client{RuntimeDir: cfg.RuntimeDir}).Health(t.Context())
	wantError(t, err, ErrUnsafePath)
}

func TestClientRejectsInvalidPeerResponses(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		want           error
	}{
		{"malformed JSON", "{\n", ErrProtocol},
		{"wrong version", "{\"version\":2,\"status\":\"ready\"}\n", ErrProtocol},
		{"error instead of health", "{\"version\":1,\"error\":\"unknown_method\"}\n", ErrProtocol},
		{"ambiguous ready", "{\"version\":1,\"status\":\"ready\",\"error\":null}\n", ErrProtocol},
		{"missing status", "{\"version\":1}\n", ErrProtocol},
		{"truncated frame", "{\"version\":1,\"status\":\"ready\"}", ErrProtocol},
		{"overlength frame", strings.Repeat(" ", maxFrame+1), ErrProtocol},
		{"no response", "", ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := layout(t)
			check(t, os.Mkdir(cfg.RuntimeDir, 0700))
			listener := fixtureListener(t, cfg, 0600)
			result := make(chan error, 1)
			go func() {
				conn, err := listener.AcceptUnix()
				if err != nil {
					result <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				frame, err := bufio.NewReader(conn).ReadString('\n')
				if err == nil && frame != "{\"version\":1,\"method\":\"health\"}\n" {
					err = errors.New("unexpected request")
				}
				if err == nil {
					_, err = io.WriteString(conn, tc.response)
				}
				result <- err
			}()
			_, err := (Client{RuntimeDir: cfg.RuntimeDir}).Health(t.Context())
			wantError(t, err, tc.want)
			check(t, <-result)
		})
	}
}

func TestClientCancellationClosesBlockedConnection(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	listener := fixtureListener(t, cfg, 0600)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := (Client{RuntimeDir: cfg.RuntimeDir}).Health(ctx)
		result <- err
	}()
	conn, err := listener.AcceptUnix()
	check(t, err)
	defer conn.Close()
	check(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = bufio.NewReader(conn).ReadString('\n')
	check(t, err)
	cancel()
	select {
	case err := <-result:
		wantError(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("client did not stop waiting for a response after cancellation")
	}
	var next [1]byte
	_, err = conn.Read(next[:])
	wantError(t, err, io.EOF)
}

func TestClientWriteFailure(t *testing.T) {
	client, peer := net.Pipe()
	defer client.Close()
	check(t, peer.Close())
	_, err := exchangeProbe[Health](client, "health")
	wantError(t, err, io.ErrClosedPipe)
}

func TestServerLimitsPartialFrameLifetime(t *testing.T) {
	cfg := layout(t)
	cancel, result := start(t, cfg)
	defer func() { cancel(); stopped(t, result) }()
	addr := &net.UnixAddr{Name: filepath.Join(cfg.RuntimeDir, socketName), Net: "unix"}
	conn, err := net.DialUnix("unix", nil, addr)
	check(t, err)
	defer conn.Close()
	check(t, conn.SetDeadline(time.Now().Add(ioTimeout+time.Second)))
	_, err = io.WriteString(conn, "{")
	check(t, err)
	var next [1]byte
	_, err = conn.Read(next[:])
	wantError(t, err, io.EOF)
	_, err = (Client{RuntimeDir: cfg.RuntimeDir}).Health(t.Context())
	check(t, err)
}

func TestServeCancellationWithAllSlotsOccupied(t *testing.T) {
	cfg := layout(t)
	cancel, result := start(t, cfg)
	defer cancel()
	addr := &net.UnixAddr{Name: filepath.Join(cfg.RuntimeDir, socketName), Net: "unix"}
	for range maxClients {
		conn, err := net.DialUnix("unix", nil, addr)
		check(t, err)
		defer conn.Close()
		_, err = conn.Write([]byte("{"))
		check(t, err)
	}
	queued, err := net.DialUnix("unix", nil, addr)
	check(t, err)
	defer queued.Close()
	check(t, queued.SetDeadline(time.Now().Add(100*time.Millisecond)))
	_, err = io.WriteString(queued, "{\"version\":1,\"method\":\"health\"}\n")
	check(t, err)
	var next [1]byte
	_, err = queued.Read(next[:])
	wantError(t, err, os.ErrDeadlineExceeded)
	cancel()
	stopped(t, result)
}
