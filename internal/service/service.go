// Package service manages Shipit's Linux systemd unit and macOS launchd agent.
package service

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
)

type Failure string

func (e Failure) Error() string { return string(e) }

const (
	ErrUnsupported        Failure = "service_unsupported"
	ErrPath               Failure = "service_path"
	ErrExecutable         Failure = "service_executable"
	ErrUnitFile           Failure = "service_unit_file"
	ErrConflict           Failure = "service_conflict"
	ErrManagerUnavailable Failure = "service_manager_unavailable"
	ErrManagerTimeout     Failure = "service_manager_timeout"
	ErrManagerOutput      Failure = "service_manager_output"
	ErrManagerCommand     Failure = "service_manager_command"
	ErrNotInstalled       Failure = "service_not_installed"
	ErrUnregistered       Failure = "service_unregistered"
	ErrPending            Failure = "service_pending"
	ErrFailed             Failure = "service_failed"
	ErrUnexpectedState    Failure = "service_unexpected_state"
	ErrUncertain          Failure = "service_uncertain"
	ErrNotify             Failure = "service_notification"
)

func Available(platform string) error {
	if platform != "linux" && platform != "darwin" {
		return ErrUnsupported
	}
	return nil
}

type Result struct {
	Action   string `json:"action"`
	Unit     string `json:"unit"`
	Status   string `json:"status,omitempty"`
	UnitFile string `json:"unit_file,omitempty"`
}

// Run operates only on the managed unit in dir. The executable and daemon
// paths are used during installation. Other commands use the registered unit.
func Run(ctx context.Context, action, dir string, paths DaemonPaths) (Result, error) {
	result := Result{Action: action, Unit: unitName}
	var expected []byte
	if action == "install" {
		var err error
		expected, err = renderUnit(paths)
		if err != nil {
			return result, err
		}
	}
	path := filepath.Join(dir, unitName)
	content, err := readUnit(path)
	if err != nil {
		return result, err
	}
	if content != nil {
		if action == "install" && !bytes.Equal(content, expected) {
			return result, ErrConflict
		}
		result.UnitFile = "present"
	}
	m := manager{unitPath: path}
	before, err := m.observe(ctx)
	if err != nil {
		return result, err
	}
	if action == "install" {
		return m.install(ctx, result, before, expected)
	}
	return m.lifecycle(ctx, result, before)
}

func (m manager) install(ctx context.Context, result Result, before unitState, expected []byte) (Result, error) {
	switch {
	case before.absent():
	case result.UnitFile == "" || !before.owned(m.unitPath):
		return result, ErrConflict
	case !before.stale:
		result.Status = "installed"
		return result, nil
	}
	if result.UnitFile == "" {
		published, err := publishUnit(ctx, m.unitPath, expected, writeUnitStage)
		if published {
			result.UnitFile = "published"
		}
		if err != nil {
			return result, err
		}
	}
	_, err := m.change(ctx, reloadManager)
	if err != nil {
		var failure Failure
		if errors.As(err, &failure) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return result, err
		}
		return result, ErrManagerCommand
	}
	after, err := m.observe(ctx)
	if err != nil {
		return result, afterChange(err)
	}
	result, err = m.observeOwned(result, after)
	if err != nil {
		return result, err
	}
	result.Status = "installed"
	return result, nil
}

func (m manager) observeOwned(result Result, state unitState) (Result, error) {
	switch {
	case state.absent() && result.UnitFile == "":
		result.Status = "not_installed"
		return result, ErrNotInstalled
	case state.absent():
		result.Status = "unregistered"
		return result, ErrUnregistered
	case result.UnitFile == "" || !state.owned(m.unitPath):
		return result, ErrConflict
	case state.stale:
		result.Status = "unregistered"
		return result, ErrUnregistered
	default:
		return result, nil
	}
}

func (m manager) lifecycle(ctx context.Context, result Result, before unitState) (Result, error) {
	result, err := m.observeOwned(result, before)
	if err != nil {
		return result, err
	}
	result.Status, err = before.status()
	if result.Action == "status" || !recoverableState(err) {
		return result, err
	}
	want := "running"
	op := startUnit
	if result.Action == "stop" {
		want = "stopped"
		op = stopUnit
	}
	if result.Status == want {
		return result, nil
	}

	result.Status = ""
	dispatched, changeErr := m.change(ctx, op)
	if errors.Is(changeErr, ErrUncertain) || !dispatched {
		return result, changeErr
	}
	after, err := m.observe(ctx)
	if err != nil {
		return result, afterChange(err)
	}
	result, err = m.observeOwned(result, after)
	if err != nil {
		return result, err
	}
	result.Status, err = after.status()
	switch {
	case err != nil:
		return result, err
	case errors.Is(changeErr, ErrManagerOutput):
		return result, changeErr
	case changeErr != nil:
		return result, ErrManagerCommand
	case result.Status != want:
		return result, ErrUnexpectedState
	default:
		return result, nil
	}
}

func recoverableState(err error) bool {
	return err == nil || errors.Is(err, ErrFailed)
}

func afterChange(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrManagerTimeout) || commandTerminated(err) {
		return errors.Join(ErrUncertain, err)
	}
	return err
}
