package daemon

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const projectOnboard = "project.onboard"

type OnboardingRequest struct {
	ProjectID  project.ID           `json:"project_id"`
	Checkout   string               `json:"checkout"`
	ConfigFile string               `json:"config_file"`
	DataDir    string               `json:"data_dir"`
	Name       string               `json:"name"`
	Settings   config.ProjectChange `json:"settings"`
}

type OnboardingFailure string

const (
	OnboardingMismatch     OnboardingFailure = "daemon_configuration_mismatch"
	OnboardingRepoPath     OnboardingFailure = "onboarding_repository_path"
	OnboardingBackend      OnboardingFailure = "unsupported_backend"
	OnboardingConfig       OnboardingFailure = "configuration_error"
	OnboardingConfigWrite  OnboardingFailure = "configuration_write"
	OnboardingConfigUnsure OnboardingFailure = "configuration_write_uncertain"
	OnboardingRegistration OnboardingFailure = "onboarding_registration"
	OnboardingBinding      OnboardingFailure = "onboarding_repository_binding"
	OnboardingOffer        OnboardingFailure = "onboarding_offer"
)

type OnboardingReceipt struct {
	ProjectID    project.ID                  `json:"project_id"`
	ConfigStatus string                      `json:"config_status,omitempty"`
	Config       *config.Project             `json:"config,omitempty"`
	Registration string                      `json:"registration,omitempty"`
	Repository   *tracking.ProjectRepository `json:"repository,omitempty"`
	Project      *tracking.Project           `json:"project,omitempty"`
	Execution    *tracking.ExecutionControl  `json:"execution,omitempty"`
	OfferID      tracking.InboxID            `json:"deployment_probe_offer_id,omitempty"`
	Failure      OnboardingFailure           `json:"failure,omitempty"`
}

// Onboard changes the config and registers the canonical checkout through the
// daemon selected by the socket. A lost write response is explicitly uncertain.
func (c Client) Onboard(ctx context.Context, params OnboardingRequest) (OnboardingReceipt, error) {
	return callTracking(ctx, c, projectOnboard, params, func(result OnboardingReceipt) bool {
		return result.valid(params.ProjectID)
	}, true)
}

func (r OnboardingReceipt) valid(id project.ID) bool {
	if !id.Valid() || r.ProjectID != id {
		return false
	}
	configured := r.ConfigStatus == "published" || r.ConfigStatus == "unchanged"
	if configured != (r.Config != nil) || configured && !r.Config.ValidLocal() {
		return false
	}
	registered := r.Registration == "created" || r.Registration == "existing"
	if registered != (r.Project != nil) || registered && (!configured || r.Project.ID != id || !r.Project.Valid()) {
		return false
	}
	bound := r.Repository != nil
	if bound && (!registered || r.Repository.ProjectID != id || !r.Repository.Valid()) {
		return false
	}
	if r.Execution != nil && (!bound || r.Execution.ProjectID != id) {
		return false
	}
	switch r.Failure {
	case "":
		return registered && r.Execution != nil && r.OfferID == tracking.DeploymentProbeOfferID(id)
	case OnboardingOffer:
		return registered && r.Execution != nil && r.OfferID == ""
	case OnboardingBinding:
		return registered && !bound && r.Execution == nil && r.OfferID == ""
	case OnboardingRegistration:
		return configured && r.Execution == nil && r.OfferID == "" && (registered || r.Registration == "")
	case OnboardingConfigUnsure:
		return r.ConfigStatus == "uncertain" && r.Registration == "" && r.OfferID == ""
	case OnboardingMismatch, OnboardingRepoPath, OnboardingBackend, OnboardingConfig, OnboardingConfigWrite:
		return r.ConfigStatus == "" && r.Registration == "" && r.OfferID == ""
	default:
		return false
	}
}

