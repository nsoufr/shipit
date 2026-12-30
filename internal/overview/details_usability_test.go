package overview

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// Task 83, items 5 to 11: the task details name things before their IDs,
// never break a word, keep the identity rows and the sidebar on 80×24,
// render Markdown previews, show one banner for a running session,
// pre-fill the actor and head the record tabs only when there are pages.

// Item 5: the Summary's first row is the title, with the short ID and the
// revision dim after it, or on a dim row under it when they do not fit.
func TestSummaryTaskRowNamesTheTitleBeforeItsID(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	equal(t, mainScreen(m)[2], "Task        Original task · task-1 · rev 4")
	contains(t, m.View().Content, paint("Task        ", sgrFaint)+"Original task"+paint(" · task-1 · rev 4", sgrFaint))
	// A title that fits alone but not with the ID puts the ID on a dim row
	// under the value column.
	f.value.Title = strings.Repeat("word ", 10) + "title"
	apply(m, key(m, 'r', 0))
	rows := mainScreen(m)
	equal(t, rows[2], "Task        "+f.value.Title)
	equal(t, rows[3], "            task-1 · rev 4")
	equal(t, rows[4], "Phase       Shaping")
	contains(t, m.View().Content, "\n            "+paint("task-1 · rev 4", sgrFaint)+" ")
	// Without a title the ID is the name, undimmed.
	f.value.Title = ""
	apply(m, key(m, 'r', 0))
	equal(t, mainScreen(m)[2], "Task        task-1 · rev 4")
	contains(t, m.View().Content, paint("Task        ", sgrFaint)+"task-1 · rev 4 ")
	// A long ID is shortened to eight characters.
	f.value.ID, f.value.Title = tracking.TaskID(strings.Repeat("c", 64)), "Original task"
	m = openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	equal(t, mainScreen(m)[2], "Task        Original task · cccccccc · rev 4")
	assertOnlyStyles(t, m.View().Content)
}

// Item 5: an inbox entry names its project from the board and its task
// from the board's card when they are loaded, else shows the short ID.
func TestInboxEntryNamesTheProjectAndTheTask(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, panel: inboxEntry, entry: f.item.ID})
	text := visibleMain(m)
	contains(t, text, "Project     Fixture project · aaaaaaaa\n")
	contains(t, text, "Task        task-1\n")
	contains(t, m.View().Content, paint("Project     ", sgrFaint)+"Fixture project"+paint(" · aaaaaaaa", sgrFaint))
	if strings.Contains(text, string(owner)) {
		t.Fatalf("entry shows the full project ID: %q", text)
	}
	// The board's card supplies the title, on a phase tab or on Overview.
	m.saved.board.Cards = []tracking.OverviewCard{{TaskID: "other", Title: "Other"}, {TaskID: f.value.ID, Title: "Original task"}}
	contains(t, visibleMain(m), "Task        Original task · task-1\n")
	m.saved.board.Cards = nil
	m.saved.all = []boardCard{{OverviewCard: tracking.OverviewCard{TaskID: f.value.ID, Title: "From overview"}}}
	contains(t, visibleMain(m), "Task        From overview · task-1\n")
	contains(t, m.View().Content, paint("Task        ", sgrFaint)+"From overview"+paint(" · task-1", sgrFaint))
	// Another project's board lends neither name.
	m.saved.board.ProjectID = another
	text = visibleMain(m)
	contains(t, text, "Project     aaaaaaaa\n")
	contains(t, text, "Task        task-1\n")
	// A long task ID is shortened like every other.
	m.saved.board.ProjectID = owner
	f.item.TaskID = tracking.TaskID(strings.Repeat("e", 64))
	apply(m, key(m, 'r', 0))
	contains(t, visibleMain(m), "Task        eeeeeeee\n")
	assertOnlyStyles(t, m.View().Content)
}

