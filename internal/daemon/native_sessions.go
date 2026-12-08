package daemon

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const (
	sessionOpen                  = "session.open"
	sessionStatus                = "session.status"
	sessionTerminal         byte = 'T'
	sessionReply            byte = 'R'
	sessionHandshakeTimeout      = 12 * time.Second
	maxNativeClients             = 4
)

var (
	ErrNativeTerminal = errors.New("interactive terminal could not be opened or transferred")
	ErrNativeReply    = errors.New("native session result unknown; inspect session status before reopening")
	ErrNativeClients  = errors.New("too many open Shipit native terminals")
)

type nativeSessionRequest struct {
	taskScope
	RunID    tracking.RunID             `json:"run_id,omitempty"`
	Terminal string                     `json:"terminal"`
	Rows     uint16                     `json:"rows"`
	Cols     uint16                     `json:"cols"`
	Review   *tracking.NativeOpenReview `json:"review,omitempty"`
}

func (r nativeSessionRequest) validRequest() bool {
	return r.valid() && (r.RunID == "" || r.RunID.Valid()) &&
		harness.ValidTerminal(r.Terminal) && r.Rows != 0 && r.Cols != 0 &&
		(r.Review == nil || r.RunID.Valid() && r.Review.Valid())
}

var nativeRemoteErrors = map[errorCode]error{
	codeInvalidRequest:         ErrInvalidRequest,
	"session_missing":          tracking.ErrNativeMissing,
	"session_ambiguous":        tracking.ErrNativeAmbiguous,
	"session_unsupported":      tracking.ErrNativeUnsupported,
	"session_invalid":          tracking.ErrNativeInvalid,
	"session_workspace":        tracking.ErrNativeWorkspace,
	"session_busy":             tracking.ErrNativeBusy,
	"session_cli_unavailable":  harness.ErrNativeUnavailable,
	"session_cli_incompatible": harness.ErrNativeIncompatible,
	"session_terminal":         ErrNativeTerminal,
	"session_client_limit":     ErrNativeClients,
}

func nativeResponse(result any, err error) response {
	for code, meaning := range nativeRemoteErrors {
		if errors.Is(err, meaning) {
			return response{Version: protocolVersion, Error: code}
		}
	}
	result, code := resultOrError(result, err)
	return response{Version: protocolVersion, Result: result, Error: code}
}

