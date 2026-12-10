package conversations

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/usage"
)

// UsageQuery names a project's worktrees and the start of a token window.
type UsageQuery struct {
	Dirs []string
	From time.Time
}

// UsageResult is the usage records and rate-limit observations a source
// read, before deduplication across sources.
type UsageResult struct {
	Records      []usage.Record
	Observations []usage.Observation
	Stats        usage.Stats
}

func (r *UsageResult) add(other UsageResult) {
	r.Records = append(r.Records, other.Records...)
	r.Observations = append(r.Observations, other.Observations...)
	r.Stats.Add(other.Stats)
}

// UsageSource reads one harness's token usage for a project's task
// conversations and its account's rate-limit reports.
type UsageSource interface {
	Usage(ctx context.Context, q UsageQuery) (UsageResult, error)
}

// Read bounds. They are variables only so tests can lower them.
var (
	// usageFileLimit skips larger transcripts.
	usageFileLimit int64 = 256 << 20
	// usageReadBudget bounds the bytes one read parses. A file the budget
	// stopped continues at the next read.
	usageReadBudget int64 = 1 << 30
	// usageMaxFiles bounds the transcripts one read considers.
	usageMaxFiles = 2000
	// quotaFiles and quotaTail bound the newest Codex rollouts read for
	// the account's rate limits.
	quotaFiles       = 4
	quotaTail  int64 = 1 << 20
)

// ReadUsage merges what every source read. A source that cannot be read is
// skipped; ReadUsage reports its error only when every source failed.
func ReadUsage(ctx context.Context, sources []UsageSource, q UsageQuery) (UsageResult, error) {
	var all UsageResult
	var errs []error
	for _, s := range sources {
		found, err := s.Usage(ctx, q)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		all.add(found)
	}
	if len(sources) > 0 && len(errs) == len(sources) {
		return UsageResult{}, errors.Join(errs...)
	}
	return all, nil
}

// taskMarker is the dispatch marker with a task ID, not a longer ID that
// starts with one.
var taskMarker = regexp.MustCompile(`Shipit task [0-9a-f]{32}([^-_a-zA-Z0-9]|$)`)

// usageFile is what a transcript held when last read: its identity, the
// offset after its last complete line, the parser state there and the
// distinct records before it.
type usageFile struct {
	info    fs.FileInfo
	offset  int64
	pending bool
	head    header
	marked  bool
	parser  usage.Parser
	records map[string]usage.Record
	// observations keeps each window's latest report.
	observations map[string]usage.Observation
	stats        usage.Stats
}

// scan is one read of a store: its root, the remaining budget, and the
// files it visited, which stay cached.
type scan struct {
	ctx    context.Context
	root   *os.Root
	format usage.Format
	parse  func(string, io.Reader) header
	budget int64
	seen   map[string]*usageFile
	files  int
	result UsageResult
}

func (s *store) startScan(ctx context.Context, format usage.Format, parse func(string, io.Reader) header) (*scan, error) {
	root, err := s.open()
	if err != nil {
		return nil, err
	}
	return &scan{ctx: ctx, root: root, format: format, parse: parse, budget: usageReadBudget, seen: map[string]*usageFile{}}, nil
}

// finish keeps the visited files cached for the next read.
func (s *store) finish(sc *scan) UsageResult {
	_ = sc.root.Close()
	s.usage = sc.seen
	return sc.result
}

// room reports whether the read may consider another file.
func (sc *scan) room() bool {
	if sc.ctx.Err() != nil {
		return false
	}
	if sc.files == usageMaxFiles {
		sc.result.Stats.Truncated = true
		return false
	}
	sc.files++
	return true
}

