package overview

import (
	"regexp"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// Task text is rendered as the common Markdown subset. Every line break is
// kept, as Todoist and plain-text reports expect, so text without Markdown
// keeps its shape. The source is sanitized by evidenceText before parsing and
// the renderer only adds the overview's own SGR styles: links are shown as
// text with their target, never as terminal hyperlinks.

var (
	fenceLine   = regexp.MustCompile("^( {0,3})(`{3,}|~{3,})")
	headingLine = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*?))?(?:[ \t]+#+)?[ \t]*$`)
	ruleLine    = regexp.MustCompile(`^ {0,3}(?:(?:-[ \t]*){3,}|(?:\*[ \t]*){3,}|(?:_[ \t]*){3,})$`)
	itemLine    = regexp.MustCompile(`^( *)([-*+]|[0-9]{1,9}[.)])[ \t]+(.*)$`)
	taskItem    = regexp.MustCompile(`^\[([ xX])\][ \t]+`)
	quoteMark   = regexp.MustCompile(`^ {0,3}> ?`)
	tableRule   = regexp.MustCompile(`^ *\|? *:?-+:? *(?:\| *:?-+:? *)*\|? *$`)
)

// markdownPreview reports whether an artifact preview is rendered as
// Markdown: its name ends in .md, or its first non-blank line starts like a
// heading (`# `), a list item (`- `, `* `) or a table row (`|`). A diff, a
// PEM block, a shell script or a starred separator does not.
func markdownPreview(title, body string) bool {
	if strings.HasSuffix(strings.ToLower(title), ".md") {
		return true
	}
	for _, line := range strings.Split(body, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") || strings.HasPrefix(line, "|")
		}
	}
	return false
}

// markdownRows renders untrusted task text as detail rows.
func markdownRows(source string) []detailRow {
	source = strings.ReplaceAll(strings.ReplaceAll(source, "\r\n", "\n"), "\t", "    ")
	lines := strings.Split(evidenceText(source), "\n")
	var rows []detailRow
	for i := 0; i < len(lines); {
		var block []detailRow
		block, i = markdownBlock(lines, i)
		for _, r := range block {
			if blankRow(r) && (len(rows) == 0 || blankRow(rows[len(rows)-1])) {
				continue
			}
			rows = append(rows, r)
		}
	}
	for len(rows) > 0 && blankRow(rows[len(rows)-1]) {
		rows = rows[:len(rows)-1]
	}
	return rows
}

// blankRow is an empty prose line. Empty code lines are content.
func blankRow(r detailRow) bool { return r.words && r.body == "" && r.prefix == "" }

// markdownBlock renders the block starting at line i and returns the index of
// the next unread line.
func markdownBlock(lines []string, i int) ([]detailRow, int) {
	line := strings.TrimRight(lines[i], " ")
	if open := fenceLine.FindStringSubmatch(line); open != nil {
		return codeBlock(lines, i, len(open[1]), open[2])
	}
	if i+1 < len(lines) && strings.Contains(line, "|") && tableRule.MatchString(lines[i+1]) && strings.Contains(lines[i+1], "|") {
		return table(lines, i)
	}
	return []detailRow{markdownLine(line)}, i + 1
}

// markdownLine renders one line of a paragraph, heading, rule, list item or
// block quote.
func markdownLine(line string) detailRow {
	if mark := quoteMark.FindString(line); mark != "" {
		r := markdownLine(strings.TrimRight(line[len(mark):], " "))
		r.prefix = paint("│", sgrFaint) + " " + r.prefix
		return r
	}
	switch {
	case ruleLine.MatchString(line):
		return detailRow{rule: true}
	case headingLine.MatchString(line):
		match := headingLine.FindStringSubmatch(line)
		styles := []sgr{sgrBold}
		if len(match[1]) == 1 {
			styles = append(styles, sgrUnderline)
		}
		return detailRow{body: inline(match[2], styles...), words: true}
	}
	if item := itemLine.FindStringSubmatch(line); item != nil {
		marker := item[2]
		if strings.ContainsAny(marker, "-*+") {
			marker = "•"
			if item[1] != "" {
				marker = "◦"
			}
		}
		text := item[3]
		if box := taskItem.FindStringSubmatch(text); box != nil {
			marker += " [" + strings.ToLower(box[1]) + "]"
			text = text[len(box[0]):]
		}
		return detailRow{prefix: item[1] + marker + " ", body: inline(text), words: true}
	}
	text := strings.TrimLeft(line, " ")
	return detailRow{prefix: strings.Repeat(" ", len(line)-len(text)), body: inline(text), words: true}
}

