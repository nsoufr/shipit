package config

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
)

type Backend string
type Harness string

const (
	Local   Backend = "local"
	Todoist Backend = "todoist"

	Codex      Harness = "codex"
	ClaudeCode Harness = "claude-code"

	configVersion = 1
	maxConfigSize = 1 << 20
)

// Route selects a harness and optionally an explicit model.
type Route struct {
	Harness Harness `json:"harness"`
	Model   string  `json:"model"`
}

// Project contains effective settings after applying repository-specific overrides.
type Project struct {
	Backend     Backend          `json:"backend"`
	Concurrency int              `json:"concurrency"`
	Roles       map[string]Route `json:"roles"`
}

// ValidLocal checks the effective settings in a local onboarding receipt.
func (p Project) ValidLocal() bool {
	return p.Backend == Local && p.Concurrency > 0 && p.Roles != nil && routeProblem(p.Roles) == ""
}

type Config struct {
	document configDocument
}

type configDocument struct {
	Version            int                            `json:"version"`
	Backend            Backend                        `json:"backend"`
	ProjectConcurrency int                            `json:"project_concurrency"`
	GlobalConcurrency  int                            `json:"global_concurrency"`
	Roles              map[string]Route               `json:"roles"`
	Projects           map[project.ID]projectOverride `json:"projects"`
	Flows              map[string]flow.Definition     `json:"flows,omitempty"`
	// QuotaWarningPercent is the account quota use the overview warns at.
	QuotaWarningPercent *int `json:"quota_warning_percent,omitempty"`
}

type projectOverride struct {
	Flow        string           `json:"flow,omitempty"`
	Backend     *Backend         `json:"backend,omitempty"`
	Concurrency *int             `json:"concurrency,omitempty"`
	BuildSCM    *BuildSCM        `json:"build_scm,omitempty"`
	TADOffsets  []int64          `json:"tad_offsets_seconds,omitempty"`
	Roles       map[string]Route `json:"roles"`
	// Launch is how the overview starts each harness's sessions.
	Launch map[Harness]HarnessLaunch `json:"launch,omitempty"`
}

var (
	ErrInvalid = errors.New("invalid Shipit configuration")
	ErrRead    = errors.New("cannot read Shipit configuration")
	// ErrUnregistered is a project without an entry in the configuration.
	ErrUnregistered = errors.New("project is not in the Shipit configuration")
	// ErrRevision is a change read from a configuration that has since changed.
	ErrRevision = errors.New("configuration changed since it was read")
)

// Load reads a versioned user configuration, or uses defaults if the file is absent.
func Load(path string) (Config, error) {
	cfg, _, err := LoadRevision(path)
	return cfg, err
}

// LoadRevision is Load that also returns the Revision of the content read.
func LoadRevision(path string) (Config, string, error) {
	// A nonblocking open lets us reject a FIFO before attempting to read it.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) // #nosec G304 -- The local user chooses the configuration path, including symlinks to other directories.
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && configAbsent(path) {
			return Config{document: defaultDocument()}, Revision(nil), nil
		}
		return Config{}, "", ErrRead
	}
	defer file.Close()
	if stat, err := file.Stat(); err != nil || !stat.Mode().IsRegular() {
		return Config{}, "", ErrRead
	}
	data, err := io.ReadAll(io.LimitReader(file, maxConfigSize+1))
	if err != nil || len(data) > maxConfigSize {
		return Config{}, "", ErrRead
	}
	cfg, err := parseConfig(data)
	return cfg, Revision(data), err
}

func defaultDocument() configDocument {
	return configDocument{Version: configVersion, Backend: Local, ProjectConcurrency: 20}
}

func parseConfig(data []byte) (Config, error) {
	document := defaultDocument()
	document.Version = 0
	if !nonNullJSON(data) || json.Unmarshal(data, &document, json.RejectUnknownMembers(true)) != nil {
		// Decoder errors can quote field names and values from the file.
		return Config{}, fmt.Errorf("%w: malformed, unknown or mistyped JSON field", ErrInvalid)
	}
	if err := document.validate(); err != nil {
		return Config{}, err
	}
	return Config{document: document}, nil
}

// configAbsent starts at the missing file and walks back to the first directory
// the OS can resolve. Lstat detects a dangling link at the first broken lookup.
func configAbsent(path string) bool {
	for {
		path = strings.TrimRight(path, "/")
		if _, err := os.Lstat(path); path == "" || !errors.Is(err, fs.ErrNotExist) {
			return false
		}
		parent, _ := filepath.Split(path)
		// Split retains the separator and preserves symlink and dot segments.
		if _, err := os.Stat(parent + "."); !errors.Is(err, fs.ErrNotExist) {
			return err == nil
		}
		path = parent
	}
}

// nonNullJSON prevents a literal null from silently resetting a typed field or
// clearing an override. Optional fields are represented by omission.
func nonNullJSON(data []byte) bool {
	decoder := jsontext.NewDecoder(bytes.NewReader(data))
	for {
		token, err := decoder.ReadToken()
		switch {
		case errors.Is(err, io.EOF):
			return true
		case err != nil || token.Kind() == 'n':
			return false
		}
	}
}

