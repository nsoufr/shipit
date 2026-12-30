package skills

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"golang.org/x/sys/unix"
)

// Target identifies a harness's personal skill installation.
type Target string

const (
	Codex  Target = "codex"
	Claude Target = "claude"
)

// Status describes the observed result of one target or skill.
type Status string

const (
	Complete    Status = "complete"
	Incomplete  Status = "incomplete"
	Unavailable Status = "unavailable"
	Installed   Status = "installed"
	Updated     Status = "updated"
	Unchanged   Status = "unchanged"
	Conflict    Status = "conflict"
	Replaced    Status = "replaced"
	Kept        Status = "kept"
	Failed      Status = "failed"
	Uncertain   Status = "uncertain"
)

var (
	ErrOptions = errors.New("invalid skill installation options")
	errUnsafe  = errors.New("unsafe skill path")
	errChanged = errors.New("skill changed during installation")
)

// Override supplies a trusted, absolute executable and/or an explicit pair
// of personal roots. LegacyDir is the older skills root for Codex and the
// personal commands root for Claude. The installer never writes LegacyDir.
type Override struct {
	Executable string
	SkillsDir  string
	LegacyDir  string
	// checkout is the project worktree whose tracked links discovery may follow.
	checkout string
}

// Options selects targets and an absolute Shipit backup directory outside
// all personal skill and command roots. Empty Targets attempts both harnesses.
type Options struct {
	Project   *ProjectInstall
	BackupDir string
	Targets   []Target
	Overrides map[Target]Override
	// ProtectedDirs are checkout and Git metadata paths outside install targets.
	ProtectedDirs []string
	// Conflicts decides conflicting skills; Ask answers them for AskConflicts.
	// Install calls Ask while it holds the target's writer lock.
	Conflicts Policy
	Ask       func(context.Context, SkillConflict) Decision
}

// TargetResult distinguishes discovery failures from mixed skill outcomes.
type TargetResult struct {
	Target        Target        `json:"target"`
	Status        Status        `json:"status"`
	SkillsDir     string        `json:"skills_dir"`
	LegacyDir     string        `json:"legacy_dir"`
	Version       string        `json:"version,omitempty"`
	BundleVersion int           `json:"bundle_version"`
	Skills        []SkillResult `json:"skills,omitempty"`
	Error         string        `json:"error,omitempty"`
}

// SkillResult reports the destination, retained backup or conflict, and
// unmodified companions in the skill directory.
type SkillResult struct {
	Name         string        `json:"name"`
	Status       Status        `json:"status"`
	Path         string        `json:"path"`
	BackupPath   string        `json:"backup_path,omitempty"`
	ConflictPath string        `json:"conflict_path,omitempty"`
	Reason       Reason        `json:"reason,omitempty"`
	KeptPath     string        `json:"kept_path,omitempty"`
	Replaced     []Replacement `json:"replaced,omitempty"`
	Companions   []string      `json:"companions,omitempty"`
	Error        string        `json:"error,omitempty"`
}

type targetPolicy struct {
	probe      func(context.Context, string) (string, error)
	configEnv  string
	configName string
	legacyName string
}

var policies = map[Target]targetPolicy{
	Codex: {
		probe: func(ctx context.Context, executable string) (string, error) {
			c, err := harness.DiscoverCodex(ctx, executable)
			return c.Version, err
		},
		configEnv: "CODEX_HOME", configName: ".codex", legacyName: "skills",
	},
	Claude: {
		probe: func(ctx context.Context, executable string) (string, error) {
			c, err := harness.DiscoverClaude(ctx, executable)
			return c.Version, err
		},
		configEnv: "CLAUDE_CONFIG_DIR", configName: ".claude", legacyName: "commands",
	},
}

var supported = []Target{Codex, Claude}

type environment struct {
	homeDir func() (string, error)
	getenv  func(string) string
}

