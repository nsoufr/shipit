package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	autopilotToggle = "flow.autopilot.toggle"
	flowShow        = "flow.show"
	flowAccept      = "flow.accept"
)

type flowRequest struct {
	ProjectID project.ID `json:"project_id"`
	Digest    string     `json:"digest,omitempty"`
}

// Flow inspects the effective definition and any candidate. A digest accepts
// the exact snapshot that the caller reviewed.
func (c Client) Flow(ctx context.Context, owner project.ID, digest string) (tracking.FlowView, error) {
	method := flowShow
	if digest != "" {
		method = flowAccept
	}
	return callTracking(ctx, c, method, flowRequest{owner, digest}, func(view tracking.FlowView) bool {
		return view.ProjectID == owner && view.Definition.Validate() == nil &&
			(view.Source == "default" || view.Source == "user" || view.Source == "repository") &&
			(view.Repository == nil || view.Repository.Valid()) &&
			(digest == "" || view.AcceptedDigest == digest)
	}, digest != "")
}

func dispatchFlow(ctx context.Context, local *tracking.Local, file string, req request) (any, errorCode) {
	return track(ctx, req.Params, func(p flowRequest) (tracking.FlowView, error) {
		if req.Method == flowAccept && !flow.ValidDigest(p.Digest) || req.Method == flowShow && p.Digest != "" {
			return tracking.FlowView{}, tracking.ErrInvalid
		}
		view, err := resolveFlow(ctx, local, file, p.ProjectID, p.Digest)
		view.EffectiveStatuses = make(map[string][]string, len(view.Definition.Phases))
		for _, phase := range view.Definition.Phases {
			view.EffectiveStatuses[phase.Name] = phase.EffectiveStatuses()
		}
		return view, err
	})
}

func configuredFlow(file string, owner project.ID) (tracking.FlowView, error) {
	var cfg config.Config
	var err error
	if file != "" {
		cfg, err = config.Load(file)
	}
	return userFlow(cfg, owner), err
}

// Serialize configuration reads with activation so an older request cannot
// reinstall a status declaration after a newer observation has activated.
var userFlowActivation sync.Mutex

func effectiveUserFlow(ctx context.Context, local *tracking.Local, file string, owner project.ID) (tracking.FlowView, error) {
	userFlowActivation.Lock()
	defer userFlowActivation.Unlock()
	view, configErr := configuredFlow(file, owner)
	view, err := local.ObserveUserFlow(ctx, view, configErr == nil)
	if view.Source == "user" && view.Problem == tracking.InvalidUserFlow && errors.Is(configErr, flow.ErrWatcherStatusMissing) {
		view.Problem = configErr.Error()
	}
	return view, err
}

func userFlow(cfg config.Config, owner project.ID) tracking.FlowView {
	name, definition := cfg.Flow(owner)
	source := "default"
	if name != "default" {
		source = "user"
	}
	return tracking.FlowView{ProjectID: owner, Name: name, Source: source, Definition: definition}
}

func resolveFlow(ctx context.Context, local *tracking.Local, file string, owner project.ID, digest string) (tracking.FlowView, error) {
	return resolveFlowObservation(ctx, local, file, owner, digest, false)
}

func observeRepositoryFlow(ctx context.Context, local *tracking.Local, owner project.ID) (tracking.FlowView, error) {
	return resolveFlowObservation(ctx, local, "", owner, "", true)
}

