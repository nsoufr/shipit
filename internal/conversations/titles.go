package conversations

import (
	"bufio"
	"io"
	"io/fs"
	"os"
	"regexp"
	"strings"

	"github.com/contribyard/shipit/internal/flow"
)

var (
	dispatchLine   = regexp.MustCompile(`^(?:[/$]([^ \t]+) )?Shipit task ([^ \t]+) in project [^ \t]+ \(([^, ]+), revision [0-9]+(?:, session (` + sessionUUIDPattern + `))?\):(?: |$)`)
	daemonDispatch = regexp.MustCompile(`(?m)^(?:[/$][^ \t]+ )?Shipit task ([^ \t]+) in project [^ \t]+ \(phase [^, ]+, revision [0-9]+, run (run_[0-9a-f]{32})\)\.\nUse the executable in SHIPIT_BIN with task report and --run-id (run_[0-9a-f]{32}) to report the outcome\.$`)
	daemonInline   = regexp.MustCompile(`^Shipit sent the [^ \t]+ skill inline because the harness lacks its current version\. Follow its instructions for the task below\.\n\n`)
	inlineSkill    = regexp.MustCompile(`^Shipit sent the ([^ \t]+) skill inline because it is not installed in (?:Claude|Codex)\.`)
)

func promptText(first string) string {
	text := strings.TrimSpace(first)
	if strings.HasPrefix(text, "<command-") {
		name, args := commandName.FindStringSubmatch(text), commandArgs.FindStringSubmatch(text)
		if name != nil && args != nil {
			return name[1] + " " + args[1]
		}
	}
	return text
}

// daemonPrompt recognizes Shipit's batch envelope for runs that borrowed
// a main checkout. These transcripts belong to daemon runs too.
func daemonPrompt(text, task string) bool {
	inline := daemonInline.MatchString(text)
	for _, match := range daemonDispatch.FindAllStringSubmatchIndex(text, -1) {
		if (match[0] == 0 || inline) && text[match[2]:match[3]] == task &&
			text[match[4]:match[5]] == text[match[6]:match[7]] {
			return true
		}
	}
	return false
}

// dispatchTitle interprets only the dispatch envelope Shipit sends. A task
// marker quoted elsewhere in a conversation can match the task but carries
// no dispatch phase.
func dispatchTitle(first, text string, q Query) (title, phase, token string) {
	var skill string
	if inline := inlineSkill.FindStringSubmatch(text); inline != nil && flow.ValidName(inline[1]) {
		const ending = "\n</shipit-skill>\n\n"
		if end := strings.LastIndex(text, ending); end >= 0 {
			skill, text = inline[1], text[end+len(ending):]
		}
	}

	line, rest, _ := strings.Cut(text, "\n")
	if q.Project != "" {
		brief := ProjectBrief(q.Project)
		if line == brief {
			return firstTitle(skill, firstDisplayLine(rest), "Project session"), "", ""
		}
		invocation, ok := strings.CutSuffix(line, " "+brief)
		if ok && (strings.HasPrefix(invocation, "/") || strings.HasPrefix(invocation, "$")) && flow.ValidName(invocation[1:]) {
			return invocation[1:], "", ""
		}
		return summarize(first), "", ""
	}
	dispatch := dispatchLine.FindStringSubmatch(line)
	if dispatch == nil || dispatch[2] != q.Task || dispatch[1] != "" && !flow.ValidName(dispatch[1]) {
		return summarize(first), "", ""
	}

	phase = dispatch[3]
	if !flow.ValidName(phase) {
		phase = ""
	}
	return firstTitle(skill, dispatch[1], firstDisplayLine(rest)), phase, dispatch[4]
}

func firstTitle(titles ...string) string {
	for _, title := range titles {
		if title != "" {
			return title
		}
	}
	return ""
}

// readClaudeTitle scans only complete records from the transcript's tail.
// Manual names take precedence over automatic titles.
func readClaudeTitle(root *os.Root, transcript file) string {
	f := openRegular(root, transcript.path)
	if f == nil {
		return ""
	}
	defer f.Close()

	var custom, automatic string
	lines(titleWindow(f, transcript.info.Size()), func(raw []byte) bool {
		var line struct {
			Type   string `json:"type"`
			Custom string `json:"customTitle"`
			Auto   string `json:"aiTitle"`
		}
		if decode(raw, &line) {
			switch line.Type {
			case "custom-title":
				custom = firstTitle(firstDisplayLine(line.Custom), custom)
			case "ai-title":
				automatic = firstTitle(firstDisplayLine(line.Auto), automatic)
			}
		}
		return true
	})
	return firstTitle(custom, automatic)
}

func titleWindow(f *os.File, size int64) io.Reader {
	if size <= headLimit {
		return io.NewSectionReader(f, 0, headLimit)
	}
	// Include the byte just before the window to distinguish a complete
	// first record from the remainder of a truncated record.
	tail := bufio.NewReader(io.NewSectionReader(f, size-headLimit-1, headLimit+1))
	_, _ = tail.ReadBytes('\n')
	return tail
}

type codexTitleIndex struct {
	info   fs.FileInfo
	titles map[string]string
}

func (c *codexTitleIndex) read(root *os.Root) map[string]string {
	const index = "session_index.jsonl"
	info, err := root.Lstat(index)
	if err != nil || !info.Mode().IsRegular() {
		*c = codexTitleIndex{}
		return nil
	}
	if c.info != nil && os.SameFile(c.info, info) && c.info.Size() == info.Size() && c.info.ModTime().Equal(info.ModTime()) {
		return c.titles
	}
	f := openRegular(root, index)
	if f == nil {
		*c = codexTitleIndex{}
		return nil
	}
	defer f.Close()
	titles := map[string]string{}
	lines(titleWindow(f, info.Size()), func(raw []byte) bool {
		var line struct {
			ID    string `json:"id"`
			Title string `json:"thread_name"`
		}
		if decode(raw, &line) && sessionUUID.MatchString(line.ID) {
			if title := firstDisplayLine(line.Title); title != "" {
				titles[line.ID] = title
			}
		}
		return true
	})
	*c = codexTitleIndex{info, titles}
	return titles
}
