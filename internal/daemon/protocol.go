package daemon

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"net"
	"time"
)

const (
	protocolVersion = 1
	maxFrame        = 4096
)

var (
	ErrUnavailable = errors.New("daemon unavailable")
	ErrProtocol    = errors.New("invalid daemon protocol response")
)

// Client sends typed requests to the private Unix socket in RuntimeDir.
type Client struct {
	RuntimeDir string
}

// Health identifies a daemon that is ready to accept requests.
type Health struct {
	Version int    `json:"version"`
	Status  string `json:"status"`
}

type request struct {
	Version int    `json:"version"`
	Method  string `json:"method"`
}

type response struct {
	Version int    `json:"version"`
	Status  string `json:"status,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Health checks protocol compatibility and that the daemon is accepting calls.
func (c Client) Health(ctx context.Context) (Health, error) {
	if err := ctx.Err(); err != nil {
		return Health{}, err
	}
	path, err := socketPath(c.RuntimeDir)
	if err != nil {
		return Health{}, err
	}
	info, err := clientSocket(path, c.RuntimeDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Health{}, ErrUnavailable
	case err != nil:
		return Health{}, err
	case info.Mode().Perm() != 0600:
		return Health{}, ErrUnsafePath
	}
	reply, err := callHealth(ctx, path)
	switch {
	case ctx.Err() != nil:
		return Health{}, ctx.Err()
	case errors.Is(err, ErrProtocol):
		return Health{}, ErrProtocol
	case err != nil:
		return Health{}, errors.Join(ErrUnavailable, err)
	case reply.Version != protocolVersion || reply.Status != "ready":
		return Health{}, ErrProtocol
	}
	return reply, nil
}

func clientSocket(path, dir string) (fs.FileInfo, error) {
	if err := ownedDirectory(dir, false, true); err != nil {
		return nil, err
	}
	return socketInfo(path)
}

func callHealth(ctx context.Context, path string) (Health, error) {
	dialer := net.Dialer{Timeout: ioTimeout}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return Health{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	return exchangeHealth(conn)
}

func exchangeHealth(conn io.ReadWriter) (Health, error) {
	if err := writeFrame(conn, request{Version: protocolVersion, Method: "health"}); err != nil {
		return Health{}, err
	}
	frame, err := readFrame(conn)
	switch {
	case errors.Is(err, bufio.ErrBufferFull), errors.Is(err, io.EOF) && len(frame) != 0:
		return Health{}, ErrProtocol
	case err != nil:
		return Health{}, err
	}
	var reply Health
	if json.Unmarshal(frame, &reply, json.RejectUnknownMembers(true)) != nil {
		return Health{}, ErrProtocol
	}
	return reply, nil
}

func handle(ctx context.Context, conn *net.UnixConn) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	frame, err := readFrame(conn)
	reply := response{Version: protocolVersion}
	var r request
	switch {
	case err != nil || json.Unmarshal(frame, &r, json.RejectUnknownMembers(true)) != nil || r.Version <= 0 || r.Method == "":
		reply.Error = "invalid_request"
	case r.Version != protocolVersion:
		reply.Error = "unsupported_version"
	case r.Method != "health":
		reply.Error = "unknown_method"
	default:
		reply.Status = "ready"
	}
	_ = writeFrame(conn, reply)
}

func readFrame(r io.Reader) ([]byte, error) {
	return bufio.NewReaderSize(r, maxFrame).ReadSlice('\n')
}

func writeFrame(w io.Writer, message any) error {
	return json.MarshalEncode(jsontext.NewEncoder(w), message)
}
