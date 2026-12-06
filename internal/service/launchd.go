package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
)

const (
	launchdReadinessTimeout = 15 * time.Second
	launchdPollInterval     = 50 * time.Millisecond
	launchdStageRecheck     = 50 * time.Millisecond
)

var errLaunchdStageLink = errors.New("launch agent may still have a staging link")

// Launchd binds the agent lifecycle to a local user and the caller's manager.
// The same adapter can be exercised against an isolated launchctl process.
type Launchd struct {
	UID, EffectiveUID int
	HomeDir           func() (string, error)
	Command           func(context.Context) *exec.Cmd
}

func LocalLaunchd() Launchd {
	return Launchd{
		UID: os.Getuid(), EffectiveUID: os.Geteuid(),
		HomeDir: func() (string, error) { return accountHome(user.Current) },
		Command: func(ctx context.Context) *exec.Cmd {
			return exec.CommandContext(ctx, "/bin/launchctl")
		},
	}
}

func accountHome(current func() (*user.User, error)) (string, error) {
	account, err := current()
	if err != nil {
		return "", err
	}
	return account.HomeDir, nil
}

func (l Launchd) Directory(explicit string) (string, error) {
	if explicit != "" {
		return checkedUnitDir(explicit)
	}
	home, err := l.HomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", ErrPath
	}
	return checkedUnitDir(filepath.Join(home, "Library", "LaunchAgents"))
}

func (l Launchd) Run(ctx context.Context, action, dir string, paths DaemonPaths) (result Result, err error) {
	result = Result{Action: action, Unit: launchdLabel}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	defer func() {
		switch {
		case errors.Is(err, ErrUncertain):
		case errors.Is(err, ErrConflict):
			result.Status = "conflicting"
		case errors.Is(err, ErrManagerUnavailable):
			result.Status = "unavailable"
		}
	}()
	if l.UID <= 0 || l.UID != l.EffectiveUID {
		return result, ErrManagerUnavailable
	}

	m := launchdManager{launchctl: l.Command, domain: "gui/" + strconv.Itoa(l.UID), agentPath: filepath.Join(dir, agentFile)}
	var requested launchAgent
	var expected []byte
	if action == "install" {
		requested, expected, err = renderLaunchAgent(m.agentPath, paths)
		if err != nil {
			return result, err
		}
	}
	agent, present, err := m.loadAgent(ctx, expected)
	if present {
		result.UnitFile = "present"
	}
	if err != nil {
		return result, err
	}
	if err := m.session(ctx, l.UID); err != nil {
		return result, err
	}
	before, err := m.observe(ctx, agent)
	if (action == "install" || action == "status") && (err == errLaunchdListed || !present && err == ErrConflict) {
		// A parallel install may have published since the original file
		// lookup or registered between the targeted and full listings.
		current, found, loadErr := m.loadAgent(ctx, expected)
		if loadErr != nil {
			return result, loadErr
		}
		if found {
			result.UnitFile = "present"
			agent = current
			before, err = m.observe(ctx, agent)
		}
	}
	if err != nil {
		return result, err
	}
	if action == "install" {
		return m.install(ctx, result, before, requested, expected)
	}
	if err := launchdRegistration(&result, before); err != nil {
		return result, err
	}
	return m.lifecycle(ctx, result, before, agent)
}

func (m launchdManager) loadAgent(ctx context.Context, expected []byte) (launchAgent, bool, error) {
	raw, err := readDefinition(m.agentPath, func(file *os.File) ([]byte, error) {
		return readPrivateDefinitionData(file, errLaunchdStageLink)
	})
	if err == errLaunchdStageLink {
		// Publication briefly gives the file two names. Reopen the
		// canonical path once, then require strict single-link ownership.
		timer := time.NewTimer(launchdStageRecheck)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		if err := ctx.Err(); err != nil {
			return launchAgent{}, false, err
		}
		raw, err = readDefinition(m.agentPath, readOwnedDefinitionData)
	}
	if raw == nil {
		return launchAgent{}, false, err
	}
	if expected != nil && !bytes.Equal(raw, expected) {
		return launchAgent{}, true, ErrConflict
	}
	agent, err := parseLaunchAgent(m.agentPath, raw)
	return agent, true, err
}

