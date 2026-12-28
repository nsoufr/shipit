package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/contribyard/shipit/internal/project"
)

// LaunchProfile is how the overview starts a person's harness session:
// model, reasoning effort, permission and extra directories. An empty field
// leaves the harness's own default. Permission is Claude Code's permission
// mode; Sandbox and Approval are Codex's sandbox and approval policy. Each
// is valid only for its harness. ShipitMCP offers the session Shipit's card
// tools over MCP, in either harness.
type LaunchProfile struct {
	AllowShipitCLI bool     `json:"allow_shipit_cli,omitempty"`
	ShipitMCP      bool     `json:"shipit_mcp,omitempty"`
	Model          string   `json:"model,omitempty"`
	Effort         string   `json:"effort,omitempty"`
	Permission     string   `json:"permission,omitempty"`
	Sandbox        string   `json:"sandbox,omitempty"`
	Approval       string   `json:"approval,omitempty"`
	AddDirs        []string `json:"add_dirs,omitempty"`
}

// HarnessLaunch is one harness's project default and per-phase overrides.
type HarnessLaunch struct {
	Default LaunchProfile            `json:"default,omitzero"`
	Phases  map[string]LaunchProfile `json:"phases,omitempty"`
}

// LaunchPhases are the canonical phases a launch profile can override.
var LaunchPhases = []string{"backlog", "shaping", "build", "qa", "ship", "tad"}

// phaseRoles is the role whose configured model a phase's launch uses when
// no launch profile names one. Ship and TAD have no role.
var phaseRoles = map[string]string{"backlog": "investigate", "shaping": "shape", "build": "build", "qa": "qa"}

// MaxLaunchDirs bounds the extra directories of one profile.
const MaxLaunchDirs = 16

// Allowed values, from each harness's --help (Claude Code 2.1.341, Codex
// 0.174.0). Shipit refuses Claude Code's bypassPermissions.
var (
	claudeEfforts     = []string{"low", "medium", "high", "xhigh", "max"}
	claudePermissions = []string{"manual", "acceptEdits", "auto", "dontAsk", "plan"}
	codexEfforts      = []string{"none", "minimal", "low", "medium", "high", "xhigh"}
	codexSandboxes    = []string{"read-only", "workspace-write", "danger-full-access"}
	codexApprovals    = []string{"on-request", "never"}
)

// Problem says why the profile is invalid for harness h, or nothing.
func (p LaunchProfile) Problem(h Harness) string {
	efforts := claudeEfforts
	if h == Codex {
		efforts = codexEfforts
	}
	switch {
	case h != Codex && h != ClaudeCode:
		return "harness must be codex or claude-code"
	case p.Model != "" && (!validRouteText(p.Model) || strings.HasPrefix(p.Model, "-") || len(p.Model) > 200):
		return "invalid model name"
	case p.Effort != "" && !slices.Contains(efforts, p.Effort):
		return fmt.Sprintf("effort must be one of %s", strings.Join(efforts, ", "))
	case p.Permission == "bypassPermissions":
		return "Shipit refuses bypassPermissions"
	case h == Codex && p.AllowShipitCLI:
		return "allow_shipit_cli applies only to Claude Code"
	case h == Codex && p.Permission != "":
		return "permission is a Claude Code setting; use sandbox and approval for Codex"
	case h == ClaudeCode && (p.Sandbox != "" || p.Approval != ""):
		return "sandbox and approval are Codex settings; use permission for Claude Code"
	case p.Permission != "" && !slices.Contains(claudePermissions, p.Permission):
		return fmt.Sprintf("permission must be one of %s", strings.Join(claudePermissions, ", "))
	case p.Sandbox != "" && !slices.Contains(codexSandboxes, p.Sandbox):
		return fmt.Sprintf("sandbox must be one of %s", strings.Join(codexSandboxes, ", "))
	case p.Approval != "" && !slices.Contains(codexApprovals, p.Approval):
		return fmt.Sprintf("approval must be one of %s", strings.Join(codexApprovals, ", "))
	case len(p.AddDirs) > MaxLaunchDirs:
		return fmt.Sprintf("at most %d extra directories", MaxLaunchDirs)
	}
	for i, dir := range p.AddDirs {
		switch {
		case !validRouteText(dir) || !filepath.IsAbs(dir):
			return "extra directories must be absolute paths"
		case filepath.Clean(dir) != dir:
			return "extra directories must be clean absolute paths"
		case slices.Contains(p.AddDirs[:i], dir):
			return "duplicate extra directory"
		}
	}
	return ""
}