func defaults() environment {
	return environment{homeDir: os.UserHomeDir, getenv: os.Getenv}
}

// ValidateOptions checks resolved roots before other onboarding changes.
func ValidateOptions(opts Options) error {
	_, _, err := resolveOptions(opts, defaults())
	return err
}

// Install validates the bundle and options before any mutation. It returns
// discovery and write outcomes per target. A top-level error means the bundle
// or options could not be validated and no targets were attempted.
func Install(ctx context.Context, opts Options) ([]TargetResult, error) {
	if opts.Project == nil {
		return nil, fmt.Errorf("%w: an installation requires a project worktree", ErrOptions)
	}
	return installBundle(ctx, opts, embedded, defaults())
}

func installBundle(ctx context.Context, opts Options, source fs.FS, env environment) ([]TargetResult, error) {
	b, err := loadBundle(source)
	if err != nil {
		return nil, err
	}
	return install(ctx, opts, b, env)
}

func install(ctx context.Context, opts Options, b bundle, env environment) ([]TargetResult, error) {
	targets, roots, err := resolveOptions(opts, env)
	if err != nil {
		return nil, err
	}
	if p := opts.Project; p != nil {
		b, err = projectBundle(p.Source, p.Definition, b)
		if err != nil {
			return nil, err
		}
	}
	results := make([]TargetResult, 0, len(targets))
	for _, target := range targets {
		results = append(results, installTarget(ctx, target, roots[target], opts, b))
	}
	return results, nil
}

func resolveOptions(opts Options, env environment) ([]Target, map[Target]Override, error) {
	if !validRoot(opts.BackupDir) {
		return nil, nil, fmt.Errorf("%w: an absolute Shipit backup directory is required", ErrOptions)
	}
	targets := opts.Targets
	if len(targets) == 0 {
		targets = supported
	}
	for i, target := range targets {
		if _, ok := policies[target]; !ok || slices.Contains(targets[:i], target) {
			return nil, nil, fmt.Errorf("%w: unknown or repeated target %q", ErrOptions, target)
		}
	}
	for target := range opts.Overrides {
		if _, ok := policies[target]; !ok {
			return nil, nil, fmt.Errorf("%w: unknown target override %q", ErrOptions, target)
		}
	}

	roots := make(map[Target]Override, len(supported))
	active := []string{opts.BackupDir}
	protected := opts.ProtectedDirs
	if p := opts.Project; p != nil {
		protected = append(slices.Clone(protected), p.Tree.Root, p.Tree.CommonDir)
	}
	for _, target := range supported {
		override := opts.Overrides[target]
		if p := opts.Project; p != nil {
			root := projectRoots(p.Tree, target)
			if override.SkillsDir != "" || override.LegacyDir != "" || override.Executable != "" && !validRoot(override.Executable) {
				return nil, nil, fmt.Errorf("%w: project skill directories are fixed and executables must be absolute", ErrOptions)
			}
			root.Executable = override.Executable
			roots[target] = root
			continue
		}
		root, err := resolveTarget(target, override, env)
		if err != nil {
			return nil, nil, err
		}
		roots[target] = root
		active = append(active, root.SkillsDir)
		if target != Codex || root.LegacyDir != root.SkillsDir {
			active = append(active, root.LegacyDir)
		}
	}
	if len(protected) != 0 {
		if err := project.CheckWritePaths(protected, active...); err != nil {
			return nil, nil, err
		}
	}
	if err := distinctRoots(active); err != nil {
		return nil, nil, err
	}
	return targets, roots, nil
}

