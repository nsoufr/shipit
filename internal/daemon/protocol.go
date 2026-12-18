package daemon

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

const (
	protocolVersion = 1
	maxFrame        = 4096
	identityMethod  = "service.identity"
)

var (
	ErrUnavailable = errors.New("daemon unavailable")
	ErrProtocol    = errors.New("invalid daemon protocol response")
	// ErrSocketMode applies only after the runtime directory and socket ownership checks pass.
	ErrSocketMode = fmt.Errorf("%w: expected socket mode 0600", ErrUnsafePath)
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

// Identity ties a fresh connection to a ready, managed daemon instance.
type Identity struct {
	Version int    `json:"version"`
	PID     int    `json:"pid"`
	ID      string `json:"id"`
}

func ValidServiceIdentity(id string) bool {
	return len(id) == 64 && !strings.ContainsFunc(id, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f')
	})
}

type request struct {
	Version    int            `json:"version"`
	Method     string         `json:"method"`
	Params     jsontext.Value `json:"params,omitempty"`
	flowRun    tracking.RunID
	Credential string `json:"credential,omitempty"`
}

type response struct {
	Version int       `json:"version"`
	Status  string    `json:"status,omitempty"`
	Error   errorCode `json:"error,omitempty"`
	Result  any       `json:"result,omitempty"`
}

// Health checks protocol compatibility and that the daemon is accepting calls.
func (c Client) Health(ctx context.Context) (Health, error) {
	reply, err := probe[Health](ctx, c, "health")
	if err != nil {
		return Health{}, err
	}
	if reply.Version != protocolVersion || reply.Status != "ready" {
		return Health{}, ErrProtocol
	}
	return reply, nil
}

// ServiceIdentity checks the managed daemon on a fresh socket connection.
func (c Client) ServiceIdentity(ctx context.Context) (Identity, error) {
	reply, err := probe[Identity](ctx, c, identityMethod)
	if err != nil {
		return Identity{}, err
	}
	if reply.Version != protocolVersion || reply.PID <= 1 || !ValidServiceIdentity(reply.ID) {
		return Identity{}, ErrProtocol
	}
	return reply, nil
}

func probe[T any](ctx context.Context, c Client, method string) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	path, err := c.checkedSocketPath()
	if err != nil {
		return zero, err
	}
	reply, err := callProbe[T](ctx, path, method)
	switch {
	case ctx.Err() != nil:
		return zero, ctx.Err()
	case errors.Is(err, ErrProtocol):
		return zero, ErrProtocol
	case err != nil:
		return zero, errors.Join(ErrUnavailable, err)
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
		return "", ErrSocketMode
	}
	return path, nil
}

func clientSocket(path, dir string) (fs.FileInfo, error) {
	if err := ownedDirectory(dir, false, true); err != nil {
		return nil, err
	}
	return socketInfo(path)
}

func callProbe[T any](ctx context.Context, path, method string) (T, error) {
	dialer := net.Dialer{Timeout: ioTimeout}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		var zero T
		return zero, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(ioTimeout))
	return exchangeProbe[T](conn, method)
}

func exchangeProbe[T any](conn io.ReadWriter, method string) (T, error) {
	var reply T
	if err := writeFrame(conn, request{Version: protocolVersion, Method: method}); err != nil {
		return reply, err
	}
	frame, err := readFrame(conn)
	switch {
	case errors.Is(err, bufio.ErrBufferFull), errors.Is(err, io.EOF) && len(frame) != 0:
		return reply, ErrProtocol
	case err != nil:
		return reply, err
	}
	if json.Unmarshal(frame, &reply, json.RejectUnknownMembers(true)) != nil {
		var zero T
		return zero, ErrProtocol
	}
	return reply, nil
}

// handle serves one request. release gives the connection's request slot
// back early; a held change wait uses it.
func handle(ctx context.Context, conn *net.UnixConn, resources *Resources, cfg Config, nativeSlots chan struct{}, release func()) {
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
	case (r.Method == "health" || r.Method == identityMethod) && r.Params != nil:
		reply.Error = codeInvalidRequest
	case r.Version != protocolVersion:
		reply.Error = codeUnsupportedVersion
	case r.Credential != "" && !resources.flowCredentials.allows(&r):
		reply.Error = codeFlowDenied
		_ = writeTrackingReply(conn, reply, trackingResponseLimit(r.Method))
		return
	case r.Method == "health":
		reply.Status = "ready"
	case r.Method == identityMethod && cfg.ServiceID != "":
		_ = writeFrame(conn, Identity{Version: protocolVersion, PID: os.Getpid(), ID: cfg.ServiceID})
		return
	case r.Method == sessionOpen:
		serveNativeOpen(ctx, conn, reader, resources, cfg, nativeSlots, r)
		return
	case r.Method == changeWaitMethod:
		serveChangeWait(ctx, conn, reader, resources, r, release)
		return
	case isTodoistAuthMethod(r.Method) && resources.todoistAuth != nil:
		_ = conn.SetDeadline(time.Now().Add(todoistAuthRPCBudget))
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			// The client sends a single request. A closed socket cancels
			// in-progress registration or account verification.
			_, _ = reader.ReadByte()
			cancel()
		}()
		reply.Result, reply.Error = dispatchTodoistAuth(ctx, resources.todoistAuth, r)
		_ = writeTrackingReply(conn, reply, trackingResponseLimit(r.Method))
		return
	case isTodoistMethod(r.Method) && resources.todoist != nil:
		reply.Result, reply.Error = dispatchTodoist(ctx, resources.todoist, cfg, r)
		_ = writeTrackingReply(conn, reply, trackingResponseLimit(r.Method))
		return
	case r.Method == projectOnboard:
		reply.Result, reply.Error = dispatchOnboarding(ctx, resources.local, cfg, r)
		_ = writeTrackingReply(conn, reply, trackingResponseLimit(r.Method))
		return
	case (r.Method == phaseRunMethod || r.Method == phaseTriggerMethod || r.Method == scriptRestartMethod || r.Method == watchersRunMethod) &&
		resources.phaseRuns != nil:
		reply.Result, reply.Error = resources.phaseRuns.dispatch(ctx, r)
		_ = writeTrackingReply(conn, reply, trackingResponseLimit(r.Method))
		return
	case isArtifactMethod(r.Method):
		serveArtifact(ctx, conn, reader, resources.local, cfg.DataDir, r)
		return
	default:
		reply.Result, reply.Error = dispatchTracking(ctx, resources.local, r, cfg)
		_ = writeTrackingReply(conn, reply, trackingResponseLimit(r.Method))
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