// Item 5: a comment row names its author and age, with the short ID dim;
// the Recorded row keeps the exact time and provenance.
func TestCommentRowsNameTheAuthorAndAge(t *testing.T) {
	f := newInteractionFixture(t)
	f.comment.Provenance = tracking.Provenance{Source: tracking.SourceHuman, Author: "Reviewer"}
	f.comment.RecordedAt = fakeNow.Add(-3 * time.Hour)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: comments})
	text := visibleMain(m)
	contains(t, text, "Comment     Reviewer · 3h ago · comment\n")
	contains(t, text, "Recorded    2026-12-09 06:00:00Z (3h ago) · human · author Reviewer\n")
	contains(t, m.View().Content, paint("Comment     ", sgrFaint)+"Reviewer · 3h ago"+paint(" · comment", sgrFaint))
	// Without an author the source stands in; without a time the age is unknown.
	f.comment.Provenance, f.comment.RecordedAt = tracking.Provenance{Source: tracking.SourceHarness}, time.Time{}
	apply(m, key(m, 'r', 0))
	fixedClock(m)
	contains(t, visibleMain(m), "Comment     harness · time unknown · comment\n")
	f.comment.Provenance = tracking.Provenance{}
	f.comment.ID = tracking.CommentID(strings.Repeat("d", 64))
	apply(m, key(m, 'r', 0))
	fixedClock(m)
	contains(t, visibleMain(m), "Comment     unknown source · time unknown · dddddddd\n")
	if strings.Contains(visible(m), string(f.comment.ID)) {
		t.Fatalf("comment shows its full ID: %q", visible(m))
	}
	assertOnlyStyles(t, m.View().Content)
}

// Item 5: artifact rows keep the title, the version and the size with the
// short ID dim, and the preview shows the ends of the SHA-256.
func TestArtifactRowsKeepTheTitleAndVersionWithTheIDDim(t *testing.T) {
	f := newInteractionFixture(t)
	f.artifact.ID = tracking.ArtifactID("0123456789abcdef0123456789abcdef")
	f.artifact.SHA256 = "01234567" + strings.Repeat("m", 51) + "vwxyz"
	f.exportMeta = f.artifact
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: artifacts})
	contains(t, visibleMain(m), "› QA evidence  ] /2 · 8 bytes · 01234567\n")
	contains(t, m.View().Content, "QA evidence  ] /2 · 8 bytes"+paint(" · 01234567", sgrFaint))
	if strings.Contains(visible(m), string(f.artifact.ID)) {
		t.Fatalf("artifact row shows the full ID: %q", visible(m))
	}
	apply(m, key(m, 'v', 0))
	fixedClock(m)
	contains(t, visibleMain(m), "› QA evidence  ] /2 · 8 bytes · 01234567\n")
	apply(m, key(m, tea.KeyEnter, 0))
	fixedClock(m)
	text := visibleMain(m)
	contains(t, text, "Artifact    QA evidence  ] /2 · 01234567\n")
	contains(t, text, "Integrity   Verified preview · 8 bytes · SHA-256 01234567…vwxyz\n")
	contains(t, m.View().Content, paint("Artifact    ", sgrFaint)+"QA evidence  ] /2"+paint(" · 01234567", sgrFaint))
	if strings.Contains(text, f.artifact.SHA256) || strings.Contains(text, string(f.artifact.ID)) {
		t.Fatalf("preview shows a full hash: %q", text)
	}
	f.artifact.Size = previewLimit + 1
	apply(m, key(m, 'r', 0))
	contains(t, visibleMain(m), "Integrity   Metadata only · 32769 bytes · recorded SHA-256 01234567…vwxyz\n")
	// Without a title the short ID is the name.
	f.artifact.Title, f.artifact.Size = "", 8
	f.exportMeta = f.artifact
	apply(m, key(m, 'r', 0))
	contains(t, visibleMain(m), "Artifact    01234567 /2\n")
	key(m, tea.KeyEscape, 0)
	key(m, tea.KeyEscape, 0)
	apply(m, key(m, 'r', 0))
	contains(t, visibleMain(m), "› 01234567 /2 · 8 bytes\n")
	assertOnlyStyles(t, m.View().Content)
	for _, tc := range []struct{ in, want string }{
		{"", ""}, {"abc", "abc"}, {"0123456789abc", "0123456789abc"}, {"0123456789abcd", "01234567…9abcd"},
	} {
		equal(t, shortDigest(tc.in), tc.want)
	}
}

// boxRows are the rows of the open confirmation box without its borders.
func boxRows(t *testing.T, m *Model) []string {
	t.Helper()
	box := slicesWithPrefix(detailScreen(m), "┌", "└")
	if len(box) < 3 {
		t.Fatalf("no confirmation box in %q", detailScreen(m))
	}
	rows := make([]string, 0, len(box)-2)
	for _, row := range box[1 : len(box)-1] {
		rows = append(rows, strings.TrimRight(strings.TrimSuffix(strings.TrimPrefix(row, "│ "), "│"), " "))
	}
	return rows
}

