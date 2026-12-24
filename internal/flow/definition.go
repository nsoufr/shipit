// Package flow defines development flows and identifies reviewed repository bytes.
package flow

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

const RepositoryFile = "shipit.flow.json"

// ErrWatcherStatusMissing marks a watcher referencing a valid status name absent from its phase.
var ErrWatcherStatusMissing = errors.New("status is not declared")

type Definition struct {
	Phases []Phase `json:"phases"`
	Done   string  `json:"done"`
}

type Phase struct {
	Statuses     []string               `json:"statuses,omitzero"`
	StatusStyles map[string]StatusStyle `json:"status_styles,omitempty"`
	Name         string                 `json:"name"`
	Skills       map[string]string      `json:"skills,omitempty"`
	Worktree     string                 `json:"worktree,omitempty"`
	Autopilot    *Autopilot             `json:"autopilot,omitempty"`
	Watchers     []Watcher              `json:"watchers,omitempty"`
}

type StatusStyle struct {
	Icon  string `json:"icon,omitempty"`
	Color string `json:"color,omitempty"`
}

func validStatusIcon(icon string) bool {
	r, n := utf8.DecodeRuneInString(icon)
	return n == len(icon) && r != utf8.RuneError && unicode.IsPrint(r) && !unicode.IsSpace(r) &&
		!unicode.IsMark(r) && r != '\u2800' && !unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) &&
		ansi.StringWidth(icon) > 0
}

type Autopilot struct {
	Retries     *int    `json:"retries,omitempty"`
	Backoff     *string `json:"backoff,omitempty"`
	Concurrency *int    `json:"concurrency,omitempty"`
	Skill       string  `json:"skill"`
	Harness     string  `json:"harness"`
	Default     string  `json:"default,omitempty"`
	Script      string  `json:"script,omitempty"`
	Timeout     *string `json:"timeout,omitempty"`
}

// RunLimit returns how long one run of the phase's skill may take.
func (a Autopilot) RunLimit() time.Duration {
	if a.Timeout == nil {
		return 30 * time.Minute
	}
	limit, _ := time.ParseDuration(*a.Timeout)
	return limit
}

// RetryPolicy returns the automatic retry limit and the initial backoff.
func (a Autopilot) RetryPolicy() (int, time.Duration) {
	retries, delay := 5, time.Minute
	if a.Retries != nil {
		retries = *a.Retries
	}
	if a.Backoff != nil {
		delay, _ = time.ParseDuration(*a.Backoff)
	}
	return retries, delay
}

type Watcher struct {
	Script   string   `json:"script"`
	Args     []string `json:"args,omitempty"`
	Interval string   `json:"interval"`
	Timeout  string   `json:"timeout,omitempty"`
	Statuses []string `json:"statuses,omitempty"`
}

var namePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

func ValidName(name string) bool { return namePattern.MatchString(name) }

var defaultStatuses = []string{"queued", "running", "waiting_for_user", "blocked", "failed", "complete"}

func ValidStatus(status string) bool {
	return slices.Contains(defaultStatuses, status)
}

func (p Phase) EffectiveStatuses() []string {
	if p.Statuses == nil {
		return slices.Clone(defaultStatuses)
	}
	return slices.Clone(p.Statuses)
}

func (d Definition) AllowsStatus(phase, status string) bool {
	for _, p := range d.Phases {
		if p.Name == phase {
			return slices.Contains(p.EffectiveStatuses(), status)
		}
	}
	return false
}

func Default() Definition {
	return Definition{Phases: []Phase{
		{Name: "backlog", Skills: map[string]string{"shipit-investigate": "shipit-investigate/SKILL.md"}},
		{Name: "shaping", Skills: map[string]string{"shipit-shape": "shipit-shape/SKILL.md"}},
		{Name: "build", Skills: map[string]string{"shipit-delegate": "shipit-delegate/SKILL.md"}},
		{Name: "qa", Skills: map[string]string{"shipit-qa": "shipit-qa/SKILL.md"}},
		{Name: "ship", Skills: map[string]string{"shipit-ship": "shipit-ship/SKILL.md"}},
		{Name: "tad", Skills: map[string]string{"shipit-tad": "shipit-tad/SKILL.md"}},
	}, Done: "ship"}
}

func (d Definition) Names() []string {
	names := make([]string, len(d.Phases))
	for i, phase := range d.Phases {
		names[i] = phase.Name
	}
	return names
}

func (d Definition) Validate() error {
	if len(d.Phases) == 0 || len(d.Phases) > 32 {
		return fmt.Errorf("flow requires 1 to 32 phases")
	}
	names := make(map[string]bool, len(d.Phases))
	for i, p := range d.Phases {
		if !ValidName(p.Name) || p.Name == "overview" || names[p.Name] {
			return fmt.Errorf("phase %d has an invalid, reserved or duplicate name", i+1)
		}
		names[p.Name] = true
		if err := p.validate(p.Name == d.Done); err != nil {
			return fmt.Errorf("phase %s: %w", p.Name, err)
		}
	}
	if !names[d.Done] {
		return fmt.Errorf("done must name a phase")
	}
	return nil
}

