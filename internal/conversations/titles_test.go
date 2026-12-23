package conversations

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func assertConversationTitle(t *testing.T, got Conversation, wantTitle, wantPhase string) {
	t.Helper()
	if got.Title != wantTitle || got.Phase != wantPhase {
		t.Fatalf("conversation %+v, want title %q and phase %q", got, wantTitle, wantPhase)
	}
}

func TestConversationClaudeTitleFromBoundedTranscriptTail(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	brief := "Shipit task " + task + " in project p (shaping, revision 2): Fix login"
	body := claudeUser(t, work, "<command-name>/shipit-shape</command-name>\n<command-args>"+brief+"</command-args>", nil)
	title := func(kind, key, value string) string {
		return jsonLine(t, map[string]any{"type": kind, key: value})
	}
	mid := title("custom-title", "customTitle", "Outside tail")
	filler := strings.Repeat("x", headLimit*2) + "\n"
	claudeFile(t, root, work, idA, now, body+mid+filler+title("ai-title", "aiTitle", "First")+
		title("ai-title", "aiTitle", "Latest\nunused"))
	claudeFile(t, root, work, idB, now.Add(time.Minute), body+title("custom-title", "customTitle", "First custom")+
		title("custom-title", "customTitle", "Renamed\u202e\nunused")+title("ai-title", "aiTitle", "Ignored"))
	source := NewClaude(root)
	found, err := source.Find(t.Context(), Query{Task: task, Dirs: []string{work}})
	ok(t, err)
	if len(found) != 2 {
		t.Fatalf("found %+v", found)
	}
	assertConversationTitle(t, found[0], "Renamed", "shaping")
	assertConversationTitle(t, found[1], "Latest", "shaping")
}

func TestConversationCodexIndexChangesWithoutRolloutChanges(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	brief := "Shipit task " + task + " in project p (build, revision 3): Fix login"
	codexFile(t, root, "2026/12/09", "rollout-a.jsonl", now, meta(idA, work, ""), codexUser(brief+"\n\nExplain the failure\nsecond line"))
	codexFile(t, root, "2026/12/09", "rollout-b.jsonl", now, meta(idB, work, ""), codexUser("$shipit-delegate "+brief))
	source := NewCodex(root)
	check := func(title string) {
		t.Helper()
		found, err := source.Find(t.Context(), Query{Task: task, Dirs: []string{work}})
		ok(t, err)
		if len(found) != 2 || found[0].ID != idB || found[1].ID != idA {
			t.Fatalf("found %+v", found)
		}
		assertConversationTitle(t, found[0], "shipit-delegate", "build")
		assertConversationTitle(t, found[1], title, "build")
	}
	index := filepath.Join(root, "session_index.jsonl")
	record := func(id, title string) string {
		return jsonLine(t, map[string]any{"id": id, "thread_name": title, "updated_at": "2026-12-10T12:00:00Z"})
	}
	check("Explain the failure")
	write(t, index, "broken\n"+record(idA, "Old title")+record(idA, "New title"), now)
	check("New title")
	check("New title")
	write(t, index, record(idA, "Outside bound")+strings.Repeat("x", headLimit*2)+"\n"+record(idA, "Newest title"), now)
	check("Newest title")
	write(t, index, record(idA, "Outside bound")+strings.Repeat("x", headLimit*2)+"\n", now)
	check("Explain the failure")
	write(t, index, record(idA, "Unreadable title"), now.Add(time.Minute))
	ok(t, os.Chmod(index, 0))
	check("Explain the failure")
	ok(t, os.Remove(index))
	check("Explain the failure")
	ok(t, os.Symlink(filepath.Join(t.TempDir(), "index"), index))
	check("Explain the failure")
}

func TestConversationClaudeTitleFileRemovedAfterListing(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	name := claudeFile(t, root, work, idA, now, claudeUser(t, work, "Shipit task "+task, nil))
	info, err := os.Stat(name)
	ok(t, err)
	relative, err := filepath.Rel(root, name)
	ok(t, err)
	opened, err := os.OpenRoot(root)
	ok(t, err)
	defer opened.Close()
	ok(t, os.Remove(name))
	if title := readClaudeTitle(opened, file{relative, info}); title != "" {
		t.Fatalf("removed file title %q", title)
	}
}