// Item 5: a confirmation box opens with the name and keeps the full ID on a
// dim row under it, because the daemon re-checks that.
func TestConfirmationBoxesOpenWithTheNameAndKeepTheID(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBacklog
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	key(m, 's', 0)
	rows := boxRows(t, m)
	equal(t, rows[0], "Subject  Original task")
	equal(t, rows[1], "         Task task-1 · revision 4 · backlog")
	contains(t, m.View().Content, "│ "+paint("Subject ", sgrFaint)+" Original task")
	contains(t, m.View().Content, "│          "+paint("Task task-1 · revision 4 · backlog", sgrFaint))
	key(m, tea.KeyEscape, 0)
	key(m, 'a', 0)
	key(m, '2', 0)
	rows = boxRows(t, m)
	equal(t, rows[0], "Subject  Original task")
	equal(t, rows[1], "         Task task-1 · revision 4 · Original task")
	key(m, tea.KeyEscape, 0)
	key(m, tea.KeyEscape, 0)

	// Inbox actions name the entry by its message.
	apply(m, m.openDetail(detailLocation{owner: owner, panel: inboxEntry, entry: f.item.ID}))
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	rows = boxRows(t, m)
	equal(t, rows[0], "Subject  Findings message")
	equal(t, rows[1], "         Inbox inbox-1 · revision 3 · findings")
	assertOnlyStyles(t, m.View().Content)
	key(m, tea.KeyEscape, 0)
	// A long message is cut to its first line, like a card title.
	f.item.Message = strings.Repeat("long message ", 10) + "\nsecond line"
	apply(m, key(m, 'r', 0))
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	rows = boxRows(t, m)
	equal(t, rows[0], "Subject  "+strings.Repeat("long message ", 3)+"long message")
	equal(t, rows[1], "         long me…")
	equal(t, rows[2], "         Inbox inbox-1 · revision 3 · findings")

	// Resuming an autopilot run or a conversation names the task or the
	// conversation.
	items := []conversations.Conversation{{Harness: "claude", ID: "talk-1", Dir: "/work/repo", Updated: fakeNow.Add(-time.Minute), Title: "Fix the login"}}
	m, _ = talking(t, f, items, nil)
	m.reviewRun(m.detail(), "run-1", conversations.Conversation{Harness: "codex"})
	rows = boxRows(t, m)
	equal(t, rows[0], "Subject  Original task")
	equal(t, rows[1], "         Autopilot run run-1 · task task-1 · revision 4")
	key(m, tea.KeyEscape, 0)
	drain(m, m.showTab(m.detail(), talks))
	key(m, tea.KeyEnter, 0)
	rows = boxRows(t, m)
	equal(t, rows[0], "Subject  Fix the login")
	// The timestamp is one token: it is not broken at its hyphens.
	equal(t, rows[1], "         Conversation talk-1 · task task-1 · updated")
	equal(t, rows[2], "         2026-12-09T08:59:00Z")
	// Without a title the conversation keeps the subject as its first row.
	key(m, tea.KeyEscape, 0)
	m.detail().talks.items[0].Title = ""
	key(m, tea.KeyEnter, 0)
	rows = boxRows(t, m)
	equal(t, rows[0], "Subject  Conversation talk-1 · task task-1 · updated")
	equal(t, rows[1], "         2026-12-09T08:59:00Z")
}

// Item 6: a directory is one row, truncated from the left at a "/".
func TestPathTailDropsLeadingSegments(t *testing.T) {
	for _, tc := range []struct {
		dir   string
		width int
		want  string
	}{
		{"/home/n/dev/repo", 40, "/home/n/dev/repo"},
		{"/home/n/dev/repo", 16, "/home/n/dev/repo"},
		{"/home/n/dev/repo", 15, "…/n/dev/repo"},
		{"/home/n/dev/repo", 12, "…/n/dev/repo"},
		{"/home/n/dev/repo", 11, "…/dev/repo"},
		{"/home/n/dev/repo", 6, "…/repo"},
		{"/home/n/dev/repo", 5, "…repo"},
		{"/home/n/dev/repo", 3, "…po"},
		{"/home/n/dev/repo", 1, "…"},
		{"/home/n/dev/repo", 0, ""},
		{"~/dev/fixture", 9, "…/fixture"},
		{"relative", 4, "…ive"},
		{"", 5, ""},
	} {
		if got := pathTail(tc.dir, tc.width); got != tc.want {
			t.Errorf("pathTail(%q, %d) = %q, want %q", tc.dir, tc.width, got, tc.want)
		}
	}
}

