package main

import (
	"fmt"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

// The link tool has one rule in both scopes: it adds a missing link or
// repeats the one the card has, and never replaces another. Changing a
// link stays the user's action.
func TestMCPLinkKeepsThePullRequestACardHasCLI(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("d", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Project")
	card := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Card", "--label", "keep")
	proxy, record := f.recorded(t, "recording", nil)
	server := startMCP(t, proxy.command(t, mcpArgs("session", owner, card.ID, "fixture")...))
	const first, second = "https://github.com/example/widgets/pull/1", "https://github.com/example/widgets/pull/2"

	linked := mcpOK[tracking.Task](server, "task_link_pr", map[string]any{"revision": card.Revision, "pr_url": first})
	if linked.PRURL != first || !slices.Equal(record.take(), []string{"task.get", "task.update"}) {
		t.Fatalf("first link = %+v", linked)
	}
	// The same link again is no change of mind.
	again := mcpOK[tracking.Task](server, "task_link_pr", map[string]any{"revision": linked.Revision, "pr_url": first})
	if again.PRURL != first || !slices.Equal(record.take(), []string{"task.get", "task.update"}) {
		t.Fatalf("the same link again = %+v", again)
	}
	// Another link is refused by the server itself, with the reason and
	// what to do, and the daemon is asked for nothing but the card.
	refusal := server.refused("pull_request_already_linked", "task_link_pr", map[string]any{"revision": again.Revision, "pr_url": second})
	if requests := record.take(); !slices.Equal(requests, []string{"task.get"}) || !strings.Contains(refusal.Message, "already links another pull request") ||
		!strings.Contains(refusal.Next, "the user") || !strings.Contains(refusal.Next, "inbox_create") || refusal.Task != nil {
		t.Fatalf("another link: %+v after the daemon requests %q", refusal, requests)
	}
	// A stale revision is still told as the conflict it is.
	if stale := server.refused("conflict", "task_link_pr", map[string]any{"revision": card.Revision, "pr_url": second}); stale.Revision != again.Revision {
		t.Fatalf("stale link = %+v", stale)
	}
	if got := server.end(); got.code != 0 || got.errOut != "" {
		t.Fatalf("end of input = %+v", got)
	}
	kept := successJSON[tracking.Task](t, f, "task", "get", "--project-id", owner, "--task-id", string(card.ID))
	if kept.PRURL != first || kept.Revision != again.Revision || kept.Title != "Card" || !slices.Equal(kept.Labels, []string{"keep"}) {
		t.Fatalf("card after the refused link = %+v", kept)
	}
	// The user changes it with the command, as before.
	changed := successJSON[tracking.Task](t, f, "task", "update", "--project-id", owner, "--task-id", string(card.ID), "--revision", fmt.Sprint(kept.Revision), "--pr-url", second)
	if changed.PRURL != second {
		t.Fatalf("the user's own change = %+v", changed)
	}
}
