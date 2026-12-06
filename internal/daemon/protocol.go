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

	"github.com/contribyard/shipit/internal/tracking"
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
	Version int            `json:"version"`
	Method  string         `json:"method"`
	Params  jsontext.Value `json:"params,omitempty"`
}

type response struct {
	Version int       `json:"version"`
	Status  string    `json:"status,omitempty"`
	Error   errorCode `json:"error,omitempty"`
	Result  any       `json:"result,omitempty"`
}

// Health checks protocol compatibility and that the daemon is accepting calls.
func (c Client) Health(ctx context.Context) (Health, error) {
	if err := ctx.Err(); err != nil {
		return Health{}, err
	}
	path, err := c.checkedSocketPath()
	if err != nil {
		return Health{}, err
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

func (c Client) checkedSocketPath() (string, error) {
	path, err := socketPath(c.RuntimeDir)
	if err != nil {
		return "", err
	}
	info, err := clientSocket(path, c.RuntimeDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", ErrUnavailable
	case err != nil:
		return "", err
	case info.Mode().Perm() != 0600:
		return "", ErrUnsafePath
	}
	return path, nil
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

func handle(ctx context.Context, conn *net.UnixConn, local *tracking.Local, dataDir string) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	reader := bufio.NewReaderSize(conn, maxFrame)
	frame, err := readRequestFrame(reader)
	reply := response{Version: protocolVersion}
	var r request
	switch {
	case errors.Is(err, ErrRequestTooLarge):
		reply.Error = codeRequestTooLarge
	case err != nil || json.Unmarshal(frame, &r, json.RejectUnknownMembers(true)) != nil || r.Version <= 0 || r.Method == "":
		reply.Error = codeInvalidRequest
	case r.Method == "health" && r.Params != nil:
		reply.Error = codeInvalidRequest
	case r.Version != protocolVersion:
		reply.Error = codeUnsupportedVersion
	case r.Method == "health":
		reply.Status = "ready"
	case isArtifactMethod(r.Method):
		serveArtifact(ctx, conn, reader, local, dataDir, r)
		return
	default:
		reply.Result, reply.Error = dispatchTracking(ctx, local, r)
		_ = writeTrackingReply(conn, reply)
		return
	}
	_ = writeFrame(conn, reply)
}

func readFrame(r io.Reader) ([]byte, error) {
	return bufio.NewReaderSize(r, maxFrame).ReadSlice('\n')
}

func writeFrame(w io.Writer, message any) error {
	return json.MarshalEncode(jsontext.NewEncoder(w), message)
}