// Item 6: the sidebar and the launch review never break a directory.
func TestSidebarAndLaunchReviewKeepTheDirectoryWhole(t *testing.T) {
	const dir = "/home/nando/dev/contribyard/shipit-worktrees/task-83/very/deep"
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBacklog
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) { return dir, "" })
	rows := detailScreen(m)
	contains(t, rows[3], "│ In …/shipit-worktrees/task-83/very/deep")
	if text := visible(m); strings.Contains(text, "/home/nando") || strings.Contains(text, "contribyard") {
		t.Fatalf("sidebar wrapped the directory: %q", text)
	}
	contains(t, m.View().Content, m.tint("In …/shipit-worktrees/task-83/very/deep", toneDim))
	// The review keeps the directory one token: whole when it fits a row.
	key(m, 's', 0)
	contains(t, visible(m), "│ "+dir+" ")
	key(m, tea.KeyEscape, 0)
	// On a narrow box the token is truncated from the left instead of broken.
	m.width = 40
	key(m, 's', 0)
	contains(t, visible(m), "│ …/shipit-worktrees/task-83/very/deep │")
	if got := m.detail().confirmation.items[0].dispatch.Dir; got != dir {
		t.Fatalf("display changed the request's directory: %q", got)
	}
	// A resume names the conversation's directory the same way.
	key(m, tea.KeyEscape, 0)
	items := []conversations.Conversation{{Harness: "claude", ID: "talk-1", Dir: dir, Updated: fakeNow}}
	m, _ = talking(t, f, items, nil)
	m.width = 40
	drain(m, m.showTab(m.detail(), talks))
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ …/shipit-worktrees/task-83/very/deep │")
	assertOnlyStyles(t, m.View().Content)
}

// Item 6: labelled confirmation rows wrap at spaces, and only a token longer
// than the row is broken.
func TestConfirmationRowsWrapAtSpaces(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, panel: inboxEntry, entry: f.item.ID})
	m.width = 40
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	rows := boxRows(t, m)
	equal(t, rows[0], "Subject  Findings message")
	equal(t, rows[1], "         Inbox inbox-1 · revision 3")
	equal(t, rows[2], "         · findings")
	words := map[string]bool{}
	for _, word := range strings.Fields("Subject Findings message Inbox inbox-1 · revision 3 · findings Check the daemon re-checks this subject before it applies") {
		words[word] = true
	}
	for _, row := range rows[:3] {
		for _, word := range strings.Fields(row) {
			if !words[word] {
				t.Fatalf("box split a word: %q in %q", word, rows)
			}
		}
	}
	for _, row := range slicesWithPrefix(detailScreen(m), "┌", "└") {
		if ansi.StringWidth(row) != 40 {
			t.Fatalf("box row is not 40 columns: %q", row)
		}
	}
	key(m, tea.KeyEscape, 0)
	// A token longer than the row is still broken rather than lost.
	f.item.Message = strings.Repeat("x", 50)
	apply(m, key(m, 'r', 0))
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	rows = boxRows(t, m)
	equal(t, rows[0], "Subject  "+strings.Repeat("x", 27))
	equal(t, rows[1], "         "+strings.Repeat("x", 23))
	assertOnlyStyles(t, m.View().Content)
}

