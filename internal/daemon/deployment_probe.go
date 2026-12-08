package daemon

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	probeInvestigate            = "project.probe.investigate"
	probeShow                   = "project.probe.show"
	probeAccept                 = "project.probe.accept"
	probeCancel                 = "project.probe.cancel"
	probeRole                   = "deployment-probe"
	codeProbeRoute    errorCode = "deployment_probe_route"
	codeProbeSource   errorCode = "deployment_probe_source"
	codeProbeCapacity errorCode = "deployment_probe_capacity"
)

var (
	ErrProbeRoute  = errors.New("deployment-probe route unavailable")
	ErrProbeSource = errors.New("deployment-probe repository source unavailable")
)

type probeRequest struct {
	ProjectID project.ID     `json:"project_id"`
	ID        tracking.RunID `json:"id,omitempty"`
	Token     string         `json:"acceptance_token,omitempty"`
}

func (c Client) Probe(ctx context.Context, action string, owner project.ID, id tracking.RunID, token string) (tracking.ProbeView, error) {
	return callTracking(ctx, c, "project.probe."+action, probeRequest{owner, id, token}, func(view tracking.ProbeView) bool {
		return view.ProjectID == owner && (id == "" || view.ID == id) && view.ProbeRun.Valid()
	}, action != "show")
}

type probeWorker struct {
	cfg       Config
	resources *Resources
	ctx       context.Context
	requests  *sync.WaitGroup
	mu        sync.Mutex
	active    map[tracking.RunID]context.CancelFunc
}

func (w *probeWorker) dispatch(ctx context.Context, req request) (any, errorCode) {
	return track(ctx, req.Params, func(p probeRequest) (tracking.ProbeView, error) {
		if !p.ProjectID.Valid() || p.ID != "" && !p.ID.Valid() || req.Method != probeAccept && p.Token != "" {
			return tracking.ProbeView{}, tracking.ErrInvalid
		}
		local := w.resources.local
		switch req.Method {
		case probeInvestigate:
			if p.ID != "" {
				return tracking.ProbeView{}, tracking.ErrInvalid
			}
			return w.investigate(ctx, p.ProjectID)
		case probeShow:
			return local.ShowProbe(p.ProjectID, p.ID)
		case probeAccept:
			return local.AcceptProbe(p.ProjectID, p.ID, p.Token)
		default:
			return w.cancel(p.ProjectID, p.ID)
		}
	})
}

func (w *probeWorker) investigate(ctx context.Context, owner project.ID) (tracking.ProbeView, error) {
	// Serialize admissions and registration of the in-memory cancel handle.
	// The durable probe and task capacity counters still cross-fence writes.
	w.mu.Lock()
	defer w.mu.Unlock()
	local := w.resources.local
	current, err := local.ShowProbe(owner, "")
	if err != nil && !errors.Is(err, tracking.ErrNotFound) {
		return tracking.ProbeView{}, err
	}
	switch current.State {
	case tracking.ProbePrepared, tracking.ProbeLaunching, tracking.ProbeUncertain:
		return current, nil
	}
	settings, err := config.Load(w.cfg.ConfigFile)
	if err != nil {
		return tracking.ProbeView{}, ErrProbeRoute
	}
	selection, _ := settings.Project(owner)
	route := selection.Roles[probeRole]
	if route.Harness == "" {
		return tracking.ProbeView{}, ErrProbeRoute
	}
	source := investigator{runner: &Runner{resources: w.resources}}
	identity, commit, err := source.repository(ctx, owner)
	if err != nil {
		return tracking.ProbeView{}, ErrProbeSource
	}
	run, created, err := local.Reservations(settings).BeginProbe(owner, route, commit)
	if err != nil {
		return tracking.ProbeView{}, err
	}
	if created {
		runCtx, cancel := context.WithCancel(w.ctx)
		w.active[run.ID] = cancel
		w.requests.Go(func() {
			defer func() {
				w.mu.Lock()
				delete(w.active, run.ID)
				w.mu.Unlock()
				cancel()
			}()
			w.execute(runCtx, identity, run)
		})
	}
	return local.ShowProbe(owner, run.ID)
}

func (w *probeWorker) cancel(owner project.ID, id tracking.RunID) (tracking.ProbeView, error) {
	if !id.Valid() {
		return tracking.ProbeView{}, tracking.ErrInvalid
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	view, err := w.resources.local.ShowProbe(owner, id)
	if err != nil {
		return tracking.ProbeView{}, err
	}
	if cancel := w.active[id]; cancel != nil && (view.State == tracking.ProbePrepared || view.State == tracking.ProbeLaunching) {
		cancel()
		return view, nil
	}
	if view.State == tracking.ProbeCanceled {
		return view, nil
	}
	return tracking.ProbeView{}, tracking.ErrConflict
}

func (w *probeWorker) execute(ctx context.Context, identity project.Identity, run tracking.ProbeRun) {
	state, reason, candidate := w.attempt(ctx, identity, &run)
	local := w.resources.local
	w.mu.Lock()
	if state != tracking.ProbeUncertain && ctx.Err() != nil {
		state, reason, candidate = probeAbort(ctx, "")
		if w.ctx.Err() != nil {
			state, reason = tracking.ProbeInterrupted, "Daemon stopped and the native process is no longer live. Request another investigation explicitly."
		}
	}
	_, err := local.UpdateProbe(run.ProjectID, run.ID, run.State, state, reason, candidate, run.NativeStop)
	w.mu.Unlock()
	if err != nil {
		log.Printf("shipit: deployment probe %s needs reconciliation", run.ID)
	} else if state != tracking.ProbeUncertain {
		w.cleanup(run)
	}
}

func (w *probeWorker) cleanup(run tracking.ProbeRun) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := w.resources.Release(ctx, run.ProjectID, run.ID)
	if err != nil && !errors.Is(err, tracking.ErrNotFound) {
		log.Printf("shipit: deployment probe %s retained its owned checkout for recovery", run.ID)
	}
}