// NativeStatus reports candidate batch runs and the task's most recent handoff.
func (c Client) NativeStatus(ctx context.Context, owner project.ID, task tracking.TaskID) (tracking.NativeStatus, error) {
	p := taskScope{projectScope{owner}, task}
	if !p.valid() {
		return tracking.NativeStatus{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, sessionStatus, p, func(s tracking.NativeStatus) bool {
		return s.Valid() && s.ProjectID == owner && s.TaskID == task
	}, false)
}

// OpenNativeSession keeps its single connection alive until the local launch
// owner reports the result. attach gets the master only for this call. done
// closes when the final daemon frame arrives or the connection is interrupted.
func (c Client) OpenNativeSession(ctx context.Context, owner project.ID, task tracking.TaskID, run tracking.RunID,
	terminal string, rows, cols uint16, attach func(*os.File, <-chan struct{}) error) (tracking.NativeSession, error) {
	return c.OpenReviewedNativeSession(ctx, owner, task, run, terminal, rows, cols, attach, nil)
}

// OpenReviewedNativeSession uses the same single-owner protocol with an optional displayed-subject fence.
func (c Client) OpenReviewedNativeSession(ctx context.Context, owner project.ID, task tracking.TaskID, run tracking.RunID,
	terminal string, rows, cols uint16, attach func(*os.File, <-chan struct{}) error, review *tracking.NativeOpenReview) (tracking.NativeSession, error) {
	var zero tracking.NativeSession
	p := nativeSessionRequest{taskScope{projectScope{owner}, task}, run, terminal, rows, cols, review}
	if !p.validRequest() || attach == nil {
		return zero, tracking.ErrInvalid
	}
	conn, err := c.dialTracking(ctx)
	if err != nil {
		return zero, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(sessionHandshakeTimeout))
	master, err := requestNativeControl(ctx, conn, p)
	if err != nil {
		return zero, nativeReplyError(ctx, err)
	}

	readResult := func() (tracking.NativeSession, error) {
		return readTrackingResult(ctx, bufio.NewReaderSize(conn, maxFrame), sessionOpen, func(s tracking.NativeSession) bool {
			return s.Valid() && s.ProjectID == owner && s.TaskID == task && (run == "" || s.RunID == run) &&
				(master == nil && s.State == tracking.NativeStartFailed ||
					master != nil && (s.State == tracking.NativeExited || s.State == tracking.NativeUncertain))
		}, true)
	}
	if master == nil {
		session, err := readResult()
		return session, nativeReplyError(ctx, err)
	}
	defer master.Close()
	_ = conn.SetDeadline(time.Time{})
	done := make(chan struct{})
	var session tracking.NativeSession
	go func() {
		defer close(done)
		session, err = readResult()
	}()
	if terminalErr := attach(master, done); terminalErr != nil {
		return zero, nativeReplyError(ctx, errors.Join(ErrUncertainWrite, terminalErr))
	}
	<-done
	return session, nativeReplyError(ctx, err)
}

func requestNativeControl(ctx context.Context, conn *net.UnixConn, p nativeSessionRequest) (*os.File, error) {
	frame, err := trackingRequest(sessionOpen, p)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if written, err := conn.Write(frame); err != nil {
		// Only a complete frame can dispatch a launch.
		return nil, trackingTransportError(ctx, err, written == len(frame))
	}
	return readNativeControl(conn)
}

func nativeReplyError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, ErrUncertainWrite), errors.Is(err, ErrProtocol), errors.Is(err, io.EOF):
		if cause := ctx.Err(); cause != nil {
			return errors.Join(ErrNativeReply, cause)
		}
		return ErrNativeReply
	default:
		return err
	}
}

// Read exactly one stream byte, so framing and rights cannot get separated
// by normal buffered reads. Reject extra or truncated ancillary data and close
// every descriptor the kernel delivered on malformed responses.
func readNativeControl(conn *net.UnixConn) (*os.File, error) {
	var control [1]byte
	oob := make([]byte, unix.CmsgSpace(4*16))
	n, used, flags, _, err := conn.ReadMsgUnix(control[:], oob)
	if err != nil {
		return nil, errors.Join(ErrUncertainWrite, err)
	}
	rights, err := nativeRights(oob[:used])
	valid := err == nil && n == 1 && flags&(unix.MSG_CTRUNC|unix.MSG_TRUNC) == 0
	if valid && control[0] == sessionReply && len(rights) == 0 {
		return nil, nil
	}
	if valid && control[0] == sessionTerminal && len(rights) == 1 {
		if err := unix.SetNonblock(rights[0], true); err == nil {
			return os.NewFile(uintptr(rights[0]), "shipit native terminal"), nil
		}
	}
	for _, fd := range rights {
		_ = unix.Close(fd)
	}
	return nil, ErrProtocol
}

func nativeRights(oob []byte) ([]int, error) {
	var rights []int
	messages, err := unix.ParseSocketControlMessage(oob)
	for _, message := range messages {
		fds, parseErr := unix.ParseUnixRights(&message)
		for _, fd := range fds {
			unix.CloseOnExec(fd)
			rights = append(rights, fd)
		}
		err = errors.Join(err, parseErr)
	}
	return rights, err
}