// codeBlock renders a fenced block verbatim. An unclosed fence runs to the end.
func codeBlock(lines []string, i, indent int, fence string) ([]detailRow, int) {
	var rows []detailRow
	for i++; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(strings.TrimLeft(line, " "), fence) && strings.Trim(strings.TrimSpace(line), fence[:1]) == "" {
			return rows, i + 1
		}
		trimmed := strings.TrimLeft(line, " ")
		line = strings.Repeat(" ", max(0, len(line)-len(trimmed)-indent)) + trimmed
		rows = append(rows, detailRow{prefix: "  ", body: paint(line, sgrCyan)})
	}
	return rows, i
}

// table renders a pipe table with aligned columns. Rows end at the first line
// without a pipe.
func table(lines []string, i int) ([]detailRow, int) {
	header := cells(lines[i])
	var align []byte
	for _, spec := range cells(lines[i+1]) {
		switch {
		case strings.HasPrefix(spec, ":") && strings.HasSuffix(spec, ":"):
			align = append(align, 'c')
		case strings.HasSuffix(spec, ":"):
			align = append(align, 'r')
		default:
			align = append(align, 'l')
		}
	}
	grid := [][]string{renderCells(header, sgrBold)}
	for i += 2; i < len(lines) && strings.Contains(lines[i], "|") && strings.Trim(lines[i], " |") != ""; i++ {
		grid = append(grid, renderCells(cells(lines[i])))
	}
	widths := make([]int, len(align))
	for _, row := range grid {
		for c := range min(len(row), len(widths)) {
			widths[c] = max(widths[c], ansi.StringWidth(row[c]))
		}
	}
	separator := paint(" │ ", sgrFaint)
	format := func(row []string) detailRow {
		parts := make([]string, len(widths))
		for c, width := range widths {
			cell := ""
			if c < len(row) {
				cell = row[c]
			}
			pad := width - ansi.StringWidth(cell)
			switch align[c] {
			case 'r':
				cell = strings.Repeat(" ", pad) + cell
			case 'c':
				cell = strings.Repeat(" ", pad/2) + cell + strings.Repeat(" ", pad-pad/2)
			default:
				cell += strings.Repeat(" ", pad)
			}
			parts[c] = cell
		}
		return detailRow{body: strings.Join(parts, separator)}
	}
	rules := make([]string, len(widths))
	for c, width := range widths {
		rules[c] = strings.Repeat("─", width)
	}
	rows := []detailRow{format(grid[0]), {body: paint(strings.Join(rules, "─┼─"), sgrFaint)}}
	for _, row := range grid[1:] {
		rows = append(rows, format(row))
	}
	return rows, i
}

// cells splits a table line on unescaped pipes, without its outer pipes.
func cells(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	if strings.HasSuffix(line, "|") && !strings.HasSuffix(line, `\|`) {
		line = line[:len(line)-1]
	}
	var out []string
	start := 0
	for i := 0; i < len(line); i++ {
		switch {
		case line[i] == '\\':
			i++
		case line[i] == '|':
			out = append(out, line[start:i])
			start = i + 1
		}
	}
	out = append(out, line[start:])
	for i := range out {
		out[i] = strings.TrimSpace(strings.ReplaceAll(out[i], `\|`, "|"))
	}
	return out
}

func renderCells(row []string, styles ...sgr) []string {
	out := make([]string, len(row))
	for i, cell := range row {
		out[i] = inline(cell, styles...)
	}
	return out
}