// GlobalLimit returns zero when the global execution limit is unlimited.
func (cfg Config) GlobalLimit() int {
	return cfg.document.GlobalConcurrency
}

// DefaultQuotaWarningPercent is the quota use the overview warns at unless
// the configuration sets quota_warning_percent.
const DefaultQuotaWarningPercent = 80

// QuotaWarningPercent is the account quota use, in percent, at which the
// overview shows a warning.
func (cfg Config) QuotaWarningPercent() int {
	if cfg.document.QuotaWarningPercent == nil {
		return DefaultQuotaWarningPercent
	}
	return *cfg.document.QuotaWarningPercent
}

// Project returns effective settings and whether the repository has a configured
// entry. The settings map can be edited independently of the loaded configuration.
func (cfg Config) Project(id project.ID) (Project, bool) {
	override, registered := cfg.document.Projects[id]
	result := Project{
		Backend:     cfg.document.Backend,
		Concurrency: cfg.document.ProjectConcurrency,
		Roles:       make(map[string]Route, len(cfg.document.Roles)+len(override.Roles)),
	}
	if override.Backend != nil {
		result.Backend = *override.Backend
	}
	if override.Concurrency != nil {
		result.Concurrency = *override.Concurrency
	}
	maps.Copy(result.Roles, cfg.document.Roles)
	maps.Copy(result.Roles, override.Roles)
	return result, registered
}

// Flow returns the named user flow or the built-in definition for old configurations.
func (cfg Config) Flow(id project.ID) (string, flow.Definition) {
	name := cfg.document.Projects[id].Flow
	if name == "" || name == "default" {
		return "default", flow.Default()
	}
	return name, cfg.document.Flows[name]
}

func (doc configDocument) validate() error {
	switch {
	case doc.Version != configVersion:
		return fmt.Errorf("%w: version must be 1", ErrInvalid)
	case !validBackend(doc.Backend):
		return fmt.Errorf("%w: backend must be local or todoist", ErrInvalid)
	case doc.ProjectConcurrency < 1:
		return fmt.Errorf("%w: project_concurrency must be positive", ErrInvalid)
	case doc.GlobalConcurrency < 0:
		return fmt.Errorf("%w: global_concurrency must be nonnegative", ErrInvalid)
	case doc.QuotaWarningPercent != nil && (*doc.QuotaWarningPercent < 1 || *doc.QuotaWarningPercent > 100):
		return fmt.Errorf("%w: quota_warning_percent must be from 1 to 100", ErrInvalid)
	}
	if problem := routeProblem(doc.Roles); problem != "" {
		return fmt.Errorf("%w: roles: %s", ErrInvalid, problem)
	}
	for _, name := range slices.Sorted(maps.Keys(doc.Flows)) {
		if !flow.ValidName(name) || name == "default" {
			return fmt.Errorf("%w: invalid or reserved flow name", ErrInvalid)
		}
		if err := doc.Flows[name].Validate(); err != nil {
			return fmt.Errorf("%w: flow %s: %w", ErrInvalid, name, err)
		}
	}
	for id, override := range doc.Projects {
		switch {
		case override.Flow != "" && override.Flow != "default" && len(doc.Flows[override.Flow].Phases) == 0:
			return fmt.Errorf("%w: project flow must name a configured flow", ErrInvalid)
		case !id.Valid():
			return fmt.Errorf("%w: invalid project identity key", ErrInvalid)
		case override.Backend != nil && !validBackend(*override.Backend):
			return fmt.Errorf("%w: project backend must be local or todoist", ErrInvalid)
		case !ValidTADOffsets(override.TADOffsets):
			return fmt.Errorf("%w: invalid project TAD offsets", ErrInvalid)
		case override.Concurrency != nil && *override.Concurrency < 1:
			return fmt.Errorf("%w: project concurrency must be positive", ErrInvalid)
		case override.BuildSCM != nil && !override.BuildSCM.Valid():
			return fmt.Errorf("%w: invalid project Build SCM binding", ErrInvalid)
		}
		if problem := routeProblem(override.Roles); problem != "" {
			return fmt.Errorf("%w: project roles: %s", ErrInvalid, problem)
		}
		if problem := launchProblem(override.Launch); problem != "" {
			return fmt.Errorf("%w: project launch: %s", ErrInvalid, problem)
		}
	}
	return nil
}

func validBackend(backend Backend) bool {
	return backend == Local || backend == Todoist
}

func routeProblem(routes map[string]Route) string {
	for role, route := range routes {
		switch {
		case !validRouteText(role):
			return "invalid role name"
		case route.Harness != Codex && route.Harness != ClaudeCode:
			return "harness must be codex or claude-code"
		case route.Model != "" && !validRouteText(route.Model):
			return "invalid model name"
		}
	}
	return ""
}

func validRouteText(value string) bool {
	return value != "" && utf8.ValidString(value) && strings.TrimSpace(value) == value && strings.IndexFunc(value, unicode.IsControl) < 0
}

// TADOffsets returns the configured windows or the default deployment schedule.
func (cfg Config) TADOffsets(id project.ID) []int64 {
	offsets := cfg.document.Projects[id].TADOffsets
	if len(offsets) == 0 {
		return []int64{0, 3600, 86400}
	}
	return slices.Clone(offsets)
}