func (w *probeWorker) attempt(ctx context.Context, identity project.Identity, run *tracking.ProbeRun) (tracking.ProbeState, string, *tracking.ProbeCandidate) {
	provider := investigator{cfg: w.cfg}
	invocation, err := provider.invocation(ctx, run.Route, probePrompt(run.Commit))
	if err != nil {
		return probeAbort(ctx, "The configured deployment-probe route cannot start a supported read-only native session. Check roles.deployment-probe and the daemon's harness.")
	}
	resources := w.resources
	prepareCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err = resources.acquireSource(prepareCtx, identity, run.ID, run.Commit, nil)
	if err != nil {
		return probeAbort(ctx, "Shipit could not prepare the owned checkout at the pinned repository revision.")
	}

	var pipes harnessPipes
	defer pipes.close()
	var native *harnessProcess
	var started bool
	err = w.withProbeCheckout(prepareCtx, *run, func(_ context.Context, work workspace) error {
		var err error
		native, started, err = w.startProbeNative(ctx, run, work, invocation, &pipes)
		return err
	})
	if native != nil {
		defer native.cancel()
	}
	if err != nil || !started {
		if run.State == tracking.ProbeLaunching {
			run.NativeStop = "start-failed"
		}
		return probeAbort(ctx, "Shipit could not start the owned deployment-probe investigation.")
	}
	stdout, _, waitErr := native.wait()
	result := harnessCompletion(native, invocation, stdout, waitErr)
	if result.Outcome != tracking.HarnessUncertain {
		run.NativeStop = "child-reaped-group-absent"
	}
	switch {
	case result.Outcome == tracking.HarnessUncertain:
		return tracking.ProbeUncertain, "Positive native process-stop proof is unavailable. Capacity and ownership are held.", nil
	case ctx.Err() != nil:
		return probeAbort(ctx, "")
	case result.Outcome != tracking.HarnessSucceeded:
		return tracking.ProbeFailed, "Native deployment-probe investigation ended with outcome " + string(result.Outcome) + ".", nil
	}
	session := result.Result.Continuation.SessionID
	checkCtx, checkCancel := context.WithTimeout(ctx, 5*time.Second)
	defer checkCancel()
	if err := w.checkProbeCheckout(checkCtx, *run); err != nil {
		return probeAbort(ctx, "The owned checkout no longer matches the clean pinned source. Review its ownership and changes.")
	}
	answer, err := primaryInvestigationText(stdout.data, invocation.Adapter, session, native.cmd.Dir)
	if err != nil || harness.NativeSessionID(session) != session || session == "" {
		return tracking.ProbeFailed, "The native response did not contain a verified primary result.", nil
	}
	candidate, err := w.checkCandidate(checkCtx, identity, *run, answer)
	if err != nil {
		return probeAbort(ctx, "The native response did not contain a valid, source-backed deployment-probe candidate.")
	}
	if candidate.Syntax != "passed" {
		return tracking.ProbeFailed, "The exact candidate failed syntax validation or syntax validation was unavailable.", &candidate
	}
	return tracking.ProbeReady, "", &candidate
}

func (w *probeWorker) startProbeNative(ctx context.Context, run *tracking.ProbeRun, work workspace, invocation harness.Invocation, pipes *harnessPipes) (*harnessProcess, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := errors.Join(work.pinned(work.bundle.Worktree), pipes.open(), ctx.Err()); err != nil {
		return nil, false, err
	}
	native := newHarnessProcess(ctx, work.owned.Worktree, invocation, pipes)
	if _, err := w.resources.local.UpdateProbe(run.ProjectID, run.ID, tracking.ProbePrepared, tracking.ProbeLaunching, "", nil, ""); err != nil {
		return native, false, err
	}
	run.State = tracking.ProbeLaunching
	return native, native.start(), nil
}

func (w *probeWorker) checkProbeCheckout(ctx context.Context, run tracking.ProbeRun) error {
	return w.withProbeCheckout(ctx, run, func(ctx context.Context, owned workspace) error {
		_, err := owned.inspectRemoval(ctx, owned.bundle.Worktree, false)
		return err
	})
}

func (w *probeWorker) withProbeCheckout(ctx context.Context, run tracking.ProbeRun, work func(context.Context, workspace) error) error {
	resources := w.resources
	_, err := resources.operate(ctx, func() (OwnedResources, error) {
		bundle, err := resources.local.GetRunResources(run.ProjectID, run.ID)
		if err != nil {
			return OwnedResources{}, err
		}
		return resources.withWorkspace(ctx, bundle, func(ctx context.Context, owned workspace) (OwnedResources, error) {
			if _, err := resources.prepareWorkspace(ctx, owned); err != nil {
				return owned.owned, err
			}
			return owned.owned, work(ctx, owned)
		})
	})
	return err
}

func probeAbort(ctx context.Context, reason string) (tracking.ProbeState, string, *tracking.ProbeCandidate) {
	if ctx.Err() != nil {
		return tracking.ProbeCanceled, "Canceled with no live native process. Request another investigation explicitly.", nil
	}
	return tracking.ProbeFailed, reason, nil
}