// Item 7: below 100 columns the sidebar is one line until A expands it.
func TestNarrowSidebarCollapsesUntilAExpandsIt(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Phase = tracking.PhaseBacklog
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.width = 80
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) { return "/home/n/dev/repo", "" })
	rows := detailScreen(m)
	equal(t, rows[2], "Agents · none running · /home/n/dev/repo · A expands")
	equal(t, rows[3], "Task        Original task · task-1 · rev 4")
	contains(t, m.View().Content, m.tint("Agents · none running · /home/n/dev/repo · A expands", toneDim))
	if text := visible(m); strings.Contains(text, "Current phase") || strings.Contains(text, "In /home") {
		t.Fatalf("collapsed sidebar shows stacked rows: %q", text)
	}
	key(m, 'A', 0)
	rows = detailScreen(m)
	equal(t, rows[2], "Agents · none running")
	equal(t, rows[3], "In /home/n/dev/repo")
	contains(t, visible(m), "Current phase · Backlog")
	_, _ = m.Update(tea.KeyPressMsg{Code: 'a', Mod: tea.ModShift})
	equal(t, detailScreen(m)[2], "Agents · none running · /home/n/dev/repo · A expands")
	// A nested view inherits the expanded sidebar.
	key(m, 'A', 0)
	apply(m, key(m, tea.KeyTab, 0))
	apply(m, key(m, tea.KeyTab, 0))
	apply(m, key(m, tea.KeyEnter, 0))
	equal(t, m.detail().panel, preview)
	contains(t, visible(m), "Current phase · Backlog")
	key(m, tea.KeyEscape, 0)
	key(m, 'A', 0)
	// The directory is truncated from the left to the room that is left,
	// and a running session counts.
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) {
		return "/home/nando/dev/contribyard/shipit-worktrees/task-83/very/deep/path", ""
	})
	m.live = []sessionhost.Session{running(f.value.ID, Codex, "codex-1", time.Minute)}
	equal(t, detailScreen(m)[2], "Agents · 1 running · …/shipit-worktrees/task-83/very/deep/path · A expands")
	// Without a directory the line omits it.
	m.SetDispatchCheck(nil)
	equal(t, detailScreen(m)[2], "Agents · 1 running · A expands")
	// Expanded, the narrow sidebar keeps a run's marker, count and age.
	f.status.Candidates = []tracking.RunID{"failed"}
	f.status.CandidateDetails = map[tracking.RunID]tracking.RunDetails{"failed": {Phase: f.value.Phase, Adapter: "claude",
		StartedAt: fakeNow.Add(-4 * time.Minute), Outcome: tracking.RunFailed, Attempt: 6, Limit: 6}}
	drain(m, m.loadDetail())
	fixedClock(m)
	key(m, 'A', 0)
	contains(t, visible(m), "✕ Claude · 6/6 · 4m\n")
	key(m, 'A', 0)
	// At 100 columns the sidebar is beside the content and A changes nothing.
	m.width = 100
	before := visible(m)
	key(m, 'A', 0)
	equal(t, visible(m), before)
	contains(t, before, "│ Agents · 1 running")
	assertOnlyStyles(t, m.View().Content)
}

// Item 7: below 100 columns the Task, Phase, Status and Project rows stay
// above the scrolling body, so following a section never hides them.
func TestNarrowSummaryPinsTheIdentityRows(t *testing.T) {
	f := newInteractionFixture(t)
	f.value.Description = strings.Repeat("- line\n", 60)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID})
	m.width = 80
	identity := []string{"Task        Original task · task-1 · rev 4", "Phase       Shaping", "Status      ◆ Waiting for user", "Project     Fixture project · aaaaaaaa"}
	check := func() {
		t.Helper()
		rows := detailScreen(m)
		equal(t, len(rows), 24)
		for i, want := range identity {
			equal(t, rows[3+i], want)
		}
		if n := strings.Count(visible(m), "Task        Original task"); n != 1 {
			t.Fatalf("the Task row appears %d times: %q", n, rows)
		}
	}
	check()
	for range 100 {
		key(m, tea.KeyPgDown, 0)
	}
	contains(t, visible(m), "• line")
	check()
	for range 3 {
		key(m, tea.KeyDown, 0)
	}
	contains(t, visible(m), "▾ Release")
	check()
	// The Pull request row is identity too.
	f.value.PRURL = "https://example.invalid/pull/1"
	apply(m, key(m, 'r', 0))
	contains(t, detailScreen(m)[6], f.value.PRURL)
	equal(t, detailScreen(m)[7], identity[3])
	// A tiny terminal cuts the pinned rows rather than overflowing.
	m.height = 8
	if rows := detailScreen(m); len(rows) > 8 {
		t.Fatalf("8-row terminal drew %d rows: %q", len(rows), rows)
	}
	// At 100 columns and more the identity rows scroll with the body.
	m.width, m.height = 100, 24
	for range 100 {
		key(m, tea.KeyPgDown, 0)
	}
	if strings.Contains(visible(m), "Task        Original task") {
		t.Fatalf("wide summary pinned the identity rows: %q", visible(m))
	}
}

