// Package conversations finds the harness conversations that belong to a
// Shipit task by reading the harnesses' own transcript stores. It derives
// everything on each read and records nothing: a conversation belongs to a
// task when its first user message names the task, as every overview
// dispatch prompt and every daemon run prompt does, and it ran in one of
// the project's worktrees or, for a daemon run, in that run's own checkout.
//
// Transcripts are untrusted. A source reads only regular files beneath its
// store, never through a symlink out of it, at most maxFiles files per find
// and bounded windows for transcript headers and recorded titles. Display
// text is stripped of terminal controls.
package conversations

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

// Conversation is one harness conversation of a task.
type Conversation struct {
	// Harness is claude or codex.
	Harness string
	// ID is the harness's lowercase session UUID.
	ID string
	// Dir is the working directory the transcript records.
	Dir     string
	Started time.Time
	Updated time.Time
	// Summary is the first line of the first user message, sanitized.
	Summary string
	// Title is the recorded harness title or a title derived from the first message.
	Title string
	// Phase is the canonical phase from the initial dispatch, or empty if unknown.
	Phase string
	// DispatchToken correlates a fresh session with its initial prompt.
	DispatchToken string
	// Run is the daemon run whose prompt opened the conversation. It is
	// empty for a conversation a person dispatched.
	Run string
}

// Query names a task and the directories its conversations may run in:
// the project's worktrees, as absolute paths, and the roots of its run
// checkouts.
type Query struct {
	Task string
	Dirs []string
	// RunRoots are the directories that hold the project's run checkouts,
	// as absolute paths. A checkout is root/<run>/checkout-<run>; it need
	// not exist any more, and it holds only the conversation its own run's
	// daemon prompt opened.
	RunRoots []string
}

// Source lists one harness's conversations of a task.
type Source interface {
	Find(ctx context.Context, q Query) ([]Conversation, error)
}

const (
	// maxFiles bounds the transcripts one find opens.
	maxFiles = 1000
	// headLimit bounds the bytes read from each transcript.
	headLimit = 512 << 10
	// summaryLimit bounds a summary in runes.
	summaryLimit = 120
)

const sessionUUIDPattern = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

var sessionUUID = regexp.MustCompile("^" + sessionUUIDPattern + "$")

// ErrPartial reports that discovery stopped at a read or time bound. Any
// conversations already found are still usable.
var ErrPartial = errors.New("conversation discovery is partial")

