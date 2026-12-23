package conversations

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Claude reads Claude Code transcripts: one JSON-lines file per
// conversation, named by its session ID, in projects/<directory slug>
// beneath the Claude configuration directory. Only the slug directories of
// the queried worktrees and of the run checkouts beneath the queried roots
// are read.
type Claude struct{ store *store }

// NewClaude reads the store at root, the Claude configuration directory.
func NewClaude(root string) *Claude { return &Claude{newStore(root)} }

// claudeSlug is the directory Claude Code keeps a working directory's
// transcripts in: every character other than an ASCII letter or digit
// becomes a dash.
func claudeSlug(dir string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, dir)
}

var checkoutSlug = regexp.MustCompile(`^(.*)-run-([0-9a-f]{32})-checkout-run-([0-9a-f]{32})$`)

// claudeSlugs names the slug directories to read: those of the queried
// worktrees, then those in the store shaped as a run checkout beneath a
// queried root. A released run's checkout is no longer a directory Git
// lists, so its slug can only be found in the store.
func claudeSlugs(root *os.Root, q Query) []string {
	var slugs []string
	for _, dir := range q.Dirs {
		slugs = append(slugs, claudeSlug(dir))
	}
	if len(q.RunRoots) == 0 {
		return slugs
	}
	var roots []string
	for _, dir := range q.RunRoots {
		roots = append(roots, claudeSlug(dir))
	}
	_, dirs := entries(root, "projects")
	for _, d := range dirs {
		shape := checkoutSlug.FindStringSubmatch(d.Name())
		if shape != nil && shape[2] == shape[3] && slices.Contains(roots, shape[1]) && !slices.Contains(slugs, d.Name()) {
			slugs = append(slugs, d.Name())
		}
	}
	return slugs
}

func (c *Claude) Find(ctx context.Context, q Query) ([]Conversation, error) {
	root, err := c.store.open()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var files []file
	for _, name := range claudeSlugs(root, q) {
		if ctx.Err() != nil {
			break
		}
		slug := path.Join("projects", name)
		list, _ := entries(root, slug)
		for _, e := range list {
			id, ok := strings.CutSuffix(e.Name(), ".jsonl")
			info, err := e.Info()
			if ok && sessionUUID.MatchString(id) && err == nil {
				files = append(files, file{path.Join(slug, e.Name()), info})
			}
		}
	}
	slices.SortFunc(files, func(a, b file) int { return b.info.ModTime().Compare(a.info.ModTime()) })
	return c.store.read(ctx, root, "claude", files[:min(len(files), maxFiles)], q, parseClaude, len(files) > maxFiles)
}

type claudeLine struct {
	Type        string `json:"type"`
	Cwd         string `json:"cwd"`
	Timestamp   string `json:"timestamp"`
	IsMeta      bool   `json:"isMeta"`
	IsSidechain bool   `json:"isSidechain"`
	Message     struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// parseClaude reads the working directory, the first timestamp and the
// first user message a person typed, skipping metadata and tool results.
// The ID is the file name, which is what claude --resume takes.
func parseClaude(name string, r io.Reader) header {
	var h header
	lines(r, func(raw []byte) bool {
		var line claudeLine
		if !decode(raw, &line) {
			return true
		}
		if h.dir == "" {
			h.dir = line.Cwd
		}
		if at, err := time.Parse(time.RFC3339Nano, line.Timestamp); err == nil && h.started.IsZero() {
			h.started = at
		}
		if line.Type == "user" && line.Message.Role == "user" && !line.IsMeta && !line.IsSidechain {
			h.first = messageText(line.Message.Content, "text")
		}
		return h.first == ""
	})
	if h.dir != "" {
		h.id = strings.TrimSuffix(path.Base(name), ".jsonl")
	}
	return h
}

// messageText is a message's text: a string, or its text blocks of kind
// joined by newlines.
func messageText(content json.RawMessage, kind string) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(content, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == kind && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// Codex reads Codex rollouts: JSON-lines files in sessions/YYYY/MM/DD
// beneath the Codex home, newest first by name, which starts with the
// time the conversation started.
type Codex struct{ store *store }

// NewCodex reads the store at root, the Codex home.
func NewCodex(root string) *Codex { return &Codex{newStore(root)} }

func (c *Codex) Find(ctx context.Context, q Query) ([]Conversation, error) {
	root, err := c.store.open()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var files []file
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		list, dirs := entries(root, dir)
		if depth < 3 {
			slices.Reverse(dirs)
			for _, d := range dirs {
				if len(files) < maxFiles && ctx.Err() == nil {
					walk(path.Join(dir, d.Name()), depth+1)
				}
			}
			return
		}
		slices.Reverse(list)
		for _, e := range list {
			info, err := e.Info()
			if len(files) < maxFiles && err == nil && strings.HasPrefix(e.Name(), "rollout-") && strings.HasSuffix(e.Name(), ".jsonl") {
				files = append(files, file{path.Join(dir, e.Name()), info})
			}
		}
	}
	walk("sessions", 0)
	return c.store.read(ctx, root, "codex", files, q, parseCodex, len(files) == maxFiles)
}

type codexLine struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

type codexPayload struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Cwd       string          `json:"cwd"`
	Timestamp string          `json:"timestamp"`
	Role      string          `json:"role"`
	Message   string          `json:"message"`
	Content   json.RawMessage `json:"content"`
}

// parseCodex reads the session meta that opens a rollout and the first
// user message a person typed, skipping the environment and instructions
// Codex adds as user messages.
func parseCodex(_ string, r io.Reader) header {
	var h header
	lines(r, func(raw []byte) bool {
		var line codexLine
		var p codexPayload
		if !decode(raw, &line) || !decode(line.Payload, &p) {
			return true
		}
		var text string
		switch {
		case line.Type == "session_meta" && h.id == "":
			h.id, h.dir = p.ID, p.Cwd
			for _, at := range []string{p.Timestamp, line.Timestamp} {
				if t, err := time.Parse(time.RFC3339Nano, at); err == nil && h.started.IsZero() {
					h.started = t
				}
			}
		case line.Type == "event_msg" && p.Type == "user_message":
			text = p.Message
		case line.Type == "response_item" && p.Type == "message" && p.Role == "user":
			text = messageText(p.Content, "input_text")
		}
		if trimmed := strings.TrimSpace(text); trimmed != "" && !strings.HasPrefix(trimmed, "<") && !strings.HasPrefix(trimmed, "# AGENTS.md") {
			h.first = text
		}
		return h.first == ""
	})
	if !sessionUUID.MatchString(h.id) {
		return header{}
	}
	return h
}