func resolveFlowObservation(ctx context.Context, local *tracking.Local, file string, owner project.ID, digest string, background bool) (tracking.FlowView, error) {
	view := userFlow(config.Config{}, owner)
	if !background {
		var err error
		view, err = effectiveUserFlow(ctx, local, file, owner)
		if err != nil {
			return tracking.FlowView{}, err
		}
	}
	current, err := local.CurrentFlow(view)
	if err != nil {
		return tracking.FlowView{}, err
	}
	if current.Source == "default" && current.Problem == tracking.InvalidUserFlow {
		return tracking.FlowView{}, tracking.ErrInvalid
	}
	view.AcceptedDigest = current.AcceptedDigest
	var observed *flow.Manifest
	var fileReadError *flow.FileReadError
	var unavailable, repositoryObserved bool
	repository, err := local.GetProjectRepository(owner)
	switch {
	case errors.Is(err, tracking.ErrNotFound):
		// A local-only project has no repository override.
	case err != nil:
		return tracking.FlowView{}, err
	default:
		tree, err := project.MainWorktree(ctx, project.Identity{ID: owner, CommonDir: repository.CommonDir})
		if err != nil {
			view.Problem = "Registered repository main worktree is unavailable."
			unavailable = true
		} else {
			repositoryObserved = true
			view.RepositoryRoot = tree.Root
			observed, err = flow.ReadRepository(tree.Root)
			if err != nil {
				view.Problem = err.Error()
				unavailable = errors.Is(err, flow.ErrObservationUnavailable)
				errors.As(err, &fileReadError)
			} else {
				view.Repository = observed
				if observed == nil && view.AcceptedDigest == "" {
					view.RepositoryRoot = ""
				}
				if observed == nil && view.AcceptedDigest != "" {
					view.Problem = "Accepted repository flow file is missing."
				}
			}
		}
	}
	if ctx.Err() != nil {
		return tracking.FlowView{}, ctx.Err()
	}
	// Only the periodic repository observer counts. Multiple workers and
	// user commands can resolve the same flow within one observation period.
	if background && (fileReadError != nil || repositoryObserved && !unavailable) {
		var unreadable string
		if fileReadError != nil {
			unreadable = filepath.Join(view.RepositoryRoot, fileReadError.Path)
		}
		_ = local.ObserveFlowReadability(ctx, owner, unreadable)
	}
	// Observe even a stale acceptance request, so a changed file closes
	// the trust fence before the stale request is refused.
	result := current
	if unavailable {
		result.Problem, result.ObservationUnavailable = view.Problem, true
		if digest != "" {
			return result, tracking.ErrConflict
		}
	} else {
		result, err = local.ReviewObservedFlow(ctx, view, observed, digest)
	}
	if err == nil && result.Problem == "" && result.Source == "user" {
		if err := flow.CheckFiles(filepath.Dir(file), result.Definition); err != nil {
			result.Problem = err.Error()
		}
	}
	if err != nil {
		return result, err
	}
	return local.ObserveAutopilots(ctx, result, "", 0)
}

// Review repository changes even when the board and CLI are closed.
func loopFlows(ctx context.Context, local *tracking.Local, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			local.VisitAcceptedFlows(ctx, func(owner project.ID) {
				_, _ = observeRepositoryFlow(ctx, local, owner)
			})
		}
	}
}

type autopilotRequest struct {
	ProjectID project.ID `json:"project_id"`
	Phase     string     `json:"phase"`
	Revision  uint64     `json:"revision"`
}

func (c Client) ToggleAutopilot(ctx context.Context, owner project.ID, phase string, revision uint64) (tracking.AutopilotState, error) {
	return callTracking(ctx, c, autopilotToggle, autopilotRequest{owner, phase, revision}, func(state tracking.AutopilotState) bool {
		return state.Revision > revision && state.Revision-revision == 1
	}, true)
}

func dispatchAutopilot(ctx context.Context, local *tracking.Local, file string, req request) (any, errorCode) {
	return track(ctx, req.Params, func(p autopilotRequest) (tracking.AutopilotState, error) {
		view, err := resolveFlow(ctx, local, file, p.ProjectID, "")
		if err != nil {
			return tracking.AutopilotState{}, err
		}
		if !flow.ValidName(p.Phase) || p.Revision == 0 {
			return tracking.AutopilotState{}, tracking.ErrInvalid
		}
		view, err = local.ObserveAutopilots(ctx, view, p.Phase, p.Revision)
		return view.Autopilots[p.Phase], err
	})
}
