package overview

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

const markdownFixture = "# Fix the **login** flow\n" +
	"\n" +
	"Users see a _blank_ page after `POST /login`.\n" +
	"\n" +
	"## Steps\n" +
	"1. Open the app\n" +
	"2. Sign in\n" +
	"   - with SSO\n" +
	"   - with a [password](https://example.test/pw)\n" +
	"\n" +
	"* [ ] write tests\n" +
	"+ [x] reproduce\n" +
	"\n" +
	"> Reported by support\n" +
	"> > nested quote\n" +
	"\n" +
	"```go\n" +
	"func main() {\n" +
	"\tfmt.Println(\"*not* emphasis\")\n" +
	"}\n" +
	"```\n" +
	"\n" +
	"---\n" +
	"\n" +
	"| Field | Value | Mid |\n" +
	"|:------|------:|:---:|\n" +
	"| a | 1 | x |\n" +
	"| long name | 22 |\n" +
	"\n" +
	"Raw <https://example.test/raw>, ~~old~~ text, ![diagram](https://example.test/d.png) and \\*literal\\*.\n"

// descriptionLines opens the summary with the description and returns the
// styled and plain body lines between its ruled header and the next
// section header.
func descriptionLines(t *testing.T, description string, width int) (styled, plain []string) {
	t.Helper()
	f := newInteractionFixture(t)
	f.value.Description = description
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.width, m.height = width, 200
	styled = strings.Split(m.View().Content, "\n")
	plain = strings.Split(ansi.Strip(m.View().Content), "\n")
	start := slices.IndexFunc(plain, func(line string) bool { return strings.HasPrefix(line, "▾ Current description ─") })
	if start < 0 {
		t.Fatalf("no description heading in %q", plain)
	}
	next := slices.IndexFunc(plain[start+1:], func(line string) bool { return strings.HasPrefix(line, "▾ Relationships") })
	if next < 0 {
		t.Fatalf("no section after the description in %q", plain)
	}
	end := start + next
	for end > start && strings.TrimSpace(plain[end]) == "" {
		end--
	}
	return styled[start+1 : end+1], plain[start+1 : end+1]
}

func TestDescriptionRendersMarkdown(t *testing.T) {
	styled, plain := descriptionLines(t, markdownFixture, 60)
	want := []string{
		"Fix the login flow",
		"",
		"Users see a blank page after POST /login.",
		"",
		"Steps",
		"1. Open the app",
		"2. Sign in",
		"   ◦ with SSO",
		"   ◦ with a password (https://example.test/pw)",
		"",
		"• [ ] write tests",
		"• [x] reproduce",
		"",
		"│ Reported by support",
		"│ │ nested quote",
		"",
		"  func main() {",
		"      fmt.Println(\"*not* emphasis\")",
		"  }",
		"",
		strings.Repeat("─", 60),
		"",
		"Field     │ Value │ Mid",
		"──────────┼───────┼────",
		"a         │     1 │  x",
		"long name │    22 │",
		"",
		"Raw https://example.test/raw, old text, diagram (image",
		"  https://example.test/d.png) and *literal*.",
	}
	for i := range plain {
		plain[i] = strings.TrimRight(plain[i], " ")
	}
	if fmt.Sprint(plain) != fmt.Sprint(want) {
		t.Fatalf("rendered markdown:\n%s\nwant:\n%s", strings.Join(plain, "\n"), strings.Join(want, "\n"))
	}
	for _, part := range []string{
		paint("Fix the ", sgrBold, sgrUnderline) + paint("login", sgrBold, sgrUnderline, sgrBold),
		paint("blank", sgrItalic),
		paint("POST /login", sgrCyan),
		paint("Steps", sgrBold),
		paint("password", sgrUnderline) + paint(" (https://example.test/pw)", sgrFaint),
		paint("func main() {", sgrCyan),
		paint("│", sgrFaint) + " " + paint("│", sgrFaint) + " nested quote",
		paint("https://example.test/raw", sgrUnderline),
		paint("old", sgrStrike),
		paint(strings.Repeat("─", 60), sgrFaint),
		paint("Field", sgrBold),
	} {
		contains(t, strings.Join(styled, "\n"), part)
	}
	assertOnlyStyles(t, strings.Join(styled, "\n"))
}