func serveNativeOpen(ctx context.Context, conn *net.UnixConn, reader *bufio.Reader, resources *Resources,
	cfg Config, slots chan struct{}, req request) {
	reply := func(result tracking.NativeSession, err error) {
		_ = conn.SetWriteDeadline(time.Now().Add(ioTimeout))
		_, _ = conn.Write([]byte{sessionReply})
		_ = writeFrame(conn, nativeResponse(result, err))
	}
	var params nativeSessionRequest
	if !decodeParams(req.Params, &params) || !params.validRequest() || reader.Buffered() != 0 {
		reply(tracking.NativeSession{}, ErrInvalidRequest)
		return
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		reply(tracking.NativeSession{}, ErrNativeClients)
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_ = conn.SetReadDeadline(time.Time{})
	go func() {
		// The client has no write authority after its one request. EOF or
		// other input only asks to cancel the live child.
		_, _ = reader.ReadByte()
		cancel()
	}()
	_ = conn.SetWriteDeadline(time.Now().Add(sessionHandshakeTimeout))
	override := cfg.nativeCodexPath
	// The adapter is determined by the stored target, not the client.
	target, bundle, err := resources.local.FindReviewedNativeTarget(params.ProjectID, params.TaskID, params.RunID, params.Review)
	if err != nil {
		reply(tracking.NativeSession{}, err)
		return
	}
	if target.Adapter == "claude" {
		override = cfg.nativeClaudePath
	}
	cmdPath := describeResources(bundle).Worktree
	cmd, err := harness.NativeCommand(ctx, target.Adapter, override, target.SessionID, cmdPath, params.Terminal)
	if err != nil {
		reply(tracking.NativeSession{}, err)
		return
	}
	master, slave, err := openNativePTY(cfg.nativePTY, params.Rows, params.Cols)
	if err != nil {
		reply(tracking.NativeSession{}, ErrNativeTerminal)
		return
	}
	defer master.Close()
	defer slave.Close()
	grant, startErr, err := resources.startNativeChild(ctx, target, bundle, params.RunID, cmd, slave, params.Review)
	_ = slave.Close()
	if err != nil {
		reply(tracking.NativeSession{}, err)
		return
	}
	if startErr != nil {
		result, err := resources.local.FinishNativeSession(grant, tracking.NativeStartFailed, nil)
		reply(result, err)
		return
	}

	_, _, err = conn.WriteMsgUnix([]byte{sessionTerminal}, unix.UnixRights(int(master.Fd())), nil)
	_ = master.Close()
	if err != nil {
		cancel()
	}
	state, code := waitNativeChild(cmd)
	result, err := resources.local.FinishNativeSession(grant, state, code)
	_ = conn.SetWriteDeadline(time.Now().Add(ioTimeout))
	_ = writeFrame(conn, nativeResponse(result, err))
}

func openNativePTY(open func() (*os.File, *os.File, error), rows, cols uint16) (*os.File, *os.File, error) {
	if open == nil {
		open = pty.Open
	}
	master, slave, err := open()
	if err != nil {
		return nil, nil, err
	}
	if err := pty.Setsize(master, &pty.Winsize{Rows: rows, Cols: cols}); err != nil {
		_ = slave.Close()
		_ = master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func (m *Resources) startNativeChild(ctx context.Context, target tracking.NativeTarget, bundle tracking.RunResources,
	explicit tracking.RunID, cmd *exec.Cmd, slave *os.File, review *tracking.NativeOpenReview) (tracking.NativeLaunch, error, error) {
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	var grant tracking.NativeLaunch
	var startErr, launchErr error
	_, err := m.operate(ctx, func() (OwnedResources, error) {
		owned, workspaceErr := m.withWorkspace(ctx, bundle, func(ctx context.Context, w workspace) (OwnedResources, error) {
			if _, err := m.prepareWorkspace(ctx, w); err != nil {
				return w.owned, err
			}
			grant, launchErr = m.local.RecordReviewedNativeLaunch(target, explicit, review)
			if launchErr == nil {
				startErr = cmd.Start()
			}
			return w.owned, nil
		})
		if workspaceErr != nil {
			return owned, errors.Join(tracking.ErrNativeWorkspace, workspaceErr)
		}
		return owned, launchErr
	})
	return grant, startErr, err
}

func waitNativeChild(cmd *exec.Cmd) (tracking.NativeSessionState, *int) {
	_ = cmd.Wait()
	if cmd.ProcessState == nil {
		return tracking.NativeUncertain, nil
	}
	code := cmd.ProcessState.ExitCode()
	// Initialization creates a private process group. The known child must
	// be reaped and its original group absent. Never signal a group after Wait.
	if !errors.Is(unix.Kill(-cmd.Process.Pid, 0), unix.ESRCH) {
		return tracking.NativeUncertain, &code
	}
	return tracking.NativeExited, &code
}
