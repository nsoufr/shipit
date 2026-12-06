package service

import (
	"errors"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestAbstractNotificationCredentials(t *testing.T) {
	address := "@shipit-ready-test-" + strconv.Itoa(os.Getpid())
	receiver, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Net: "unixgram", Name: address})
	must(t, err)
	defer receiver.Close()
	raw, err := receiver.SyscallConn()
	must(t, err)
	var setErr error
	must(t, raw.Control(func(fd uintptr) {
		setErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PASSCRED, 1)
	}))
	must(t, setErr)
	must(t, receiver.SetReadDeadline(time.Now().Add(time.Second)))
	must(t, NotifyReady(t.Context(), address))
	payload := make([]byte, 32)
	control := make([]byte, unix.CmsgSpace(unix.SizeofUcred))
	n, ctlLen, _, _, err := receiver.ReadMsgUnix(payload, control)
	must(t, err)
	messages, err := unix.ParseSocketControlMessage(control[:ctlLen])
	must(t, err)
	if string(payload[:n]) != "READY=1" || len(messages) != 1 {
		t.Fatalf("bad notification message: %q %v", payload[:n], messages)
	}
	creds, err := unix.ParseUnixCredentials(&messages[0])
	must(t, err)
	if int(creds.Pid) != os.Getpid() || int(creds.Uid) != os.Geteuid() {
		t.Fatalf("notification sender was not the calling process: %+v", creds)
	}
}

func TestNotificationBoundOnFullQueue(t *testing.T) {
	address := "@shipit-ready-full-" + strconv.Itoa(os.Getpid())
	receiver, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Net: "unixgram", Name: address})
	must(t, err)
	defer receiver.Close()
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	must(t, err)
	defer unix.Close(fd)
	peer := &unix.SockaddrUnix{Name: address}
	full := false
	for i := 0; i < 4096; i++ {
		err := unix.Sendto(fd, []byte("occupied"), unix.MSG_DONTWAIT, peer)
		if errors.Is(err, unix.EAGAIN) {
			full = true
			break
		}
		must(t, err)
	}
	if !full {
		t.Fatal("failed to saturate the isolated notification queue")
	}
	begin := time.Now()
	assertError(t, NotifyReady(t.Context(), address), ErrNotify)
	if elapsed := time.Since(begin); elapsed < 800*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("full notification queue did not honor the send budget: %v", elapsed)
	}
}