// inline renders code spans, emphasis, strikethrough, links, images, autolinks
// and backslash escapes. Each text run carries every active style, so a
// wrapped or nested span never depends on an outer sequence.
func inline(s string, base ...sgr) string {
	var out, run strings.Builder
	flush := func() {
		out.WriteString(paint(run.String(), base...))
		run.Reset()
	}
	with := func(extra ...sgr) []sgr { return append(append([]sgr{}, base...), extra...) }
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && isPunct(s[i+1]):
			run.WriteByte(s[i+1])
			i += 2
			continue
		case c == '`':
			n := runLength(s, i, '`')
			if end := closingRun(s, i+n, n); end >= 0 {
				code := s[i+n : end]
				if len(code) > 2 && code[0] == ' ' && code[len(code)-1] == ' ' {
					code = code[1 : len(code)-1]
				}
				flush()
				out.WriteString(paint(code, with(sgrCyan)...))
				i = end + n
				continue
			}
			run.WriteString(s[i : i+n])
			i += n
			continue
		case c == '[' || c == '!' && i+1 < len(s) && s[i+1] == '[':
			image := c == '!'
			start := i
			if image {
				start++
			}
			if text, target, end, ok := link(s, start); ok {
				flush()
				switch {
				case image && text == "":
					out.WriteString(paint("image", with(sgrFaint)...))
				case image:
					out.WriteString(inline(text, base...))
				case text == "":
					text = target
					fallthrough
				default:
					out.WriteString(inline(text, with(sgrUnderline)...))
				}
				if target != text {
					label := " ("
					if image && text != "" {
						label += "image "
					}
					out.WriteString(paint(label+target+")", with(sgrFaint)...))
				}
				i = end
				continue
			}
		case c == '<':
			if end := strings.IndexByte(s[i:], '>'); end > 0 && isAutolink(s[i+1:i+end]) {
				flush()
				out.WriteString(paint(s[i+1:i+end], with(sgrUnderline)...))
				i += end + 1
				continue
			}
		case c == '*' || c == '_' || c == '~':
			if inner, size, style, ok := emphasis(s, i); ok {
				flush()
				out.WriteString(inline(inner, with(style)...))
				i += len(inner) + 2*size
				continue
			}
			n := runLength(s, i, c)
			run.WriteString(s[i : i+n])
			i += n
			continue
		}
		run.WriteByte(c)
		i++
	}
	flush()
	return out.String()
}

func isPunct(c byte) bool { return strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", c) >= 0 }

func isWord(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

func runLength(s string, i int, c byte) int {
	n := 0
	for i+n < len(s) && s[i+n] == c {
		n++
	}
	return n
}

// closingRun finds the next run of exactly n backticks at or after i.
func closingRun(s string, i, n int) int {
	for i < len(s) {
		at := strings.IndexByte(s[i:], '`')
		if at < 0 {
			return -1
		}
		i += at
		size := runLength(s, i, '`')
		if size == n {
			return i
		}
		i += size
	}
	return -1
}

// link parses [text](target) at s[i] and returns the index after it.
func link(s string, i int) (text, target string, end int, ok bool) {
	close := matching(s, i, '[', ']')
	if close < 0 || close+1 >= len(s) || s[close+1] != '(' {
		return "", "", 0, false
	}
	paren := matching(s, close+1, '(', ')')
	if paren < 0 {
		return "", "", 0, false
	}
	target = strings.TrimSpace(s[close+2 : paren])
	if strings.HasPrefix(target, "<") {
		if gt := strings.IndexByte(target, '>'); gt > 0 {
			target = target[1:gt]
		}
	} else if space := strings.IndexByte(target, ' '); space >= 0 {
		target = target[:space]
	}
	return s[i+1 : close], target, paren + 1, true
}

// matching returns the index of the bracket closing the one at s[i], skipping
// escaped and nested brackets.
func matching(s string, i int, open, close byte) int {
	depth := 0
	for ; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isAutolink(s string) bool {
	return !strings.ContainsAny(s, " <") &&
		(strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "mailto:"))
}

// emphasis parses a delimited span at s[i]. Underscores only open and close
// at word boundaries, so identifiers such as snake_case stay literal.
func emphasis(s string, i int) (inner string, size int, style sgr, ok bool) {
	c := s[i]
	size = min(runLength(s, i, c), 2)
	switch {
	case c == '~' && size == 1:
		return "", 0, "", false
	case c == '~':
		style = sgrStrike
	case size == 2:
		style = sgrBold
	default:
		style = sgrItalic
	}
	open := i + size
	if open >= len(s) || s[open] == ' ' || c == '_' && i > 0 && isWord(s[i-1]) {
		return "", 0, "", false
	}
	delimiter := s[i:open]
	for j := open + 1; j+size <= len(s); j++ {
		if !strings.HasPrefix(s[j:], delimiter) {
			continue
		}
		next := runLength(s, j, c)
		switch {
		case size == 1 && next > 1:
			j += next - 1
		case s[j-1] == ' ', c == '_' && j+size < len(s) && isWord(s[j+size]):
		default:
			return s[open:j], size, style, true
		}
	}
	return "", 0, "", false
}