func (m launchdManager) install(ctx context.Context, result Result, before launchdJob, agent launchAgent, expected []byte) (Result, error) {
	if result.UnitFile == "" {
		published, err := publishUnit(ctx, m.agentPath, expected, writeUnitStage)
		if published {
			result.UnitFile = "published"
		}
		// The exclusive link can lose even after a valid absence
		// observation. A plain collision has no staging cleanup error.
		if err == ErrConflict {
			_, present, loadErr := m.loadAgent(ctx, expected)
			if loadErr != nil {
				return result, loadErr
			}
			if present {
				result.UnitFile = "present"
				before, err = m.observeRegistration(ctx, agent)
			}
		}
		if err != nil {
			return result, err
		}
	}
	if before.registered {
		result.Status = "installed"
		return result, nil
	}
	dispatched, changeErr := m.change(ctx, "bootstrap", m.domain, m.agentPath)
	if !dispatched || errors.Is(changeErr, ErrUncertain) {
		return result, changeErr
	}
	after, err := m.observeRegistration(ctx, agent)
	if err != nil {
		return result, afterChange(err)
	}
	if err := launchdRegistration(&result, after); err != nil {
		return result, errors.Join(changeErr, err)
	}
	if changeErr == ErrManagerCommand {
		// Another caller can register the same definition before this
		// bootstrap. Success describes the independently verified state.
		_, present, err := m.loadAgent(ctx, expected)
		if err != nil {
			return result, afterChange(err)
		}
		if !present {
			return result, ErrConflict
		}
		changeErr = nil
	}
	result.Status = "installed"
	return result, changeErr
}

func launchdRegistration(result *Result, job launchdJob) error {
	if job.registered {
		return nil
	}
	if result.UnitFile == "" {
		result.Status = "not_installed"
		return ErrNotInstalled
	}
	result.Status = "unregistered"
	return ErrUnregistered
}

func (m launchdManager) lifecycle(ctx context.Context, result Result, before launchdJob, agent launchAgent) (Result, error) {
	target := m.domain + "/" + launchdLabel
	var command []string
	switch result.Action {
	case "status":
		result, _, err := m.status(ctx, result, before, agent)
		return result, err
	case "start":
		if before.pid == 0 {
			command = []string{"kickstart", target}
		}
	case "stop":
		observed, latest, err := m.status(ctx, result, before, agent)
		if latest.pid == 0 || latest.pid != before.pid || errors.Is(err, daemon.ErrSocketMode) ||
			err != nil && !errors.Is(err, ErrPending) {
			return observed, err
		}
		command = []string{"kill", "SIGTERM", target}
	}

	if len(command) == 0 {
		return m.wait(ctx, result, before, agent, false, launchdReadinessTimeout)
	}
	dispatched, changeErr := m.change(ctx, command...)
	if !dispatched || errors.Is(changeErr, ErrUncertain) {
		return result, changeErr
	}
	if changeErr == nil {
		return m.wait(ctx, result, before, agent, true, launchdReadinessTimeout)
	}
	after, err := m.observe(ctx, agent)
	if err != nil {
		return result, afterChange(err)
	}
	if err := launchdRegistration(&result, after); err != nil {
		return result, errors.Join(changeErr, err)
	}
	result, _, err = m.status(ctx, result, after, agent)
	confirmationErr := afterChange(err)
	if errors.Is(confirmationErr, ErrUncertain) {
		return result, confirmationErr
	}
	return result, errors.Join(changeErr, confirmationErr)
}