func dispatchOnboarding(ctx context.Context, local *tracking.Local, cfg Config, req request) (any, errorCode) {
	return track(ctx, req.Params, func(params OnboardingRequest) (OnboardingReceipt, error) {
		draft := tracking.ProjectDraft{Name: params.Name}
		if !params.ProjectID.Valid() || !draft.Valid() || !validPath(params.Checkout) {
			return OnboardingReceipt{}, tracking.ErrInvalid
		}
		result := OnboardingReceipt{ProjectID: params.ProjectID}
		if cfg.DataDir != params.DataDir || !sameOnboardingConfigFile(cfg.ConfigFile, params.ConfigFile) {
			result.Failure = OnboardingMismatch
			return result, nil
		}
		worktree, err := project.DiscoverWorktree(ctx, params.Checkout)
		if err != nil || worktree.ID != params.ProjectID || worktree.Root != params.Checkout {
			return OnboardingReceipt{}, tracking.ErrInvalid
		}
		if project.CheckWritePaths(worktree.ProtectedDirectories(), cfg.ConfigFile, cfg.DataDir, cfg.RuntimeDir) != nil {
			result.Failure = OnboardingRepoPath
			return result, nil
		}
		settings, changed, err := config.ConfigureProject(cfg.ConfigFile, params.ProjectID, params.Settings)
		result.recordConfig(settings, changed, err)
		if result.Failure != "" {
			return result, nil
		}
		return registerOnboarding(local, worktree.Identity, draft, result), nil
	})
}

func sameOnboardingConfigFile(configured, requested string) bool {
	if configured == requested {
		return configured != ""
	}
	configuredDir, configuredName := filepath.Split(configured)
	requestedDir, requestedName := filepath.Split(requested)
	if configuredName != "config.json" || requestedName != configuredName ||
		!filepath.IsAbs(configuredDir) || !filepath.IsAbs(requestedDir) {
		return false
	}
	// The writer refuses config.json symlinks. Only resolve directory aliases.
	configuredDir, cfgErr := project.ResolveWritePath(configuredDir)
	requestedDir, reqErr := project.ResolveWritePath(requestedDir)
	return cfgErr == nil && reqErr == nil && configuredDir == requestedDir
}

func (r *OnboardingReceipt) recordConfig(settings config.Project, changed bool, err error) {
	if err != nil {
		r.Failure = onboardingConfigFailure(err)
		if r.Failure == OnboardingConfigUnsure {
			r.ConfigStatus = "uncertain"
		}
		return
	}
	r.Config = &settings
	r.ConfigStatus = "unchanged"
	if changed {
		r.ConfigStatus = "published"
	}
}

func onboardingConfigFailure(err error) OnboardingFailure {
	switch {
	case errors.Is(err, config.ErrBackendUnavailable):
		return OnboardingBackend
	case errors.Is(err, config.ErrPublishUncertain):
		return OnboardingConfigUnsure
	case errors.Is(err, config.ErrWrite):
		return OnboardingConfigWrite
	default:
		return OnboardingConfig
	}
}

func registerOnboarding(local *tracking.Local, identity project.Identity, draft tracking.ProjectDraft, result OnboardingReceipt) OnboardingReceipt {
	id := identity.ID
	record, err := local.GetProject(id)
	registration := "existing"
	if errors.Is(err, tracking.ErrNotFound) {
		record, err = local.CreateProject(id, draft)
		registration = "created"
		if errors.Is(err, tracking.ErrConflict) {
			record, err = local.GetProject(id)
			registration = "existing"
		}
	}
	if err != nil {
		result.Failure = OnboardingRegistration
		return result
	}
	result.Project, result.Registration = &record, registration
	repository, err := local.EnsureProjectRepository(identity)
	if err != nil {
		result.Failure = OnboardingBinding
		return result
	}
	result.Repository = &repository
	execution, err := local.GetProjectExecution(id)
	if err != nil {
		result.Failure = OnboardingRegistration
		return result
	}
	result.Execution = &execution
	offer, err := local.EnsureDeploymentProbeOffer(id)
	if err != nil {
		result.Failure = OnboardingOffer
		return result
	}
	result.OfferID = offer.ID
	return result
}
