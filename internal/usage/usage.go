// Package usage accounts for the tokens and rate-limit windows that the
// Claude Code and Codex harnesses themselves report. It parses their
// session files and stream output, deduplicates records by the harness's
// own message or response identity and builds a report. It never estimates
// a figure: a record without the harness's own counts is skipped, and a
// window without a reported percentage and reset time is unknown.
//
// Harness output is untrusted. Callers bound what they read; this package
// rejects malformed lines, out-of-range counts and identities it cannot
// display safely. See docs/harness-usage.md.
package usage

import (
	"math"
	"strconv"
	"time"
)

// Harness names, as Shipit's adapters name them.
const (
	Claude = "claude"
	Codex  = "codex"
)

// Rate-limit windows Shipit shows.
const (
	FiveHour = "5h"
	Week     = "week"
)

const (
	// MaxLineBytes bounds one JSON line. Longer lines are skipped as
	// oversized.
	MaxLineBytes = 8 << 20
	// MaxCount bounds one reported token count.
	MaxCount = int64(1) << 40
	// maxPercent bounds a reported used percentage. Claude reports usage
	// past a window's cap above 100.
	maxPercent = 1000
)

// Counts are a record's tokens: in is uncached input, including cache
// writes; cache is cache reads, kept apart because they dominate.
type Counts struct {
	Input     int64 `json:"input"`
	Output    int64 `json:"output"`
	CacheRead int64 `json:"cache_read"`
}

// Total is in + out + cache reads.
func (c Counts) Total() int64 { return c.Input + c.Output + c.CacheRead }

func (c *Counts) add(o Counts) {
	c.Input += o.Input
	c.Output += o.Output
	c.CacheRead += o.CacheRead
}

func (c Counts) valid() bool {
	for _, n := range []int64{c.Input, c.Output, c.CacheRead} {
		if n < 0 || n > MaxCount {
			return false
		}
	}
	return c.Total() > 0
}

// Record is one model response's usage as a harness reported it.
type Record struct {
	Harness string `json:"harness"`
	// Session is the harness session or thread the response belongs to.
	Session string `json:"session,omitempty"`
	// ID is the Claude message ID or the Codex response ID.
	ID string `json:"id,omitempty"`
	// Turn numbers a Codex exec turn, which has no response ID, within its
	// thread's managed run.
	Turn  int    `json:"turn,omitempty"`
	Model string `json:"model,omitempty"`
	// At is when the record enters a window.
	At time.Time `json:"at"`
	Counts
}

// Key is the record's identity: the harness's message or response ID, or
// for a Codex exec turn its thread and turn number.
func (r Record) Key() string {
	if r.ID != "" {
		return r.Harness + "\x00" + r.ID
	}
	return r.Harness + "\x00" + r.Session + "\x00turn\x00" + strconv.Itoa(r.Turn)
}

// Valid checks a record received from another process.
func (r Record) Valid() bool {
	identity := r.ID != "" && validID(r.ID) && r.Turn == 0 && (r.Session == "" || validID(r.Session)) ||
		r.Harness == Codex && r.ID == "" && r.Turn > 0 && validID(r.Session)
	return validHarness(r.Harness) && identity && !r.At.IsZero() && r.Counts.valid() &&
		(r.Model == "" || validModel(r.Model))
}

// Observation is one rate-limit window as a harness reported it at a time.
type Observation struct {
	Harness     string    `json:"harness"`
	Window      string    `json:"window"`
	UsedPercent float64   `json:"used_percent"`
	ResetsAt    time.Time `json:"resets_at"`
	At          time.Time `json:"observed_at"`
}

// Valid checks an observation received from another process.
func (o Observation) Valid() bool {
	return validHarness(o.Harness) && (o.Window == FiveHour || o.Window == Week) && validPercent(o.UsedPercent) &&
		!o.ResetsAt.IsZero() && !o.At.IsZero()
}

// Stats count what a read used and skipped.
type Stats struct {
	// Files is the number of session files read, Runs of managed run outputs.
	Files int `json:"files"`
	Runs  int `json:"runs"`
	// Records is the number of distinct records counted.
	Records int `json:"records"`
	// Duplicates is the number of copies of a record counted once.
	Duplicates int `json:"duplicates"`
	// Malformed and Oversized count skipped lines; Skipped counts files
	// over the size bound or unreadable.
	Malformed int `json:"malformed"`
	Oversized int `json:"oversized"`
	Skipped   int `json:"skipped_files"`
	// Truncated is set when a read bound stopped the read early.
	Truncated bool `json:"truncated,omitempty"`
}

// Add accumulates other.
func (s *Stats) Add(other Stats) {
	s.Files += other.Files
	s.Runs += other.Runs
	s.Records += other.Records
	s.Duplicates += other.Duplicates
	s.Malformed += other.Malformed
	s.Oversized += other.Oversized
	s.Skipped += other.Skipped
	s.Truncated = s.Truncated || other.Truncated
}

func validHarness(h string) bool { return h == Claude || h == Codex }

func validPercent(p float64) bool {
	return !math.IsNaN(p) && p >= 0 && p <= maxPercent
}

// validID accepts a printable ASCII identity without spaces.
func validID(id string) bool {
	if id == "" || len(id) > 200 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] <= ' ' || id[i] > '~' {
			return false
		}
	}
	return true
}

// validModel accepts a model name that is safe to display.
func validModel(model string) bool {
	if model == "" || len(model) > 100 {
		return false
	}
	for _, r := range model {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '_', r == '-', r == ':', r == '/', r == '@', r == '+', r == '[', r == ']':
		default:
			return false
		}
	}
	return true
}