func resolveTarget(target Target, root Override, env environment) (Override, error) {
	if root.SkillsDir == "" && root.LegacyDir == "" {
		policy := policies[target]
		config := env.getenv(policy.configEnv)
		var home string
		if target == Codex || config == "" {
			var err error
			home, err = env.homeDir()
			if err != nil || !validRoot(home) {
				return Override{}, fmt.Errorf("%w: resolve personal home for %s", ErrOptions, target)
			}
		}
		if config == "" {
			config = filepath.Join(home, policy.configName)
		}
		if !validRoot(config) {
			return Override{}, fmt.Errorf("%w: %s must name an absolute canonical path", ErrOptions, policy.configEnv)
		}
		root.SkillsDir = filepath.Join(config, "skills")
		root.LegacyDir = filepath.Join(config, policy.legacyName)
		if target == Codex {
			root.SkillsDir = filepath.Join(home, ".agents", "skills")
		}
	}
	if !validRoot(root.SkillsDir) || !validRoot(root.LegacyDir) ||
		root.Executable != "" && !validRoot(root.Executable) {
		return Override{}, fmt.Errorf("%w: %s roots and executable override must be absolute canonical paths", ErrOptions, target)
	}
	return root, nil
}

// PersonalSkillCurrent reports, read-only, whether the target's personal
// skills root holds the intact current bundled version of a skill. The root
// is where Install writes without overrides, or an explicit absolute
// skillsDir. It opens the root and skill as Install does and accepts only a
// receipt naming the current bundle version whose digest matches the bytes.
func PersonalSkillCurrent(target Target, name, skillsDir string) bool {
	return personalSkillCurrent(target, name, skillsDir, embedded, defaults())
}

func personalSkillCurrent(target Target, name, skillsDir string, source fs.FS, env environment) bool {
	b, err := loadBundle(source)
	if _, known := b.files[name]; err != nil || !known || policies[target].probe == nil {
		return false
	}
	if skillsDir == "" {
		root, err := resolveTarget(target, Override{}, env)
		if err != nil {
			return false
		}
		skillsDir = root.SkillsDir
	} else if !validRoot(skillsDir) {
		return false
	}
	root, err := openDirectory(skillsDir, false)
	if err != nil {
		return false
	}
	defer root.Close()
	dir, err := openChild(root, name)
	if err != nil {
		return false
	}
	defer dir.Close()
	data, err := readInstalled(dir)
	return err == nil && b.installedVersion(name, data) == b.manifest.Version
}

func validRoot(path string) bool {
	return filepath.IsAbs(path) && path != "/" && filepath.Clean(path) == path &&
		utf8.ValidString(path) && !strings.ContainsFunc(path, unicode.IsControl)
}

func distinctRoots(paths []string) error {
	var previous []string
	for _, path := range paths {
		resolved, err := resolveAlias(path)
		if err != nil {
			return fmt.Errorf("%w: inspect root %q: %w", ErrOptions, path, err)
		}
		for _, other := range previous {
			if atOrBelow(resolved, other) || atOrBelow(other, resolved) {
				return fmt.Errorf("%w: overlapping backup or harness roots %q and %q", ErrOptions, path, other)
			}
		}
		previous = append(previous, resolved)
	}
	return nil
}

// Resolve existing ancestors even when the final path is absent. This check
// detects aliases for overlap detection, never for selecting a write path.
func resolveAlias(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		if _, lookup := os.Lstat(path); errors.Is(lookup, fs.ErrNotExist) {
			parent, err := resolveAlias(filepath.Dir(path))
			return filepath.Join(parent, filepath.Base(path)), err
		}
	}
	return resolved, err
}

func atOrBelow(path, parent string) bool {
	for ; path != "/"; path = filepath.Dir(path) {
		if strings.EqualFold(path, parent) {
			return true
		}
	}
	return false
}