func (p LaunchProfile) equal(other LaunchProfile) bool {
	return p.AllowShipitCLI == other.AllowShipitCLI && p.ShipitMCP == other.ShipitMCP && p.Model == other.Model && p.Effort == other.Effort && p.Permission == other.Permission &&
		p.Sandbox == other.Sandbox && p.Approval == other.Approval && slices.Equal(p.AddDirs, other.AddDirs)
}

// Empty reports whether the profile sets nothing.
func (p LaunchProfile) Empty() bool {
	return !p.AllowShipitCLI && !p.ShipitMCP && p.Model == "" && p.Effort == "" && p.Permission == "" && p.Sandbox == "" && p.Approval == "" && len(p.AddDirs) == 0
}

// over fills each field p leaves empty from base.
func (p LaunchProfile) over(base LaunchProfile) LaunchProfile {
	pick := func(value, fallback string) string {
		if value != "" {
			return value
		}
		return fallback
	}
	dirs := p.AddDirs
	if len(dirs) == 0 {
		dirs = base.AddDirs
	}
	return LaunchProfile{AllowShipitCLI: p.AllowShipitCLI || base.AllowShipitCLI, ShipitMCP: p.ShipitMCP || base.ShipitMCP, Model: pick(p.Model, base.Model), Effort: pick(p.Effort, base.Effort),
		Permission: pick(p.Permission, base.Permission), Sandbox: pick(p.Sandbox, base.Sandbox),
		Approval: pick(p.Approval, base.Approval), AddDirs: slices.Clone(dirs)}
}

func launchProblem(launch map[Harness]HarnessLaunch) string {
	for h, settings := range launch {
		if problem := settings.Default.Problem(h); problem != "" {
			return problem
		}
		for phase, profile := range settings.Phases {
			if !slices.Contains(LaunchPhases, phase) {
				return "unknown launch phase"
			}
			if problem := profile.Problem(h); problem != "" {
				return problem
			}
		}
	}
	return ""
}

// Launch resolves the profile a phase's session in harness h starts with:
// each field from the phase override, else the harness's project default;
// the model, last, from the phase role's route when it names harness h.
func (cfg Config) Launch(id project.ID, h Harness, phase string) LaunchProfile {
	settings := cfg.document.Projects[id].Launch[h]
	profile := settings.Phases[phase].over(settings.Default)
	if profile.Model == "" {
		effective, _ := cfg.Project(id)
		if route, ok := effective.Roles[phaseRoles[phase]]; ok && route.Harness == h {
			profile.Model = route.Model
		}
	}
	return profile
}

// LaunchSettings is a copy of a project's stored launch settings.
func (cfg Config) LaunchSettings(id project.ID) map[Harness]HarnessLaunch {
	stored := cfg.document.Projects[id].Launch
	copied := make(map[Harness]HarnessLaunch, len(stored))
	for h, settings := range stored {
		phases := make(map[string]LaunchProfile, len(settings.Phases))
		for phase, profile := range settings.Phases {
			phases[phase] = profile.over(LaunchProfile{})
		}
		copied[h] = HarnessLaunch{Default: settings.Default.over(LaunchProfile{}), Phases: phases}
	}
	return copied
}

// MissingDir is the first extra directory that is not an existing
// directory, or nothing.
func (p LaunchProfile) MissingDir() string {
	for _, dir := range p.AddDirs {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			return dir
		}
	}
	return ""
}