// Find merges the conversations every source finds, most recently updated
// first. A source that cannot be read is skipped; hard errors are reported
// only when every source failed.
func Find(ctx context.Context, sources []Source, q Query) ([]Conversation, error) {
	var all []Conversation
	var errs []error
	var partial error
	for _, s := range sources {
		if ctx.Err() != nil {
			break
		}
		found, err := s.Find(ctx, q)
		if errors.Is(err, ErrPartial) {
			partial = ErrPartial
		} else if err != nil {
			errs = append(errs, err)
			continue
		}
		all = append(all, found...)
	}
	if ctx.Err() != nil {
		partial = ErrPartial
	}
	if partial == nil && len(sources) > 0 && len(errs) == len(sources) {
		return nil, errors.Join(errs...)
	}
	slices.SortFunc(all, func(a, b Conversation) int {
		if c := b.Updated.Compare(a.Updated); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return all, partial
}

// StoreRoot is a harness's store directory: the explicit Shipit override,
// else the harness's own variable, else the default under the home
// directory. It is empty when none is known.
func StoreRoot(getenv func(string) string, override, variable, home string) string {
	for _, root := range []string{getenv(override), getenv(variable)} {
		if root != "" {
			return root
		}
	}
	if h := getenv("HOME"); h != "" {
		return filepath.Join(h, home)
	}
	return ""
}

// mentions reports whether text names the task with the dispatch marker,
// not a longer ID that starts with it.
func mentions(text, task string) bool {
	if task == "" {
		return false
	}
	marker := "Shipit task " + task
	for i := 0; ; {
		j := strings.Index(text[i:], marker)
		if j < 0 {
			return false
		}
		end := i + j + len(marker)
		if end == len(text) || !isWord(text[end]) {
			return true
		}
		i = end
	}
}

func isWord(b byte) bool {
	return b == '-' || b == '_' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

var (
	commandName = regexp.MustCompile(`<command-name>([^<]*)</command-name>`)
	commandArgs = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)
)

// summarize is the first nonblank line of a user message without terminal
// controls or bidirectional formatting, at most summaryLimit runes. A
// slash command Claude recorded shows as the command and its arguments.
func summarize(text string) string {
	if name := commandName.FindStringSubmatch(text); name != nil {
		command := name[1]
		if args := commandArgs.FindStringSubmatch(text); args != nil {
			command += " " + args[1]
		}
		text = command
	}
	return firstDisplayLine(text)
}

func firstDisplayLine(text string) string {
	for line := range strings.SplitSeq(text, "\n") {
		if line = strings.TrimSpace(clean(line)); line != "" {
			runes := []rune(line)
			if len(runes) > summaryLimit {
				return string(runes[:summaryLimit-1]) + "…"
			}
			return line
		}
	}
	return ""
}

func clean(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == utf8Error:
			return -1
		case unicode.IsControl(r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r):
			return ' '
		case unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
}

var runName = regexp.MustCompile(`^run_[0-9a-f]{32}$`)

// checkoutRun is the run whose checkout dir is beneath one of the roots,
// or empty. It compares paths only: a released run's checkout is gone.
func checkoutRun(roots []string, dir string) string {
	run := filepath.Base(filepath.Dir(dir))
	if !filepath.IsAbs(dir) || !runName.MatchString(run) {
		return ""
	}
	for _, root := range roots {
		if dir == filepath.Join(root, run, "checkout-"+run) {
			return run
		}
	}
	return ""
}

const utf8Error = '�'

// store reads transcripts beneath one root and remembers what each file
// held while its size and modification time stay the same, so a refresh
// reopens only the transcripts that changed.
type store struct {
	root  string
	mu    sync.Mutex
	cache map[string]cached
	// usage holds each transcript's parsed token usage for Usage.
	usage  map[string]*usageFile
	titles codexTitleIndex
}

type cached struct {
	size   int64
	mod    time.Time
	head   header
	titled bool
}

// header is what a transcript's head says about its conversation.
type header struct {
	id, dir string
	started time.Time
	first   string
	title   string
	bounded bool
}

// file is one transcript a source chose to read.
type file struct {
	path string
	info fs.FileInfo
}

func newStore(root string) *store { return &store{root: root, cache: map[string]cached{}} }

// open is the store's root, refusing paths that leave it. A store that
// does not exist has no conversations.
func (s *store) open() (*os.Root, error) {
	if s.root == "" || !filepath.IsAbs(s.root) {
		return nil, fs.ErrNotExist
	}
	return os.OpenRoot(s.root)
}

// entries lists the directory's regular files and directories beneath the
// root by name, skipping symlinks and every other kind of file.
func entries(root *os.Root, dir string) (files, dirs []fs.DirEntry) {
	f, err := root.Open(dir)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	list, _ := f.ReadDir(-1)
	slices.SortFunc(list, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, e := range list {
		switch {
		case e.Type().IsRegular():
			files = append(files, e)
		case e.IsDir():
			dirs = append(dirs, e)
		}
	}
	return files, dirs
}

// read returns the conversations among files that the query matches,
// parsing each file's head with parse unless it is unchanged since the
// last find.
func (s *store) read(ctx context.Context, root *os.Root, harness string, files []file, q Query, parse func(string, io.Reader) header, bounded bool) ([]Conversation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]cached{}
	var found []Conversation
	var titles map[string]string
	if harness == "codex" && ctx.Err() == nil {
		titles = s.titles.read(root)
	}
	for _, f := range files {
		if ctx.Err() != nil {
			break
		}
		c, ok := s.cache[f.path]
		if !ok || c.size != f.info.Size() || !c.mod.Equal(f.info.ModTime()) {
			c = cached{size: f.info.Size(), mod: f.info.ModTime(), head: readHead(root, f.path, parse)}
		}
		seen[f.path] = c
		h := c.head
		inWorktree, checkout := slices.Contains(q.Dirs, h.dir), checkoutRun(q.RunRoots, h.dir)
		listed := inWorktree || checkout != ""
		bounded = bounded || h.bounded && (h.dir == "" || listed)
		if h.id == "" || !listed || !mentions(h.first, q.Task) {
			continue
		}
		text := promptText(h.first)
		daemon, owner, run, runPhase, skill := daemonRun(text)
		// A daemon run prompt is the conversation of the task its own
		// envelope names, and of no task without one, whatever its
		// untrusted text quotes. A run checkout holds only the
		// conversation of its own run.
		if daemon && owner != q.Task || !inWorktree && run != checkout {
			continue
		}
		if harness == "claude" && !c.titled {
			c.head.title, c.titled = readClaudeTitle(root, f), true
			seen[f.path] = c
		}
		title, phase, token := dispatchTitle(h.first, text, q.Task)
		if run != "" {
			title, phase, token = firstTitle(skill, title), runPhase, ""
		}
		found = append(found, Conversation{Harness: harness, ID: h.id, Dir: h.dir, Started: h.started,
			Updated: f.info.ModTime(), Summary: summarize(h.first), Title: firstTitle(c.head.title, titles[h.id], title),
			Phase: phase, DispatchToken: token, Run: run})
	}
	s.cache = seen
	if bounded || ctx.Err() != nil {
		return found, ErrPartial
	}
	return found, nil
}

// readHead parses the first headLimit bytes of a regular file beneath the
// root. It opens without blocking, so a file replaced by a FIFO after
// listing cannot stall the overview.
func readHead(root *os.Root, path string, parse func(string, io.Reader) header) header {
	f := openRegular(root, path)
	if f == nil {
		return header{}
	}
	defer f.Close()
	window := &io.LimitedReader{R: f, N: headLimit}
	h := parse(path, window)
	h.bounded = h.first == "" && window.N == 0
	return h
}

func openRegular(root *os.Root, path string) *os.File {
	f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil
	}
	return f
}

// lines calls each with every complete JSON line of r until it returns
// false.
func lines(r io.Reader, each func([]byte) bool) {
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			return
		}
		if !each(line) {
			return
		}
	}
}

func decode(line []byte, v any) bool { return json.Unmarshal(line, v) == nil }