// Item 8: an artifact preview renders Markdown when its name ends in .md or
// its first line starts like Markdown; other previews stay verbatim.
func TestArtifactPreviewRendersMarkdown(t *testing.T) {
	f := newInteractionFixture(t)
	show := func(title, body string) *Model {
		t.Helper()
		f.artifact.Title, f.artifact.Size = title, int64(len(body))
		f.exportBody, f.exportMeta = body, f.artifact
		return openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: preview, artifact: f.artifact})
	}
	m := show("plan.md", "# Plan\n\n- first step\n")
	contains(t, m.View().Content, paint("Plan", sgrBold, sgrUnderline))
	contains(t, visible(m), "• first step")
	m = show("notes", "\n\n| a | b |\n|---|---|\n| 1 | 2 |\n")
	contains(t, visible(m), "─┼─")
	m = show("notes", "* item one\n")
	contains(t, visible(m), "• item one")
	m = show("notes", "- [x] done\n")
	contains(t, visible(m), "• [x] done")
	m = show("notes", "plain text\n# not a heading\n")
	contains(t, visible(m), "# not a heading")
	if strings.Contains(m.View().Content, paint("not a heading", sgrBold, sgrUnderline)) {
		t.Fatalf("verbatim preview rendered Markdown: %q", m.View().Content)
	}
	for _, tc := range []struct {
		title, body string
		want        bool
	}{
		{"x.md", "text", true}, {"x.MD", "text", true}, {"x.md", "", true}, {"x.mdx", "text", false},
		{"x", "# h", true}, {"x", "  - a", true}, {"x", "*a*", false}, {"x", "| a |", true}, {"x", "\n \n# h", true},
		{"x", "text", false}, {"x", "", false}, {"x", "text\n# h", false},
	} {
		if got := markdownPreview(tc.title, tc.body); got != tc.want {
			t.Errorf("markdownPreview(%q, %q) = %v", tc.title, tc.body, got)
		}
	}
}

// Item 9: after Shift+← the banner and the sidebar row remain and the body
// row goes; below 100 columns the banner alone remains.
func TestDetachedSessionShowsOneBanner(t *testing.T) {
	f := newInteractionFixture(t)
	s := running(f.value.ID, Claude, "shipit-task-1-claude-1", 0)
	m, host := withSessions(t, f)
	host.items = []sessionhost.Session{s}
	m.dispatch = Dispatch{TaskID: f.value.ID, Harness: Claude}
	m.ReturnDetached(s)
	drain(m, m.resume)
	fixedClock(m)
	text := visible(m)
	contains(t, text, "Claude is still running · ⏎ or r to return")
	contains(t, text, "[1] ● Claude · phase unknown · started")
	contains(t, text, "1 session  x end  r return")
	if strings.Contains(text, "session running") || strings.Contains(text, "returns to Claude") {
		t.Fatalf("body repeats the banner: %q", text)
	}
	quits(t, key(m, tea.KeyEnter, 0))
	m.ReturnDetached(s)
	drain(m, m.resume)
	m.width = 80
	text = visible(m)
	contains(t, text, "Claude is still running · ⏎ or r to return")
	contains(t, text, "Agents · 1 running")
	if strings.Contains(text, "session running") || strings.Contains(text, "[1] ●") {
		t.Fatalf("narrow task repeats the banner: %q", text)
	}
	quits(t, key(m, tea.KeyEnter, 0))
}

// Item 10: inbox actions pre-fill the actor from $USER, else overview, keep
// it editable and remember the last value for the session.
func TestInboxActionsPrefillTheActor(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, panel: inboxEntry, entry: f.item.ID})
	m.actor = "nando"
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ Actor (audit label)")
	contains(t, visible(m), "│ > nando_")
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ Actor    nando")
	apply(m, apply(m, key(m, 'y', 0)))
	contains(t, visible(m), "Decision recorded")
	if len(f.writes) != 1 || f.writes[0].resolution.Actor != "nando" {
		t.Fatalf("writes %+v", f.writes)
	}
	// The field is editable, and the value entered is remembered.
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	key(m, 'u', tea.ModCtrl)
	enterText(m, "other person")
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ Actor    other person")
	apply(m, apply(m, key(m, 'y', 0)))
	equal(t, f.writes[1].resolution.Actor, "other person")
	key(m, 'a', 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ > other person_")
	key(m, tea.KeyEscape, 0)
	// A cleared field is still refused, and the prefill returns after the denial.
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	key(m, 'u', tea.ModCtrl)
	key(m, tea.KeyEnter, 0)
	key(m, 'y', 0)
	contains(t, visible(m), "│ Enter a nonempty actor audit label")
	contains(t, visible(m), "│ > other person_")
	key(m, tea.KeyEscape, 0)
	// A blank value from the environment leaves overview; control characters
	// never reach the input.
	m.actor = " "
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ > overview_")
	key(m, tea.KeyEscape, 0)
	m.actor = "env\x1b[31m user"
	key(m, 'a', 0)
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "│ > env[31m user_")
	assertOnlyStyles(t, m.View().Content)
	// The overview starts with the login name.
	t.Setenv("USER", "login name")
	equal(t, New(t.Context(), f, owner, false).actor, "login name")
}

