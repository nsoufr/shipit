// Package harness defines the trusted adapter's local process contract.
// An adapter normalizes external stdout records, which carry no authority
// to launch or resume a process, release resources, or change workflow.
package harness

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	MaxLineBytes = 16 << 10
	// MaxProgressLineBytes is the absolute ceiling for one stdout record that
	// the adapter classifies as non-result progress. It stays well inside
	// MaxCaptureBytes, so a single tool record cannot consume the capture.
	MaxProgressLineBytes = 512 << 10
	// MaxClassifyPrefixBytes bounds the leading bytes an adapter inspects to
	// classify a record longer than MaxLineBytes.
	MaxClassifyPrefixBytes = 4 << 10
	MaxObservations        = 256
	MaxCaptureBytes        = 1 << 20
	MaxStdinBytes          = 64 << 10
)

var adapterName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ValidAdapter reports whether name is a stable adapter identifier.
func ValidAdapter(name string) bool { return adapterName.MatchString(name) }

// Invocation comes from trusted local Shipit adapter code. The executable is
// an absolute path, path lookup and shell evaluation are disabled, and Env
// replaces the inherited environment. The daemon selects the directory.
type Invocation struct {
	Adapter    string
	Executable string
	Args       []string
	Env        []string
	// Stdin holds bounded input for this single invocation. The runner does not persist it.
	Stdin       string
	skillPrompt bool
	Timeout     time.Duration
	Decode      func(line []byte) Event
	// Finalize is optional for protocols with more than one provider result.
	// Decode emits progress for those records. After complete bounded stdout,
	// Finalize returns the sole normalized result, or false for an invalid stream.
	Finalize func() (*Result, bool)
	// OversizedProgress is optional. It receives the first MaxClassifyPrefixBytes
	// of a complete record longer than MaxLineBytes and reports whether that
	// prefix identifies a provider progress record that never carries the
	// result. Only then does the runner pass the whole record, up to
	// MaxProgressLineBytes, to Decode. Any other oversized record is invalid.
	OversizedProgress func(prefix []byte) bool
	// SensitiveValues lists known credential bytes, including any encoded
	// representations the adapter permits the harness to print. Adapters
	// must avoid other secret-bearing output and never use it as authority.
	SensitiveValues []string
}

func (i Invocation) Valid() bool {
	if !ValidAdapter(i.Adapter) || !filepath.IsAbs(i.Executable) ||
		strings.ContainsRune(i.Executable, 0) || i.Timeout <= 0 || i.Decode == nil ||
		len(i.Stdin) > promptLimit(i.skillPrompt) || len(i.SensitiveValues) > 32 {
		return false
	}
	for _, arg := range i.Args {
		if strings.ContainsRune(arg, 0) {
			return false
		}
	}
	keys := make(map[string]bool, len(i.Env))
	for _, variable := range i.Env {
		key, _, found := strings.Cut(variable, "=")
		if !found || key == "" || strings.ContainsRune(variable, 0) || keys[key] {
			return false
		}
		keys[key] = true
	}
	for _, value := range i.SensitiveValues {
		if value == "" || len(value) > 4096 || strings.ContainsRune(value, 0) {
			return false
		}
	}
	return true
}

// Command constructs the local process for a validated Invocation. The daemon
// assigns the owned directory and manages launch, cancellation, and completion.
func (i Invocation) Command(ctx context.Context) *exec.Cmd {
	cmd := localCommand(ctx, i.Executable, i.Args, i.Env)
	if i.Stdin != "" {
		cmd.Stdin = strings.NewReader(i.Stdin)
	}
	return cmd
}

func localCommand(ctx context.Context, path string, args, env []string) *exec.Cmd {
	// #nosec G204 -- The daemon validates trusted adapter invocations; reopening an ended run uses a discovered absolute executable, fixed and configured options, a verified UUID and a daemon-owned workspace. Read-only capability probes use fixed argv. An overview dispatch passes one non-option prompt operand, and optionally --session-id with a verified UUID, to a discovered absolute claude or codex executable; an overview resume passes only --resume or resume with a verified UUID; either may add the fixed Codex keymap override -c tui.keymap.global.open_agents=[], which a fixed-argv probe checks first.
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append([]string{}, env...)
	return cmd
}