// readUsage brings the cached state of one listed transcript up to date
// and returns it, or nil when it cannot be opened as a regular file.
// Records are read only from a file that names a task, or that belongs to
// one (forced). A file that grew from the same inode continues at its
// offset; a file that shrank, was replaced or changed without growing is
// read again from the start.
func (s *store) readUsage(sc *scan, name string, listed fs.FileInfo, forced bool) *usageFile {
	c := s.usage[name]
	if c != nil && unchanged(c, listed) {
		sc.seen[name] = c
		return c
	}
	f, err := sc.root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	if c == nil || !os.SameFile(c.info, info) || info.Size() < c.info.Size() ||
		info.Size() == c.info.Size() && !info.ModTime().Equal(c.info.ModTime()) {
		c = &usageFile{parser: *usage.NewParser(sc.format, time.Time{}), records: map[string]usage.Record{},
			observations: map[string]usage.Observation{}}
	}
	c.info = info
	sc.seen[name] = c
	if c.head.first == "" && sc.parse != nil {
		c.head = sc.parse(name, io.NewSectionReader(f, 0, headLimit))
		c.marked = c.head.id != "" && taskMarker.MatchString(c.head.first)
	}
	c.stats.Skipped = 0
	switch {
	case !c.marked && !forced:
	case info.Size() > usageFileLimit:
		c.stats.Skipped = 1
	default:
		sc.lines(c, f, info.Size())
	}
	return c
}

// unchanged reports whether a cached file needs no read: same file, size
// and time, and nothing left to parse.
func unchanged(c *usageFile, listed fs.FileInfo) bool {
	return !c.pending && os.SameFile(c.info, listed) && listed.Size() == c.info.Size() &&
		listed.ModTime().Equal(c.info.ModTime()) && (c.offset == listed.Size() || !c.marked)
}

// lines parses the complete lines after the file's offset, within the
// read's budget. An incomplete last line waits for the next read.
func (sc *scan) lines(c *usageFile, f io.ReaderAt, size int64) {
	reader := bufio.NewReaderSize(io.NewSectionReader(f, c.offset, size-c.offset), 64<<10)
	c.pending = false
	for {
		if sc.budget <= 0 {
			c.pending = true
			sc.result.Stats.Truncated = true
			return
		}
		line, n, oversized, complete := readLine(reader)
		if !complete {
			return
		}
		c.offset += n
		sc.budget -= n
		if oversized {
			c.stats.Oversized++
			continue
		}
		record, observations, ok := c.parser.Line(line)
		if !ok {
			c.stats.Malformed++
			continue
		}
		for _, o := range observations {
			if kept, seen := c.observations[o.Window]; !seen || !o.At.Before(kept.At) {
				c.observations[o.Window] = o
			}
		}
		if record == nil {
			continue
		}
		if kept, seen := c.records[record.Key()]; seen {
			c.stats.Duplicates++
			if kept.Total() >= record.Total() {
				continue
			}
		}
		c.records[record.Key()] = *record
	}
}

// readLine reads one line without its newline. A line longer than the
// bound is consumed and reported oversized without being kept. A line
// without a newline is incomplete.
func readLine(r *bufio.Reader) (line []byte, n int64, oversized, complete bool) {
	for {
		part, err := r.ReadSlice('\n')
		n += int64(len(part))
		if !oversized {
			line = append(line, part...)
			if len(line) > usage.MaxLineBytes+1 {
				line, oversized = nil, true
			}
		}
		switch {
		case err == nil:
			line = bytes.TrimSuffix(line, []byte{'\n'})
			return line, n, oversized || len(line) > usage.MaxLineBytes, true
		case !errors.Is(err, bufio.ErrBufferFull):
			return nil, n, oversized, false
		}
	}
}

// include adds a file's records and observations to the read's result.
func (sc *scan) include(c *usageFile) {
	if c.stats.Skipped == 0 {
		sc.result.Stats.Files++
	}
	sc.result.Stats.Add(c.stats)
	for _, r := range c.records {
		sc.result.Records = append(sc.result.Records, r)
	}
	for _, o := range c.observations {
		sc.result.Observations = append(sc.result.Observations, o)
	}
}