func installTarget(ctx context.Context, target Target, roots Override, opts Options, b bundle) TargetResult {
	result := TargetResult{Target: target, SkillsDir: roots.SkillsDir, LegacyDir: roots.LegacyDir, BundleVersion: b.manifest.Version}
	if opts.Project == nil || !opts.Project.Automatic {
		version, err := policies[target].probe(ctx, roots.Executable)
		if err != nil {
			result.Status, result.Error = Unavailable, err.Error()
			return result
		}
		result.Version = version
	}
	var err error
	if len(b.manifest.Skills) != 0 {
		result.Skills, err = installPersonal(ctx, target, roots, opts, b)
	}
	if err != nil {
		result.Status, result.Error = Incomplete, err.Error()
		return result
	}
	result.Status = Complete
	for _, skill := range result.Skills {
		if skill.Status == Conflict || skill.Status == Failed || skill.Status == Uncertain {
			result.Status = Incomplete
		}
	}
	return result
}

func installPersonal(ctx context.Context, target Target, roots Override, opts Options, b bundle) ([]SkillResult, error) {
	root, err := openDirectory(roots.SkillsDir, true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := unix.Flock(int(root.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("lock skills directory %q: %w", roots.SkillsDir, err)
	}

	// Inspect both roots while holding the writer lock. Legacy locations remain
	// read-only and independent of this installation.
	conflicts, err := personalConflicts(target, roots, b)
	if err != nil {
		return nil, err
	}
	p := personal{target: target, root: root, roots: roots, opts: opts, bundle: b, conflicts: conflicts, kept: loadKept(opts.BackupDir)}
	results := make([]SkillResult, 0, len(b.manifest.Skills))
	for _, skill := range b.manifest.Skills {
		results = append(results, p.resolve(ctx, skill))
	}
	return results, nil
}

func installSkill(ctx context.Context, root *os.File, backups string, b bundle, skill SkillDigest, result SkillResult) SkillResult {
	if err := ctx.Err(); err != nil {
		return result.fail(Failed, err)
	}
	dir, err := openChild(root, skill.Name)
	if errors.Is(err, fs.ErrNotExist) {
		status, err := publishNew(root, skill.Name, b.installedData(skill))
		return result.finish(status, err)
	}
	if err != nil {
		return result.inspected(err)
	}
	defer dir.Close()
	result.Companions, err = companions(dir, filepath.Dir(result.Path))
	current, readErr := readInstalled(dir)
	if err := errors.Join(err, readErr); err != nil {
		return result.inspected(err)
	}
	switch version := b.installedVersion(skill.Name, current); {
	case version == 0:
		result.Reason = ReasonUnmanaged
		if bytes.Contains(current, []byte(receiptPrefix)) || bytes.Contains(current, []byte(projectReceipt)) {
			result.Reason = ReasonEdited
		}
		return result.finish(Conflict, errors.New("existing skill is unmanaged, edited, or from an unrecognized bundle version"))
	case version == b.manifest.Version:
		result.Status = Unchanged
		return result
	}

	backup, err := retainBackup(backups, skill.Name, current)
	result.BackupPath = backup
	if err != nil {
		return result.fail(Failed, err)
	}
	status, err := publishUpdate(ctx, root, dir, skill.Name, current, b.installedData(skill))
	return result.finish(status, err)
}

func statusFor(err error) Status {
	if errors.Is(err, errUnsafe) || errors.Is(err, errChanged) ||
		errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrNotExist) {
		return Conflict
	}
	return Failed
}

// inspected reports a destination that cannot be read as a skill. Its
// conflicts can be resolved; failures and races during publication cannot.
func (result SkillResult) inspected(err error) SkillResult {
	status := statusFor(err)
	if status == Conflict {
		result.Reason = ReasonUnrecognized
	}
	return result.finish(status, err)
}

func (result SkillResult) finish(status Status, err error) SkillResult {
	if status == Conflict {
		result.ConflictPath = result.Path
	}
	return result.fail(status, err)
}

func (result SkillResult) fail(status Status, err error) SkillResult {
	result.Status = status
	if err != nil {
		result.Error = err.Error()
	}
	return result
}

func sameInstallData(dir *os.File, expected []byte) error {
	actual, err := readInstalled(dir)
	if err != nil {
		return err
	}
	if !bytes.Equal(actual, expected) {
		return errChanged
	}
	return nil
}
