package usage

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"math"
	"time"
)

// Format is the kind of JSON lines a parser reads.
type Format int

const (
	// ClaudeLines are Claude Code transcripts and stream-json output.
	ClaudeLines Format = iota
	// CodexRollout is a Codex session rollout.
	CodexRollout
	// CodexExec is codex exec --json output.
	CodexExec
)

// Parser reads one file or stream line by line. It is a value: copying it
// copies the state a later line depends on, so a reader can resume.
type Parser struct {
	format Format
	// at is when a line without its own timestamp happened.
	at time.Time
	// model is the latest Codex turn context's model.
	model string
	// thread and turns identify Codex exec turns.
	thread string
	turns  int
}

// NewParser reads lines of format. Lines without a timestamp of their own
// take at.
func NewParser(format Format, at time.Time) *Parser { return &Parser{format: format, at: at} }

// Line reads one complete JSON line. It returns the usage record and the
// rate-limit windows the line reports, and false when the line is
// malformed. A line of another kind returns neither.
func (p *Parser) Line(line []byte) (*Record, []Observation, bool) {
	var head struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &head) != nil {
		return nil, nil, false
	}
	switch p.format {
	case ClaudeLines:
		return p.claude(head.Type, line)
	case CodexRollout:
		return p.rollout(head.Type, line)
	default:
		return p.exec(head.Type, line)
	}
}