func (p Phase) validate(done bool) error {
	statuses := p.EffectiveStatuses()
	if len(statuses) < 1 || len(statuses) > 32 {
		return fmt.Errorf("requires 1 to 32 statuses")
	}
	for i, status := range statuses {
		if !ValidName(status) || slices.Contains(statuses[:i], status) {
			return fmt.Errorf("invalid or duplicate status %q", status)
		}
	}
	for status, style := range p.StatusStyles {
		if !slices.Contains(statuses, status) {
			return fmt.Errorf("status_styles refers to undeclared status %q", status)
		}
		if style == (StatusStyle{}) {
			return fmt.Errorf("status %q requires an icon or color", status)
		}
		if style.Icon != "" && !validStatusIcon(style.Icon) {
			return fmt.Errorf("status %q icon must be one visible character", status)
		}
		switch style.Color {
		case "", "dim", "warning", "failure", "success":
		default:
			return fmt.Errorf("status %q color must be dim, warning, failure or success", status)
		}
	}
	required := []string{"queued"}
	if done {
		required = append(required, "complete")
	}
	if p.Autopilot != nil {
		required = append(required, "running", "failed", "blocked")
	}
	for _, status := range required {
		if !slices.Contains(statuses, status) {
			return fmt.Errorf("requires status %q", status)
		}
	}
	if p.Worktree != "" && p.Worktree != "isolated" && p.Worktree != "main" {
		return fmt.Errorf("worktree must be isolated or main")
	}
	if len(p.Skills) > 16 || len(p.Watchers) > 16 {
		return fmt.Errorf("at most 16 skills and 16 watchers are allowed")
	}
	for name, file := range p.Skills {
		if !ValidName(name) || !validFile(file) || path.Base(file) != "SKILL.md" {
			return fmt.Errorf("skills must have valid names and relative SKILL.md paths")
		}
	}
	if a := p.Autopilot; a != nil {
		retries, delay := a.RetryPolicy()
		if retries < 0 || retries > 10 {
			return fmt.Errorf("autopilot retries must be an integer from 0 to 10")
		}
		if delay < 10*time.Second || delay > time.Hour {
			return fmt.Errorf("autopilot backoff must be a duration from 10s to 1h")
		}
		if limit := a.RunLimit(); limit < time.Minute || limit > 24*time.Hour {
			return fmt.Errorf("autopilot timeout must be a duration from 1m to 24h")
		}
		if _, found := p.Skills[a.Skill]; !found {
			return fmt.Errorf("autopilot skill must name a skill of this phase")
		}
		if a.Harness != "codex" && a.Harness != "claude-code" {
			return fmt.Errorf("autopilot harness must be codex or claude-code")
		}
		if a.Concurrency != nil && *a.Concurrency < 1 || a.Default != "" && a.Default != "on" && a.Default != "off" {
			return fmt.Errorf("autopilot requires positive concurrency and default on or off")
		}
		if a.Script != "" && !validFile(a.Script) {
			return fmt.Errorf("autopilot script must be a relative file path")
		}
	}
	for i, w := range p.Watchers {
		interval, _ := time.ParseDuration(w.Interval)
		if !validFile(w.Script) || interval < 10*time.Second || w.Timeout != "" && !positiveDuration(w.Timeout) ||
			slices.ContainsFunc(w.Args, func(arg string) bool { return strings.ContainsRune(arg, 0) }) {
			return fmt.Errorf("watcher %d needs a relative script, valid arguments and an interval of at least 10 seconds and a positive timeout", i+1)
		}
		for j, status := range w.Statuses {
			declared := slices.Contains(statuses, status)
			if !declared && ValidName(status) {
				return fmt.Errorf("watcher %d requires status %q: %w", i+1, status, ErrWatcherStatusMissing)
			}
			if !declared || slices.Contains(w.Statuses[:j], status) {
				return fmt.Errorf("watcher %d has an invalid or duplicate status %q", i+1, status)
			}
		}
	}
	return nil
}

func positiveDuration(value string) bool {
	duration, err := time.ParseDuration(value)
	return err == nil && duration > 0
}

func validFile(file string) bool {
	file = strings.TrimPrefix(file, "./")
	return file != "" && file != "." && file != ".." && file != RepositoryFile &&
		len(file) <= 240 && path.Clean(file) == file && !path.IsAbs(file) && !strings.HasPrefix(file, "../") &&
		!slices.Contains(strings.Split(file, "/"), ".git") && !strings.ContainsAny(file, "\\\x00\r\n")
}

func (p Phase) files() []string {
	var files []string
	for _, file := range p.Skills {
		files = append(files, strings.TrimPrefix(file, "./"))
	}
	if a := p.Autopilot; a != nil && a.Script != "" {
		files = append(files, strings.TrimPrefix(a.Script, "./"))
	}
	for _, watcher := range p.Watchers {
		files = append(files, strings.TrimPrefix(watcher.Script, "./"))
	}
	return files
}
