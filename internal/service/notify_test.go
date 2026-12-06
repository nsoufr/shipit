package service

import (
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNotifyReadyDatagram(t *testing.T) {
	for _, invalid := range []string{"", "./relative", "/", "@"} {
		assertError(t, NotifyReady(t.Context(), invalid), ErrNotify)
	}
	dir, err := os.MkdirTemp("/tmp", "shipit-notify-")
	must(t, err)
	defer os.RemoveAll(dir)
	addr := filepath.Join(dir, "ready")
	assertError(t, NotifyReady(t.Context(), addr), ErrNotify)

	server, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: addr, Net: "unixgram"})
	must(t, err)
	defer server.Close()
	must(t, server.SetReadDeadline(time.Now().Add(time.Second)))
	must(t, NotifyReady(t.Context(), addr))
	var payload [32]byte
	n, _, err := server.ReadFromUnix(payload[:])
	must(t, err)
	if string(payload[:n]) != "READY=1" {
		t.Fatalf("wrong notify frame: %q", payload[:n])
	}
}