// Usage reads the Claude transcripts of the queried worktrees that name a
// Shipit task, with their sub-agent transcripts, modified since the
// window's start. Claude transcripts carry no rate limits.
func (c *Claude) Usage(ctx context.Context, q UsageQuery) (UsageResult, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	sc, err := c.store.startScan(ctx, usage.ClaudeLines, parseClaude)
	if err != nil {
		return UsageResult{}, err
	}
	visited := map[string]bool{}
	for _, dir := range q.Dirs {
		slug := path.Join("projects", claudeSlug(dir))
		if visited[slug] {
			continue
		}
		visited[slug] = true
		files, _ := entries(sc.root, slug)
		for _, e := range files {
			id, ok := strings.CutSuffix(e.Name(), ".jsonl")
			info, recent := recentInfo(e, q.From)
			if !ok || !sessionUUID.MatchString(id) || !recent || !sc.room() {
				continue
			}
			file := c.store.readUsage(sc, path.Join(slug, e.Name()), info, false)
			if file == nil || !file.marked || !slices.Contains(q.Dirs, file.head.dir) {
				continue
			}
			sc.include(file)
			agents, _ := entries(sc.root, path.Join(slug, id, "subagents"))
			for _, a := range agents {
				info, recent := recentInfo(a, q.From)
				if !strings.HasPrefix(a.Name(), "agent-") || !strings.HasSuffix(a.Name(), ".jsonl") || !recent || !sc.room() {
					continue
				}
				if agent := c.store.readForced(sc, path.Join(slug, id, "subagents", a.Name()), info); agent != nil {
					sc.include(agent)
				}
			}
		}
	}
	return c.store.finish(sc), nil
}

// readForced reads a sub-agent transcript, which has no task marker of its
// own and belongs to its session.
func (s *store) readForced(sc *scan, name string, listed fs.FileInfo) *usageFile {
	parse := sc.parse
	sc.parse = nil
	defer func() { sc.parse = parse }()
	return s.readUsage(sc, name, listed, true)
}

// Usage reads the Codex rollouts of the queried worktrees that name a
// Shipit task, modified since the window's start, and the rate limits the
// newest rollouts of any directory report for the account.
func (c *Codex) Usage(ctx context.Context, q UsageQuery) (UsageResult, error) {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	sc, err := c.store.startScan(ctx, usage.CodexRollout, parseCodex)
	if err != nil {
		return UsageResult{}, err
	}
	rollouts := 0
	var walk func(dir string, depth int)
	walk = func(dir string, depth int) {
		list, dirs := entries(sc.root, dir)
		if depth < 3 {
			slices.Reverse(dirs)
			for _, d := range dirs {
				walk(path.Join(dir, d.Name()), depth+1)
			}
			return
		}
		slices.Reverse(list)
		for _, e := range list {
			if !strings.HasPrefix(e.Name(), "rollout-") || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			name := path.Join(dir, e.Name())
			if rollouts < quotaFiles {
				sc.result.Observations = append(sc.result.Observations, tailLimits(sc.root, name)...)
			}
			rollouts++
			info, recent := recentInfo(e, q.From)
			if !recent || !sc.room() {
				continue
			}
			if file := c.store.readUsage(sc, name, info, false); file != nil && file.marked && slices.Contains(q.Dirs, file.head.dir) {
				sc.include(file)
			}
		}
	}
	walk("sessions", 0)
	return c.store.finish(sc), nil
}

// tailLimits reads the rate limits in a rollout's last quotaTail bytes.
func tailLimits(root *os.Root, name string) []usage.Observation {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	start := max(0, info.Size()-quotaTail)
	reader := bufio.NewReaderSize(io.NewSectionReader(f, start, info.Size()-start), 64<<10)
	if start > 0 {
		// The first line may start before the tail.
		_, _, _, _ = readLine(reader)
	}
	parser := usage.NewParser(usage.CodexRollout, time.Time{})
	var observations []usage.Observation
	for {
		line, _, oversized, complete := readLine(reader)
		if !complete {
			return observations
		}
		if !oversized && bytes.Contains(line, []byte(`"rate_limits"`)) {
			_, found, _ := parser.Line(line)
			observations = append(observations, found...)
		}
	}
}

// recentInfo is a listed file's information and whether it changed since
// the window started.
func recentInfo(e fs.DirEntry, from time.Time) (fs.FileInfo, bool) {
	info, err := e.Info()
	return info, err == nil && !info.ModTime().Before(from)
}