// status also returns the latest manager observation, which can invalidate a
// socket proof and prevent a stop from signaling a changed or exited process.
func (m launchdManager) status(ctx context.Context, result Result, job launchdJob, agent launchAgent) (Result, launchdJob, error) {
	if job.pid == 0 {
		var err error
		result.Status, err = job.inactiveStatus()
		return result, job, err
	}

	proof, proofErr := (daemon.Client{RuntimeDir: agent.runtimeDir}).ServiceIdentity(ctx)
	unavailable := errors.Is(proofErr, daemon.ErrUnavailable)
	switch {
	case ctx.Err() != nil:
		return result, job, ctx.Err()
	case errors.Is(proofErr, daemon.ErrSocketMode):
		result.Status = "pending"
		return result, job, errors.Join(ErrPending, proofErr)
	case !unavailable && (proofErr != nil || proof.ID != agent.identity):
		return result, job, ErrConflict
	}
	// A daemon can exit or be replaced while checking its socket. Refresh the
	// owned job observation even when the socket no longer answers.
	confirm, err := m.observe(ctx, agent)
	if err != nil {
		return result, job, err
	}
	if err := launchdRegistration(&result, confirm); err != nil {
		return result, confirm, err
	}
	if confirm.pid == 0 {
		result.Status, err = confirm.inactiveStatus()
		return result, confirm, err
	}
	if confirm.pid != job.pid || unavailable {
		result.Status = "pending"
		return result, confirm, ErrPending
	}
	if proof.PID != confirm.pid {
		return result, confirm, ErrConflict
	}
	result.Status = "running"
	return result, confirm, nil
}

func (m launchdManager) wait(ctx context.Context, result Result, job launchdJob, agent launchAgent, dispatched bool, limit time.Duration) (Result, error) {
	wait, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	ticker := time.NewTicker(launchdPollInterval)
	defer ticker.Stop()
	seenLive := false
	priorExit := job.lastExitStatus
	observe := dispatched

	for {
		if wait.Err() != nil {
			return launchdWaitInterrupted(ctx, result, dispatched)
		}
		if observe {
			var err error
			job, err = m.observe(wait, agent)
			if wait.Err() != nil {
				return launchdWaitInterrupted(ctx, result, dispatched)
			}
			if err != nil {
				result.Status = ""
				if dispatched {
					err = afterChange(err)
				}
				return result, err
			}
			if err := launchdRegistration(&result, job); err != nil {
				return result, err
			}
		}

		if result.Action == "stop" {
			if job.pid == 0 {
				var err error
				result.Status, err = job.inactiveStatus()
				return result, err
			}
		} else {
			seenLive = seenLive || job.pid != 0
			var err error
			var latest launchdJob
			result, latest, err = m.status(wait, result, job, agent)
			if wait.Err() != nil {
				return launchdWaitInterrupted(ctx, result, dispatched)
			}
			switch {
			case errors.Is(err, ErrPending):
			case err == nil && latest.pid == 0:
				// A new exit is terminal even if no live PID was sampled.
				if seenLive || latest.lastExitStatus != priorExit {
					return result, ErrUnexpectedState
				}
			case errors.Is(err, ErrFailed) && dispatched && !seenLive && latest.lastExitStatus == priorExit:
				// Repeated exit history alone cannot date a failure to this start.
			default:
				if dispatched {
					err = afterChange(err)
				}
				return result, err
			}
		}
		result.Status = "pending"
		select {
		case <-wait.Done():
			return launchdWaitInterrupted(ctx, result, dispatched)
		case <-ticker.C:
		}
		observe = true
	}
}

func launchdWaitInterrupted(ctx context.Context, result Result, dispatched bool) (Result, error) {
	if ctx.Err() != nil {
		result.Status = ""
		if dispatched {
			return result, afterChange(ctx.Err())
		}
		return result, ctx.Err()
	}
	result.Status = "pending"
	if dispatched {
		return result, errors.Join(ErrUncertain, ErrPending)
	}
	return result, ErrPending
}