// Summary describes the profile for people, such as
// "opus · effort high · plan mode · +2 dirs", or nothing when it sets nothing.
func (p LaunchProfile) Summary() string {
	var parts []string
	if p.Model != "" {
		parts = append(parts, p.Model)
	}
	if p.Effort != "" {
		parts = append(parts, "effort "+p.Effort)
	}
	if p.Permission != "" {
		parts = append(parts, p.Permission+" mode")
	}
	if p.Sandbox == "danger-full-access" {
		parts = append(parts, "full access")
	} else if p.Sandbox != "" {
		parts = append(parts, p.Sandbox)
	}
	if p.Approval != "" {
		parts = append(parts, "approval "+p.Approval)
	}
	switch n := len(p.AddDirs); {
	case n == 1:
		parts = append(parts, "+1 dir")
	case n > 1:
		parts = append(parts, fmt.Sprintf("+%d dirs", n))
	}
	return strings.Join(parts, " · ")
}

// LaunchChange sets or clears fields of one profile: the harness default,
// or the override of Phase. Set fields replace the stored ones; AddDirs,
// when given, replaces the list. Unset names fields to clear; with Clear
// the whole profile is removed.
type LaunchChange struct {
	Harness Harness
	Phase   string
	Set     LaunchProfile
	Unset   []string
	Clear   bool
	// Revision, when given, must match the configuration's current Revision.
	Revision string
}

// LaunchFields are the field names LaunchChange.Unset accepts.
var LaunchFields = []string{"model", "effort", "permission", "sandbox", "approval", "add-dirs"}

// LaunchSettingError is a launch change Shipit refuses, and why.
type LaunchSettingError string

func (e LaunchSettingError) Error() string { return string(e) }

// Revision identifies the exact configuration content a change was read from.
func Revision(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:12])
}

func (change LaunchChange) apply(cfg Config, id project.ID) (Config, bool, error) {
	if change.Harness != Codex && change.Harness != ClaudeCode ||
		change.Phase != "" && !slices.Contains(LaunchPhases, change.Phase) {
		return Config{}, false, LaunchSettingError("unknown harness or phase")
	}
	for _, field := range change.Unset {
		if !slices.Contains(LaunchFields, field) {
			return Config{}, false, LaunchSettingError("unknown field " + field)
		}
	}
	doc := cfg.document
	current, registered := doc.Projects[id]
	if !registered {
		return Config{}, false, ErrUnregistered
	}
	settings := current.Launch[change.Harness]
	profile := settings.Default
	if change.Phase != "" {
		profile = settings.Phases[change.Phase]
	}
	updated := change.Set.over(profile)
	if len(change.Set.AddDirs) != 0 {
		updated.AddDirs = dedupe(change.Set.AddDirs)
	}
	for _, field := range change.Unset {
		switch field {
		case "model":
			updated.Model = ""
		case "effort":
			updated.Effort = ""
		case "permission":
			updated.Permission = ""
		case "sandbox":
			updated.Sandbox = ""
		case "approval":
			updated.Approval = ""
		default: // add-dirs
			updated.AddDirs = nil
		}
	}
	if change.Clear {
		updated = LaunchProfile{}
	}
	if problem := updated.Problem(change.Harness); problem != "" {
		return Config{}, false, LaunchSettingError(problem)
	}
	if updated.equal(profile) {
		return cfg, false, nil
	}
	settings.Phases = maps.Clone(settings.Phases)
	switch {
	case change.Phase == "":
		settings.Default = updated
	case updated.Empty():
		delete(settings.Phases, change.Phase)
	default:
		if settings.Phases == nil {
			settings.Phases = make(map[string]LaunchProfile)
		}
		settings.Phases[change.Phase] = updated
	}
	current.Launch = maps.Clone(current.Launch)
	if settings.Default.Empty() && len(settings.Phases) == 0 {
		delete(current.Launch, change.Harness)
	} else {
		if current.Launch == nil {
			current.Launch = make(map[Harness]HarnessLaunch)
		}
		current.Launch[change.Harness] = settings
	}
	doc.Projects = maps.Clone(doc.Projects)
	doc.Projects[id] = current
	return Config{document: doc}, true, nil
}

func dedupe(values []string) []string {
	var unique []string
	for _, value := range values {
		if !slices.Contains(unique, value) {
			unique = append(unique, value)
		}
	}
	return unique
}
