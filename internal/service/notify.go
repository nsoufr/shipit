package service

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"
)

// NotifyReady sends readiness from the daemon's main process. systemd
// associates the datagram with the unit using the sender's credentials.
func NotifyReady(ctx context.Context, address string) error {
	if !(strings.HasPrefix(address, "/") || strings.HasPrefix(address, "@")) || len(address) < 2 {
		return ErrNotify
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unixgram", address)
	if err != nil {
		return errors.Join(ErrNotify, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if _, err := conn.Write([]byte("READY=1")); err != nil {
		return errors.Join(ErrNotify, err)
	}
	return nil
}