type claudeLine struct {
	Timestamp string `json:"timestamp"`
	Session   string `json:"sessionId"`
	SessionID string `json:"session_id"`
	Message   struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *struct {
			Input       *int64 `json:"input_tokens"`
			CacheCreate int64  `json:"cache_creation_input_tokens"`
			CacheRead   int64  `json:"cache_read_input_tokens"`
			Output      *int64 `json:"output_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

type claudeLimit struct {
	Info struct {
		Type        string   `json:"rateLimitType"`
		Utilization *float64 `json:"utilization"`
		ResetsAt    *float64 `json:"resetsAt"`
	} `json:"rate_limit_info"`
}

var claudeWindows = map[string]string{"five_hour": FiveHour, "seven_day": Week}

func (p *Parser) claude(kind string, line []byte) (*Record, []Observation, bool) {
	switch kind {
	case "assistant":
		var l claudeLine
		if json.Unmarshal(line, &l) != nil || l.Message.Usage == nil || l.Message.Usage.Input == nil || l.Message.Usage.Output == nil ||
			!validID(l.Message.ID) {
			return nil, nil, false
		}
		at, ok := p.timestamp(l.Timestamp)
		if !ok {
			return nil, nil, false
		}
		u := l.Message.Usage
		counts := Counts{Input: *u.Input + u.CacheCreate, Output: *u.Output, CacheRead: u.CacheRead}
		for _, n := range []int64{*u.Input, u.CacheCreate, u.CacheRead, *u.Output} {
			if n < 0 || n > MaxCount {
				return nil, nil, false
			}
		}
		session := l.Session
		if session == "" {
			session = l.SessionID
		}
		return record(Record{Harness: Claude, Session: displayID(session), ID: l.Message.ID, Model: model(l.Message.Model),
			At: at, Counts: counts}), nil, true
	case "rate_limit_event":
		var l claudeLimit
		if json.Unmarshal(line, &l) != nil {
			return nil, nil, false
		}
		window, known := claudeWindows[l.Info.Type]
		if !known || l.Info.Utilization == nil || l.Info.ResetsAt == nil {
			return nil, nil, true
		}
		percent := *l.Info.Utilization * 100
		resets, ok := unixTime(*l.Info.ResetsAt)
		if !validPercent(percent) || !ok {
			return nil, nil, false
		}
		return nil, []Observation{{Harness: Claude, Window: window, UsedPercent: percent, ResetsAt: resets, At: p.at}}, true
	}
	return nil, nil, true
}

type codexLine struct {
	Timestamp string         `json:"timestamp"`
	Payload   jsontext.Value `json:"payload"`
}

type codexUsage struct {
	Input  *int64 `json:"input_tokens"`
	Cached *int64 `json:"cached_input_tokens"`
	Output *int64 `json:"output_tokens"`
}

// counts converts OpenAI usage, whose input includes cached input.
func (u codexUsage) counts() (Counts, bool) {
	if u.Input == nil || u.Cached == nil || u.Output == nil {
		return Counts{}, false
	}
	c := Counts{Input: *u.Input - *u.Cached, Output: *u.Output, CacheRead: *u.Cached}
	return c, c.Input >= 0 && c.Output >= 0 && c.CacheRead >= 0 && *u.Input <= MaxCount && c.Output <= MaxCount
}

type codexWindow struct {
	Used     *float64 `json:"used_percent"`
	Minutes  int64    `json:"window_minutes"`
	ResetsAt *float64 `json:"resets_at"`
}

var codexWindows = map[int64]string{300: FiveHour, 10080: Week}

func (p *Parser) rollout(kind string, line []byte) (*Record, []Observation, bool) {
	var l codexLine
	if json.Unmarshal(line, &l) != nil {
		return nil, nil, false
	}
	switch kind {
	case "turn_context":
		var c struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(l.Payload, &c) != nil {
			return nil, nil, false
		}
		if c.Model != "" {
			p.model = model(c.Model)
		}
	case "token_usage_record":
		var r struct {
			Thread   string     `json:"thread_id"`
			Response string     `json:"response_id"`
			Model    string     `json:"model"`
			Usage    codexUsage `json:"usage"`
		}
		if json.Unmarshal(l.Payload, &r) != nil || !validID(r.Response) {
			return nil, nil, false
		}
		at, ok := parseTime(l.Timestamp)
		counts, valid := r.Usage.counts()
		if !ok || !valid {
			return nil, nil, false
		}
		name := model(r.Model)
		if name == "" {
			name = p.model
		}
		return record(Record{Harness: Codex, Session: displayID(r.Thread), ID: r.Response, Model: name, At: at, Counts: counts}), nil, true
	case "event_msg":
		var e struct {
			Type   string `json:"type"`
			Limits *struct {
				Primary   *codexWindow `json:"primary"`
				Secondary *codexWindow `json:"secondary"`
			} `json:"rate_limits"`
		}
		if json.Unmarshal(l.Payload, &e) != nil {
			return nil, nil, false
		}
		if e.Type != "token_count" || e.Limits == nil {
			return nil, nil, true
		}
		at, ok := parseTime(l.Timestamp)
		if !ok {
			return nil, nil, false
		}
		var observations []Observation
		for _, w := range []*codexWindow{e.Limits.Primary, e.Limits.Secondary} {
			if w == nil {
				continue
			}
			if w.Used == nil || w.ResetsAt == nil || !validPercent(*w.Used) {
				return nil, nil, false
			}
			resets, ok := unixTime(*w.ResetsAt)
			if !ok {
				return nil, nil, false
			}
			if window, known := codexWindows[w.Minutes]; known {
				observations = append(observations, Observation{Harness: Codex, Window: window, UsedPercent: *w.Used, ResetsAt: resets, At: at})
			}
		}
		return nil, observations, true
	}
	return nil, nil, true
}

func (p *Parser) exec(kind string, line []byte) (*Record, []Observation, bool) {
	switch kind {
	case "thread.started":
		var t struct {
			Thread string `json:"thread_id"`
		}
		if json.Unmarshal(line, &t) != nil || !validID(t.Thread) {
			return nil, nil, false
		}
		p.thread, p.turns = t.Thread, 0
	case "turn.completed":
		var t struct {
			Usage codexUsage `json:"usage"`
		}
		if json.Unmarshal(line, &t) != nil || p.thread == "" {
			return nil, nil, false
		}
		counts, ok := t.Usage.counts()
		if !ok {
			return nil, nil, false
		}
		p.turns++
		return record(Record{Harness: Codex, Session: p.thread, Turn: p.turns, At: p.at, Counts: counts}), nil, true
	}
	return nil, nil, true
}

// record drops a record that reports no tokens.
func record(r Record) *Record {
	if r.Total() == 0 {
		return nil
	}
	return &r
}

func model(name string) string {
	if !validModel(name) {
		return ""
	}
	return name
}

func displayID(id string) string {
	if !validID(id) {
		return ""
	}
	return id
}

func (p *Parser) timestamp(text string) (time.Time, bool) {
	if text == "" {
		return p.at, true
	}
	return parseTime(text)
}

func parseTime(text string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339Nano, text)
	return at.UTC(), err == nil
}

func unixTime(seconds float64) (time.Time, bool) {
	if math.IsNaN(seconds) || seconds <= 0 || seconds > 1e11 {
		return time.Time{}, false
	}
	return time.Unix(int64(seconds), 0).UTC(), true
}

// RunOutput is the usage in one or more managed runs' captured stdout.
type RunOutput struct {
	Records      []Record      `json:"records"`
	Observations []Observation `json:"observations"`
	Stats        Stats         `json:"stats"`
}

// ParseRunOutput reads a managed run's captured stdout. The adapter names
// its format; at is the run's recorded finish time, which stream lines
// without a timestamp take. Other adapters report nothing.
func ParseRunOutput(adapter string, output []byte, at time.Time) RunOutput {
	formats := map[string]Format{Claude: ClaudeLines, Codex: CodexExec}
	format, ok := formats[adapter]
	if !ok {
		return RunOutput{}
	}
	result := RunOutput{Stats: Stats{Runs: 1}}
	parser := NewParser(format, at)
	seen := map[string]int{}
	for len(output) != 0 {
		line, rest, _ := bytes.Cut(output, []byte{'\n'})
		output = rest
		if len(line) > MaxLineBytes {
			result.Stats.Oversized++
			continue
		}
		rec, observations, ok := parser.Line(line)
		if !ok {
			result.Stats.Malformed++
			continue
		}
		result.Observations = append(result.Observations, observations...)
		if rec == nil {
			continue
		}
		if i, dup := seen[rec.Key()]; dup {
			result.Stats.Duplicates++
			result.Records[i] = better(result.Records[i], *rec)
			continue
		}
		seen[rec.Key()] = len(result.Records)
		result.Records = append(result.Records, *rec)
	}
	result.Stats.Records = len(result.Records)
	return result
}

// better chooses between two copies of a record: the larger total, then
// the earlier time, then the smaller model name, so the choice does not
// depend on the order copies were read.
func better(a, b Record) Record {
	switch {
	case a.Total() != b.Total():
		if b.Total() > a.Total() {
			return b
		}
		return a
	case !a.At.Equal(b.At):
		if b.At.Before(a.At) {
			return b
		}
		return a
	case b.Model < a.Model:
		return b
	}
	return a
}