func TestMarkdownInlineEdgeCases(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"snake_case_name and 2 * 3 * 4", "snake_case_name and 2 * 3 * 4"},
		{"**unclosed and *open", "**unclosed and *open"},
		{"*a **b** c*", paint("a ", sgrItalic) + paint("b", sgrItalic, sgrBold) + paint(" c", sgrItalic)},
		{"__bold__ and _it_", paint("bold", sgrBold) + " and " + paint("it", sgrItalic)},
		{"`` a`b `` and ``` open", paint("a`b", sgrCyan) + " and ``` open"},
		{"[outer [inner]](u) [no url] [x](", paint("outer [inner]", sgrUnderline) + paint(" (u)", sgrFaint) + " [no url] [x]("},
		{"[same](same) [t](<u v> \"title\") [](e)", paint("same", sgrUnderline) + " " + paint("t", sgrUnderline) + paint(" (u v)", sgrFaint) + " " + paint("e", sgrUnderline)},
		{"[a(b)](c(d)) [esc\\]](z)", paint("a(b)", sgrUnderline) + paint(" (c(d))", sgrFaint) + " " + paint("esc]", sgrUnderline) + paint(" (z)", sgrFaint)},
		{"![](i) !not <notalink> <mailto:a@b.c> <http://x y>", paint("image", sgrFaint) + paint(" (i)", sgrFaint) + " !not <notalink> " + paint("mailto:a@b.c", sgrUnderline) + " <http://x y>"},
		{"~single~ and ~~ ~~ trailing \\", "~single~ and ~~ ~~ trailing \\"},
		{"`a`` span `b``", paint("a`` span ", sgrCyan) + "b``"},
		{"_word_end_ x_y_ * spaced *", paint("word_end", sgrItalic) + " x_y_ * spaced *"},
	} {
		if got := inline(tc.in); got != tc.want {
			t.Errorf("inline(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMarkdownBlockEdgeCases(t *testing.T) {
	plainRows := func(md string) []string {
		var out []string
		for _, r := range markdownRows(md) {
			if r.rule {
				out = append(out, ansi.Strip(r.prefix)+"<rule>")
				continue
			}
			out = append(out, ansi.Strip(r.prefix+r.body))
		}
		return out
	}
	for _, tc := range []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"\n\n", nil},
		{"one\r\ntwo\n\n\n\nthree\n\n", []string{"one", "two", "", "three"}},
		{"~~~\ncode\n````\n~~~~ \nafter", []string{"  code", "  ````", "after"}},
		{"  ```\n    indented\n  x\n```", []string{"    indented", "  x"}},
		{"```\nunclosed", []string{"  unclosed"}},
		{"###### six #\n####### seven\n#nospace", []string{"six", "####### seven", "#nospace"}},
		{"- - -\n* * *\n___\n-- not", []string{"<rule>", "<rule>", "<rule>", "-- not"}},
		{"10) ten\n-\n1.no", []string{"10) ten", "-", "1.no"}},
		{"> - quoted item\n>\n> ---", []string{"│ • quoted item", "│", "│ <rule>"}},
		{"a | b\nnot a delimiter\n| x |\n|---|---|\n| 1 | 2 |\n|\nafter", []string{"a | b", "not a delimiter", "x │", "──┼──", "1 │ 2", "|", "after"}},
		{"| a \\| b |\n| --- |\n| `c` |", []string{"a | b", "─────", "c"}},
		{"\tindented plain", []string{"    indented plain"}},
	} {
		got := plainRows(tc.in)
		for i := range got {
			got[i] = strings.TrimRight(got[i], " ")
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("markdownRows(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Prose wraps at words and list continuations stay under the item text. A
// resize re-renders at the new width.
func TestMarkdownWrapsToTheWidthAndFollowsResize(t *testing.T) {
	md := "A paragraph with enough words to wrap across several lines at a narrow width.\n" +
		"- a list item whose text is long enough to wrap onto continuation lines\n" +
		"```\n" + strings.Repeat("x", 50) + "\n```"
	_, narrow := descriptionLines(t, md, 30)
	want := []string{
		"A paragraph with enough",
		"  words to wrap across several",
		"  lines at a narrow width.",
		"• a list item whose text is",
		"  long enough to wrap onto",
		"  continuation lines",
		"  " + strings.Repeat("x", 28),
		"  " + strings.Repeat("x", 22),
	}
	for i := range narrow {
		narrow[i] = strings.TrimRight(narrow[i], " ")
	}
	if fmt.Sprint(narrow) != fmt.Sprint(want) {
		t.Fatalf("narrow layout:\n%s", strings.Join(narrow, "\n"))
	}
	f := newInteractionFixture(t)
	f.value.Description = md
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.height = 200
	_, _ = m.Update(tea.WindowSizeMsg{Width: 30, Height: 200})
	contains(t, visible(m), "  long enough to wrap onto\n")
	_, _ = m.Update(tea.WindowSizeMsg{Width: 132, Height: 200})
	contains(t, visibleMain(m), "A paragraph with enough words to wrap across several lines at a narrow width.\n")
	contains(t, visibleMain(m), "• a list item whose text is long enough to wrap onto continuation lines\n")
}

// Plain text keeps its line breaks, indentation and literal punctuation.
func TestPlainTextBodiesKeepTheirShape(t *testing.T) {
	text := "Steps to reproduce:\nopen the app\n  then press save\n\nexpected 2 * 3 = 6, got snake_case_value"
	_, plain := descriptionLines(t, text, 80)
	want := []string{"Steps to reproduce:", "open the app", "  then press save", "", "expected 2 * 3 = 6, got snake_case_value"}
	for i := range plain {
		plain[i] = strings.TrimRight(plain[i], " ")
	}
	if fmt.Sprint(plain) != fmt.Sprint(want) {
		t.Fatalf("plain text changed shape: %q", plain)
	}
}

// Markdown syntax cannot turn provider text into terminal directives: the
// source is sanitized first and links are shown as text, never OSC 8.
func TestMarkdownNeverEmitsInjectedEscapes(t *testing.T) {
	md := "# " + injected + "\n- [" + injected + "](https://x.test/" + injected + ")\n`" + injected + "`\n```\n" + injected +
		"\n```\n> " + injected + "\n| " + injected + " |\n|---|\n| " + injected + " |\n<https://x.test/\x1b]8;;evil\x07>"
	f := newInteractionFixture(t)
	f.value.Description, f.value.OriginalReport = md, md
	f.comment.Body, f.item.Message, f.item.ActionHint = md, md, md
	for _, at := range []detailLocation{
		{owner: owner, task: f.value.ID},
		{owner: owner, task: f.value.ID, panel: comments},
		{owner: owner, panel: inboxEntry, entry: f.item.ID},
	} {
		m := openFixture(t, f, at)
		m.height = 200
		view := m.View().Content
		assertNoInjectedEscapes(t, view)
		assertOnlyStyles(t, view)
		if strings.Contains(view, "\x1b]") || strings.Contains(view, "\x07") {
			t.Fatalf("hyperlink escape reached the view: %q", view)
		}
	}
}

// A tall rendered description scrolls to its last line and back, with the
// dispatch panel pinned above it.
func TestTallMarkdownDescriptionScrolls(t *testing.T) {
	f := newInteractionFixture(t)
	var b strings.Builder
	for i := 1; i <= 80; i++ {
		fmt.Fprintf(&b, "- **item %02d**\n", i)
	}
	f.value.Description = b.String()
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	rows := detailScreen(m)
	footer := strings.Join(rows[20:], "\n")
	contains(t, footer, "c  custom prompt")
	contains(t, rows[2], "Agents · none running")
	for range 100 {
		key(m, tea.KeyPgDown, 0)
	}
	contains(t, visible(m), "• item 80")
	equal(t, strings.Join(detailScreen(m)[20:], "\n"), footer)
	contains(t, detailScreen(m)[2], "Agents · none running")
	for range 100 {
		key(m, tea.KeyPgUp, 0)
	}
	contains(t, visible(m), "Task        Original task")
}
