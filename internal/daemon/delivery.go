package daemon

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

const deliveryTimeout = 20 * time.Second

type deliveryWorker struct {
	cfg   Config
	local *tracking.Local

	// Only the polling loop advances these positions. A restart begins a
	// fresh rotation; durable attempt records still govern every retry.
	afterProject project.ID
	afterTask    map[project.ID]tracking.TaskID
}

func (w *deliveryWorker) loop(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var attempts sync.WaitGroup
	defer attempts.Wait()
	for ctx.Err() == nil {
		if err := w.scan(ctx, &attempts); err != nil && ctx.Err() == nil {
			log.Print("shipit: deployment observation could not read or update local state")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (w *deliveryWorker) scan(ctx context.Context, attempts *sync.WaitGroup) error {
	settings, err := config.Load(w.cfg.ConfigFile)
	if err != nil {
		return nil
	}
	after := w.afterProject
	for pass := range 2 {
		for projects := (tracking.PageRequest{}); ctx.Err() == nil; {
			page, err := w.local.ListProjects(projects)
			if err != nil {
				return err
			}
			for _, owner := range page.Items {
				if (owner.ID > after) != (pass == 0) {
					continue
				}
				selection, _ := settings.Project(owner.ID)
				binding, ok := settings.BuildBinding(owner.ID)
				if w.local.EffectiveTrackingBackend(owner.ID, selection.Backend) == "" || !ok {
					continue
				}
				if err := w.scanProject(ctx, attempts, settings, owner.ID, binding); err != nil {
					return err
				}
			}
			if page.NextCursor == "" {
				break
			}
			projects.Cursor = page.NextCursor
		}
		if after == "" {
			break
		}
	}
	return ctx.Err()
}

func (w *deliveryWorker) scanProject(ctx context.Context, attempts *sync.WaitGroup, settings config.Config, owner project.ID, binding config.BuildSCM) error {
	control, err := w.local.GetProjectExecution(owner)
	if err != nil || control.State != tracking.ExecutionEnabled {
		return err
	}
	reservations := w.local.Reservations(settings)
	after := w.afterTask[owner]
	for pass := range 2 {
		for tasks := (tracking.PageRequest{}); ctx.Err() == nil; {
			page, err := w.local.ListTasks(owner, tasks)
			if err != nil {
				return err
			}
			for _, task := range page.Items {
				if (task.ID > after) != (pass == 0) {
					continue
				}
				number, ok := qaPullNumber(task.PR, binding.Repository)
				if !ok || task.Stopped {
					continue
				}
				launch, err := reservations.BeginDelivery(owner, task.ID, scm.PullRequest{Repository: binding.Repository, Number: number})
				if errors.Is(err, tracking.ErrReservationCapacity) {
					continue
				}
				if err != nil {
					return err
				}
				if launch.Attempt.ID != "" {
					w.afterProject = owner
					if w.afterTask == nil {
						w.afterTask = make(map[project.ID]tracking.TaskID)
					}
					w.afterTask[owner] = task.ID
					attempts.Go(func() { w.execute(ctx, launch, binding.TokenEnv) })
					return nil
				}
			}
			if page.NextCursor == "" {
				break
			}
			tasks.Cursor = page.NextCursor
		}
		if after == "" {
			break
		}
	}
	return ctx.Err()
}

type deliveryProbeInput struct {
	Repository struct {
		Provider string `json:"provider"`
		ID       string `json:"id"`
		Name     string `json:"name"`
	} `json:"repository"`
	Pull struct {
		ID     string `json:"id"`
		Number int    `json:"number"`
	} `json:"pull_request"`
	Revision        string                         `json:"expected_merged_revision"`
	Services        []string                       `json:"services"`
	Environments    []string                       `json:"environments"`
	GapRequirements []tracking.ProbeGapRequirement `json:"gap_requirements,omitempty"`
}

func deliveryInput(launch tracking.DeliveryLaunch) string {
	subject := launch.Attempt.Subject
	input := deliveryProbeInput{Revision: subject.MergedRevision, Services: launch.Services, Environments: launch.Environments, GapRequirements: launch.GapRequirements}
	input.Repository.Provider = subject.Provider
	input.Repository.ID = strconv.FormatInt(subject.Pull.Repository.ID, 10)
	input.Repository.Name = subject.Pull.Repository.Owner + "/" + subject.Pull.Repository.Name
	input.Pull.ID = strconv.FormatInt(subject.PullID, 10)
	input.Pull.Number = subject.Pull.Number
	raw, _ := json.Marshal(input)
	return string(raw) + "\n"
}

func probeEnvironment(scmTokenEnv string) ([]string, []string) {
	var env, secrets []string
	for _, variable := range os.Environ() {
		name, value, _ := strings.Cut(variable, "=")
		switch {
		case name == scmTokenEnv:
			if value != "" {
				secrets = append(secrets, value)
			}
		case strings.HasPrefix(name, "SHIPIT_DELIVERY_"):
			env = append(env, variable)
			if value != "" {
				secrets = append(secrets, value)
			}
		case name == "HOME", name == "PATH", name == "LANG", name == "LC_ALL":
			env = append(env, variable)
		}
	}
	return env, secrets
}

func (w *deliveryWorker) execute(ctx context.Context, launch tracking.DeliveryLaunch, tokenEnv string) {
	stopped, reason, result := w.probe(ctx, launch, tokenEnv, deliveryTimeout)
	if err := w.local.FinishDelivery(launch.Attempt, stopped, reason, result); err != nil {
		log.Print("shipit: deployment observation could not commit its result")
	}
}

func (w *deliveryWorker) probe(ctx context.Context, launch tracking.DeliveryLaunch, tokenEnv string, timeout time.Duration) (stopped bool, reason string, result *tracking.DeliveryResult) {
	dir := filepath.Join(w.cfg.DataDir, "deployment-probe-"+string(launch.Attempt.ID))
	if err := os.Mkdir(dir, 0700); err != nil {
		return true, "scratch-unavailable", nil
	}
	script := filepath.Join(dir, "probe.sh")
	defer func() {
		if stopped {
			_ = os.Remove(script)
			_ = os.Remove(dir)
		}
	}()
	if err := os.WriteFile(script, []byte(launch.Script), 0600); err != nil {
		return true, "scratch-unavailable", nil
	}
	pipes := new(harnessPipes)
	defer pipes.close()
	if err := pipes.open(); err != nil {
		return true, "capture-unavailable", nil
	}
	env, secrets := probeEnvironment(tokenEnv)
	invocation := harness.Invocation{Executable: "/bin/sh", Args: []string{script}, Stdin: deliveryInput(launch), Env: env, Timeout: timeout}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	process := newHarnessProcess(ctx, dir, invocation, pipes)
	defer process.cancel()
	if ctx.Err() != nil {
		return true, "canceled-before-launch", nil
	}
	if err := w.local.StartDelivery(launch.Attempt); err != nil {
		if errors.Is(err, tracking.ErrConflict) {
			return true, "authority-changed", nil
		}
		return true, "launch-journal-unavailable", nil
	}
	if !process.start() {
		return true, "spawn-failed", nil
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		w.watchDelivery(ctx, launch.Attempt, cancel)
	}()
	stdout, _, waitErr := process.wait()
	canceled := ctx.Err() != nil
	cancel()
	<-done
	if process.cmd.ProcessState == nil || !errors.Is(unix.Kill(-process.cmd.Process.Pid, 0), unix.ESRCH) {
		return false, "process-stop-unconfirmed", nil
	}
	if canceled || process.interrupted != nil {
		if errors.Is(process.interrupted, context.DeadlineExceeded) {
			return true, "timeout", nil
		}
		return true, "authority-changed", nil
	}
	if waitErr != nil {
		return true, "nonzero-exit", nil
	}
	if stdout.truncated {
		return true, "invalid-output", nil
	}
	for _, secret := range secrets {
		if strings.Contains(string(stdout.data), secret) {
			return true, "sensitive-output", nil
		}
	}
	parsed, err := tracking.DecodeDeliveryResult(stdout.data)
	if err != nil {
		return true, "invalid-output", nil
	}
	return true, "", &parsed
}

func (w *deliveryWorker) watchDelivery(ctx context.Context, run tracking.DeliveryAttempt, cancel context.CancelFunc) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			ok, err := w.local.DeliveryAuthorized(run)
			if err != nil || !ok {
				cancel()
				return
			}
		}
	}
}