// Item 11: record tabs head their pages only when there are several and
// say what an empty tab holds.
func TestRecordTabsHeadPagesAndNameEmptyStates(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: comments})
	text := visibleMain(m)
	contains(t, text, "\nPage 1 · more\n")
	contains(t, text, "More records on PgDn")
	contains(t, m.View().Content, paint("Page 1 · more", sgrFaint))
	apply(m, key(m, tea.KeyPgDown, 0))
	text = visibleMain(m)
	contains(t, text, "\nPage 2 of 2\n")
	contains(t, text, "No records on this page")
	apply(m, key(m, tea.KeyPgUp, 0))
	contains(t, visibleMain(m), "\nPage 1 · more\n")
	// One page has no header.
	m = openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: artifacts})
	if text := visible(m); strings.Contains(text, "Page ") {
		t.Fatalf("single page shows a page header: %q", text)
	}
	f.noRecords = true
	for _, tc := range []struct {
		panel panel
		want  string
	}{
		{comments, "No comments yet"},
		{artifacts, "No artifacts yet · skills attach plans and reports here"},
		{decisions, "No decisions yet · a harness records one when it asks you something"},
		{versions, "No versions yet"},
	} {
		m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: tc.panel, artifact: f.artifact})
		text := visibleMain(m)
		contains(t, text, "\n"+tc.want+"\n")
		if strings.Contains(text, "Page ") || strings.Contains(text, "No records on this page") {
			t.Fatalf("empty %v tab: %q", tc.panel, text)
		}
	}
}

// Task 83 correction: a preview is Markdown only when its first non-blank
// line starts like a heading, a list item or a table row: `# `, `- `,
// `* ` or `|`. A diff, a PEM block, a shell script and a starred
// separator stay verbatim.
func TestArtifactPreviewHeuristicIsLiteral(t *testing.T) {
	f := newInteractionFixture(t)
	show := func(title, body string) *Model {
		t.Helper()
		f.artifact.Title, f.artifact.Size = title, int64(len(body))
		f.exportBody, f.exportMeta = body, f.artifact
		return openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: preview, artifact: f.artifact})
	}
	m := show("fix.patch", "--- a/notes.md\n+++ b/notes.md\n@@ -1 +1 @@\n-- old item\n+- new item\n")
	contains(t, visible(m), "-- old item")
	contains(t, visible(m), "+- new item")
	lacks(t, visible(m), "•")
	m = show("cert.pem", "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")
	contains(t, visible(m), "-----BEGIN CERTIFICATE-----")
	m = show("run.sh", "#!/bin/sh\n# comment\necho hi\n")
	contains(t, visible(m), "#!/bin/sh")
	contains(t, visible(m), "# comment")
	m = show("notes", "*** separator ***\n- not a list\n")
	contains(t, visible(m), "*** separator ***")
	contains(t, visible(m), "- not a list")
	for _, tc := range []struct {
		title, body string
		want        bool
	}{
		{"fix.patch", "--- a/x.go\n+++ b/x.go\n", false}, {"cert.pem", "-----BEGIN CERTIFICATE-----\n", false},
		{"run.sh", "#!/bin/sh\n", false}, {"stars", "*** separator ***\n", false}, {"x", "*a*", false},
		{"x", "#tag", false}, {"x", "---", false}, {"x", "-", false},
		{"x", "# Plan", true}, {"x", "- item", true}, {"x", "* item", true}, {"x", "| a |", true}, {"x", "\n  - item", true},
		{"notes.md", "#!/bin/sh\n", true},
	} {
		if got := markdownPreview(tc.title, tc.body); got != tc.want {
			t.Errorf("markdownPreview(%q, %q) = %v", tc.title, tc.body, got)
		}
	}
}