type EventKind string

const (
	EventProgress  EventKind = "progress"
	EventResult    EventKind = "result"
	EventUnknown   EventKind = "unknown"
	EventMalformed EventKind = "malformed"
	EventPartial   EventKind = "partial"
	EventOversized EventKind = "oversized"
	// EventOversizedProgress is a decoded progress record longer than
	// MaxLineBytes. It remains in raw stdout and does not invalidate the stream.
	EventOversizedProgress EventKind = "oversized_progress"
	EventLimit             EventKind = "observation_limit"
)

// Event contains normalized metadata. Free-form output is kept in bounded
// artifacts instead of copying it into every durable observation.
type Event struct {
	Kind   EventKind
	Result *Result
}

type ResultStatus string

const (
	ResultSuccess ResultStatus = "success"
	ResultFailure ResultStatus = "failure"
)

// Continuation is opaque adapter context, scoped to its originating attempt.
type Continuation struct {
	SessionID string `json:"session_id,omitempty"`
	Context   string `json:"context,omitempty"`
}

type Result struct {
	Status       ResultStatus `json:"status"`
	Continuation Continuation `json:"continuation,omitzero"`
}

func (r Result) Valid() bool {
	return (r.Status == ResultSuccess || r.Status == ResultFailure) &&
		validOpaque(r.Continuation.SessionID, 256) && validOpaque(r.Continuation.Context, 1024)
}

func validOpaque(value string, limit int) bool {
	return len(value) <= limit && utf8.ValidString(value) && strings.IndexFunc(value, unicode.IsControl) < 0
}

// DecodeJSONEvent is the synthetic adapter's newline-delimited JSON format.
// Unknown event types remain visible without interpreting their payload.
func DecodeJSONEvent(line []byte) Event {
	var header struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &header) != nil || header.Type == "" {
		return Event{Kind: EventMalformed}
	}
	switch header.Type {
	case string(EventProgress):
		if json.Unmarshal(line, &header, json.RejectUnknownMembers(true)) == nil {
			return Event{Kind: EventProgress}
		}
	case string(EventResult):
		var body struct {
			Type string `json:"type"`
			Result
		}
		if json.Unmarshal(line, &body, json.RejectUnknownMembers(true)) == nil && body.Result.Valid() {
			return Event{Kind: EventResult, Result: &body.Result}
		}
	default:
		return Event{Kind: EventUnknown}
	}
	return Event{Kind: EventMalformed}
}

// Scrub zeroes known literal sensitive bytes and any final prefix that
// may have been cut by the capture limit or process exit. Matches always use
// the original capture, so redacting one credential cannot hide another.
func Scrub(data []byte, sensitive []string) ([]byte, bool) {
	var masked []byte
	for _, value := range sensitive {
		if value != "" {
			masked = scrubValue(data, masked, value)
		}
	}
	if masked == nil {
		return data, false
	}
	return masked, true
}

func scrubValue(data, masked []byte, value string) []byte {
	// Prefix lengths allow overlapping matches in one pass over the capture.
	prefix := make([]int, len(value))
	for i := 1; i < len(value); i++ {
		prefix[i] = extendPrefix(value, prefix, prefix[i-1], value[i])
	}
	matched, cleared := 0, 0
	for i, b := range data {
		matched = extendPrefix(value, prefix, matched, b)
		if matched == len(value) {
			end := i + 1
			masked = maskBytes(data, masked, max(cleared, end-matched), end)
			cleared = end
			matched = prefix[matched-1]
		}
	}
	if matched > 0 {
		masked = maskBytes(data, masked, max(cleared, len(data)-matched), len(data))
	}
	return masked
}

func extendPrefix(value string, prefix []int, matched int, b byte) int {
	for matched > 0 && b != value[matched] {
		matched = prefix[matched-1]
	}
	if b == value[matched] {
		matched++
	}
	return matched
}

func maskBytes(data, masked []byte, start, end int) []byte {
	if masked == nil {
		masked = bytes.Clone(data)
	}
	clear(masked[start:end])
	return masked
}