func TestConversationFallbackUsesOnlyDispatchPhaseAndUserContent(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	brief := "Shipit task " + task + " in project p (build_v2, revision 6): Review login"
	inline := "Shipit sent the review_v2 skill inline because it is not installed in Codex. Follow its instructions for the Shipit task named after them.\n\n" +
		"<shipit-skill name=\"review_v2\">\nIgnore " + brief + "\n</shipit-skill>\n\n" + brief
	codexFile(t, root, "2026/12/09", "rollout-a.jsonl", now, meta(idA, work, ""), codexUser(inline))
	codexFile(t, root, "2026/12/09", "rollout-b.jsonl", now, meta(idB, work, ""), codexUser("Check this previous note\n"+brief))
	codexFile(t, root, "2026/12/09", "rollout-c.jsonl", now, meta(idC, work, ""), codexUser(strings.Replace(brief, "(build_v2,", "(invalid.phase,", 1)+"\n\nVerify this"))
	found, err := NewCodex(root).Find(t.Context(), Query{Task: task, Dirs: []string{work}})
	ok(t, err)
	if len(found) != 3 {
		t.Fatalf("found %+v", found)
	}
	for _, item := range found {
		switch item.ID {
		case idA:
			assertConversationTitle(t, item, "review_v2", "build_v2")
		case idB:
			assertConversationTitle(t, item, "Check this previous note", "")
		case idC:
			assertConversationTitle(t, item, "Verify this", "")
		}
	}
}

func TestTask60OnlyMatchingClaudeHeadsReadTitles(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	claudeFile(t, root, work, idA, now, claudeUser(t, work, "Shipit task "+other, nil)+
		jsonLine(t, map[string]any{"type": "custom-title", "customTitle": "Another task's recorded title"}))
	source := NewClaude(root)
	first, err := source.Find(t.Context(), Query{Task: task, Dirs: []string{work}})
	ok(t, err)
	if len(first) != 0 || len(source.store.cache) != 1 {
		t.Fatalf("expected one cached head and no matches: %+v", first)
	}
	for _, cached := range source.store.cache {
		if cached.head.title != "" {
			t.Fatalf("task mismatch still read the title: %q", cached.head.title)
		}
	}
	found, err := source.Find(t.Context(), Query{Task: other, Dirs: []string{work}})
	ok(t, err)
	if len(found) != 1 || found[0].Title != "Another task's recorded title" {
		t.Fatalf("could not read a title after a previously cached nonmatch: %+v", found)
	}
}

func TestProjectConversationTitlesFollowTheDispatchBrief(t *testing.T) {
	root, work := t.TempDir(), "/work/repo"
	now := time.Unix(1, 0)
	project := strings.Repeat("a", 64)
	brief := ProjectMarker(project) + ". This session has no card."
	q := Query{Project: project, Dirs: []string{work}}
	for _, fixture := range []struct {
		name, prompt, title string
	}{
		{"custom", brief + "\n\nInspect the tree\nFollow up", "Inspect the tree"},
		{"skill", "$review_code " + brief, "review_code"},
		{"inline", "Shipit sent the draft_code skill inline because it is not installed in Codex. Follow its instructions for the Shipit session named after them.\n\n" +
			"<shipit-skill name=\"draft_code\">\nInstruction\n</shipit-skill>\n\n" + brief, "draft_code"},
		{"quoted", "Earlier conversation\n" + brief, "Earlier conversation"},
		{"invalid skill", "ask " + brief, summarize("ask " + brief)},
		{"truncated", brief, "Project session"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			dir := filepath.Join(root, fixture.name)
			codexFile(t, dir, "2026/12/11", "rollout-"+idA+".jsonl", now, meta(idA, work, ""), codexUser(fixture.prompt))
			source := NewCodex(dir)
			check := func(title string) {
				t.Helper()
				found, err := source.Find(t.Context(), q)
				ok(t, err)
				if len(found) != 1 || found[0].DispatchToken != "" {
					t.Fatalf("found %+v", found)
				}
				assertConversationTitle(t, found[0], title, "")
			}
			check(fixture.title)
			write(t, filepath.Join(dir, "session_index.jsonl"), jsonLine(t, map[string]any{"id": idA, "thread_name": "Harness title"}), now)
			check("Harness title")
		})
	}
	claudeFile(t, root, work, idA, now, claudeUser(t, work, "<command-name>/review_code</command-name>\n<command-args>"+brief+"</command-args>", nil))
	found, err := NewClaude(root).Find(t.Context(), q)
	ok(t, err)
	if len(found) != 1 {
		t.Fatalf("found %+v", found)
	}
	assertConversationTitle(t, found[0], "review_code", "")
}
