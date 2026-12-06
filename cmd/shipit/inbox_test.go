package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestInboxCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo := filepath.Join(f.root, "repo")
	gitFixture(t, f.root, "init", "-q", repo)
	stop := f.startDaemon(t, "daemon")
	project := successJSON[tracking.Project](t, f, "project", "create", "--repo", repo, "--name", "Inbox")
	owner := string(project.ID)
	other := strings.Repeat("b", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", other, "--name", "Other")
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Decision subject")
	foreign := successJSON[tracking.Task](t, f, "task", "create", "--project-id", other, "--title", "Foreign task")
	evidence := filepath.Join(f.root, "reviewed.txt")
	if err := os.WriteFile(evidence, []byte("reviewed evidence\n"), 0600); err != nil {
		t.Fatal(err)
	}
	taskArgs := []string{"--project-id", owner, "--task-id", string(task.ID)}
	artifact := successJSON[tracking.ArtifactVersion](t, f, append([]string{"task", "artifact", "create", "--input", evidence, "--title", "Reviewed snapshot"}, taskArgs...)...)
	head := successJSON[tracking.ArtifactVersion](t, f, append([]string{"task", "artifact", "append", "--artifact-id", string(artifact.ID), "--input", evidence, "--title", "Current snapshot"}, taskArgs...)...)
	if head.Version != 2 {
		t.Fatalf("artifact head = %+v", head)
	}
	// Local inbox commands work even with an offline Todoist configuration.
	if err := os.Mkdir(f.config, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.config, "config.json"), []byte(`{"version":1,"backend":"todoist"}`), 0600); err != nil {
		t.Fatal(err)
	}
	args := func(action string, options ...string) []string {
		return append([]string{"inbox", action, "--project-id", owner}, options...)
	}
	invalid := func(code int, name string, command ...string) {
		t.Helper()
		jsonError(t, f.call(t, append([]string{"--json"}, command...)...), code, name)
	}
	unsafe := "Review\n\x1b[2J\u009b\u202e"
	pin := string(artifact.ID) + ":1"
	entry := successJSON[tracking.InboxEntry](t, f, "inbox", "create", "--repo", repo,
		"--kind", "decision", "--message", unsafe, "--task-id", string(task.ID), "--source", "harness",
		"--author", unsafe, "--reference", unsafe, "--action-hint", unsafe, "--artifact", pin, "--artifact", string(artifact.ID)+":2")
	wantRefs := []tracking.InboxArtifactRef{{ID: artifact.ID, Version: 1}, {ID: artifact.ID, Version: 2}}
	if !entry.ID.Valid() || entry.ProjectID != project.ID || entry.Revision != 1 || entry.TaskID != task.ID ||
		entry.Read != nil || entry.Resolution != nil || entry.Kind != tracking.InboxDecision ||
		entry.Message != unsafe || entry.ActionHint != unsafe || !reflect.DeepEqual(entry.Artifacts, wantRefs) ||
		entry.Provenance != (tracking.Provenance{Source: tracking.SourceHarness, Author: unsafe, Reference: unsafe}) {
		t.Fatalf("created entry = %+v", entry)
	}
	entryOptions := []string{"--entry-id", string(entry.ID)}
	get := args("get", entryOptions...)
	if got := successJSON[tracking.InboxEntry](t, f, get...); !reflect.DeepEqual(got, entry) {
		t.Fatalf("get changed entry = %+v", got)
	}
	cmd := f.command(t, "--json", "inbox", "get", "--entry-id", string(entry.ID))
	cmd.Dir = repo
	if got := runCommand(t, cmd); got.code != 0 || !strings.Contains(got.out, string(entry.ID)) {
		t.Fatalf("current worktree inbox = %#v", got)
	}
	for _, cmd := range [][]string{get, append([]string{"--json"}, get...)} {
		got := f.call(t, cmd...)
		assertSafeText(t, got.out)
		if got.code != 0 || !strings.Contains(got.out, string(artifact.ID)) {
			t.Fatalf("output = %#v", got)
		}
	}
	human := f.call(t, get...)
	if !strings.Contains(human.out, "Unread") || !strings.Contains(human.out, "Unresolved") || !strings.Contains(human.out, "version 1") {
		t.Fatalf("human pending entry = %#v", human)
	}
	invalid(5, "not_found", "inbox", "get", "--project-id", other, "--entry-id", string(entry.ID))
	invalid(5, "not_found", args("create", "--kind", "findings", "--message", "Foreign", "--task-id", string(foreign.ID))...)
	invalid(5, "not_found", args("create", "--kind", "findings", "--message", "Uncommitted", "--task-id", string(task.ID), "--artifact", string(artifact.ID)+":3")...)

	notice := successJSON[tracking.InboxEntry](t, f, args("create", "--kind", "notification", "--message", "Project notice")...)
	pageArgs := args("list", "--limit", "1", "--unread", "--unresolved")
	page := successJSON[tracking.Page[tracking.InboxEntry]](t, f, pageArgs...)
	if len(page.Items) != 1 || page.NextCursor == "" {
		t.Fatalf("initial inbox page = %+v", page)
	}
	second := successJSON[tracking.Page[tracking.InboxEntry]](t, f, args("list", "--limit", "2", "--unread", "--unresolved", "--cursor", page.NextCursor)...)
	if len(second.Items) != 1 || second.NextCursor != "" || page.Items[0].ID >= second.Items[0].ID {
		t.Fatalf("second inbox page = %+v", second)
	}
	pageHuman := f.call(t, pageArgs...)
	if pageHuman.code != 0 || !strings.Contains(pageHuman.out, "Next cursor:") {
		t.Fatalf("human inbox page = %#v", pageHuman)
	}
	invalid(4, "invalid_input", args("list", "--unread", "--cursor", page.NextCursor)...)
	invalid(4, "invalid_input", "inbox", "list", "--project-id", other, "--unread", "--unresolved", "--cursor", page.NextCursor)

	change := func(action string, rev, actor string, options ...string) []string {
		return args(action, append([]string{"--entry-id", string(entry.ID), "--revision", rev, "--actor", actor}, options...)...)
	}
	resolve := func(rev string) []string {
		return change("resolve", rev, unsafe, "--disposition", "dismissed", "--note", unsafe)
	}
	resolved := successJSON[tracking.InboxEntry](t, f, resolve("1")...)
	if resolved.Revision != 2 || resolved.Read != nil || resolved.Resolution == nil ||
		resolved.Resolution.Revision != 2 || resolved.Resolution.Disposition != tracking.InboxDismissed ||
		resolved.Resolution.Actor != unsafe || resolved.Resolution.Note != unsafe {
		t.Fatalf("independent resolution = %+v", resolved)
	}
	unread := successJSON[tracking.Page[tracking.InboxEntry]](t, f, args("list", "--unread")...)
	unresolved := successJSON[tracking.Page[tracking.InboxEntry]](t, f, args("list", "--unresolved")...)
	if len(unread.Items) != 2 || len(unresolved.Items) != 1 || unresolved.Items[0].ID != notice.ID {
		t.Fatalf("independent filters = %+v / %+v", unread, unresolved)
	}
	invalid(6, "conflict", resolve("1")...)
	if replay := successJSON[tracking.InboxEntry](t, f, resolve("2")...); !reflect.DeepEqual(replay, resolved) {
		t.Fatalf("resolve replay = %+v", replay)
	}
	invalid(6, "conflict", change("resolve", "2", unsafe, "--disposition", "acknowledged")...)
	raceCLI(t, f, change("read", "2", "First"), change("read", "2", "Second"), 6)
	read := successJSON[tracking.InboxEntry](t, f, get...)
	if read.Revision != 3 || read.Read == nil || read.Read.Revision != 3 ||
		(read.Read.Actor != "First" && read.Read.Actor != "Second") ||
		!reflect.DeepEqual(read.Resolution, resolved.Resolution) || !reflect.DeepEqual(read.InboxDraft, entry.InboxDraft) {
		t.Fatalf("independent read = %+v", read)
	}
	invalid(6, "conflict", change("read", "2", "Replay")...)
	if replay := successJSON[tracking.InboxEntry](t, f, change("read", "3", "Replay")...); !reflect.DeepEqual(replay, read) {
		t.Fatalf("read replay rewrote first actor = %+v", replay)
	}
	human = f.call(t, get...)
	assertSafeText(t, human.out)
	if human.code != 0 || !strings.Contains(human.out, read.Read.Actor) || !strings.Contains(human.out, "dismissed") {
		t.Fatalf("human action receipts = %#v", human)
	}
	if got := f.call(t, "inbox", "list", "--project-id", other); got.code != 0 || !strings.Contains(got.out, "No records") {
		t.Fatalf("human empty page = %#v", got)
	}

	peer, listener := f.withPeer(t, "lost-inbox")
	lost := servePeer(t, listener, func(_ *net.UnixConn, req requestFrame) error {
		if req.Method != "inbox.read" || req.Params["actor"] != "Peer" || req.Params["revision"] != float64(1) {
			return fmt.Errorf("unexpected read request %s", req.Method)
		}
		_, err := forwardFrame(f.run, req)
		return err
	})
	jsonError(t, peer.call(t, append([]string{"--json"}, args("read", "--entry-id", string(notice.ID), "--revision", "1", "--actor", "Peer")...)...), 7, "uncertain_write")
	lost()
	committed := successJSON[tracking.InboxEntry](t, f, args("get", "--entry-id", string(notice.ID))...)
	if committed.Read == nil || committed.Read.Actor != "Peer" || committed.Revision != 2 || committed.Resolution != nil {
		t.Fatalf("lost reply reconciliation = %+v", committed)
	}

	stop(syscall.SIGTERM)
	stop = f.startDaemon(t, "daemon")
	if got := successJSON[tracking.InboxEntry](t, f, get...); !reflect.DeepEqual(got, read) {
		t.Fatalf("reopened inbox = %+v", got)
	}
	if got := successJSON[tracking.InboxEntry](t, f, args("get", "--entry-id", string(notice.ID))...); !reflect.DeepEqual(got, committed) {
		t.Fatalf("reopened lost read = %+v", got)
	}
	if err := os.Remove(filepath.Join(f.config, "config.json")); err != nil {
		t.Fatal(err)
	}
	if got := successJSON[tracking.Task](t, f, append([]string{"task", "get"}, taskArgs...)...); !reflect.DeepEqual(got, task) {
		t.Fatalf("inbox changed task authority: %+v", got)
	}
	history := successJSON[tracking.Page[tracking.HumanDecision]](t, f, append([]string{"task", "decision", "list"}, taskArgs...)...)
	if len(history.Items) != 0 {
		t.Fatalf("inbox created a workflow decision: %+v", history)
	}
	stop(syscall.SIGTERM)
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	events, err := db.Events(0, 100)
	if err != nil {
		t.Fatal(err)
	}
	byEntry := make(map[tracking.InboxID][]string)
	for _, event := range events {
		if event.Namespace != "inbox" {
			continue
		}
		var inbox tracking.InboxEvent
		if err := json.Unmarshal(event.Data, &inbox); err != nil {
			t.Fatal(err)
		}
		if inbox.ProjectID != project.ID || inbox.Revision != uint64(len(byEntry[inbox.EntryID])+1) {
			t.Fatalf("inbox event = %+v", inbox)
		}
		byEntry[inbox.EntryID] = append(byEntry[inbox.EntryID], inbox.Kind)
	}
	if !reflect.DeepEqual(byEntry, map[tracking.InboxID][]string{
		entry.ID: {"inbox.created", "inbox.resolved", "inbox.read"}, notice.ID: {"inbox.created", "inbox.read"},
	}) {
		t.Fatalf("inbox history after CAS, no-ops and reopen = %#v", byEntry)
	}
	t.Log("Real CLI and bbolt retained pinned evidence, independent receipts and one event per committed action")
}

func TestInboxCLIArgumentsWithoutDaemon(t *testing.T) {
	f := newCLIFixture(t)
	owner, entry := strings.Repeat("a", 64), strings.Repeat("b", 32)
	for _, args := range [][]string{
		{"--help"}, {"inbox"}, {"inbox", "help"}, {"inbox", "create", "--help"}, {"inbox", "get", "--help"},
		{"inbox", "list", "--help"}, {"inbox", "read", "--help"}, {"inbox", "resolve", "--help"},
	} {
		got := f.call(t, args...)
		if got.code != 0 || got.errOut != "" || !strings.Contains(got.out, "inbox") {
			t.Errorf("help %v = %#v", args, got)
		}
	}
	for _, args := range [][]string{
		{"unknown"}, {"create"}, {"create", "--kind", "decision"}, {"create", "--message", "Message"},
		{"create", "--kind", "decision", "--message", "Message", "--artifact", "missing-version"},
		{"create", "--kind", "decision", "--message", "Message", "--artifact", entry + ":0"},
		{"create", "--kind", "decision", "--message", "Message", "--task-id="},
		{"get"}, {"get", "--entry-id", entry, "--repo", "."}, {"get", "--entry-id", entry, "stray"},
		{"get", "--entry-id", entry, "--entry-id", entry}, {"list", "--unread", "--unread"},
		{"read", "--entry-id", entry, "--actor", "Reader"}, {"read", "--entry-id", entry, "--revision", "1"},
		{"read", "--entry-id", entry, "--revision", "0", "--actor", "Reader"},
		{"read", "--entry-id", entry, "--revision", "no", "--actor", "Reader"},
		{"resolve", "--entry-id", entry, "--revision", "1", "--actor", "Resolver"},
	} {
		prefix := []string{"--json", "inbox", args[0], "--project-id", owner}
		jsonError(t, f.call(t, append(prefix, args[1:]...)...), 2, "invalid_arguments")
	}
	for _, args := range [][]string{
		{"list", "--limit", "101"},
		{"list", "--cursor", "wrong"},
		{"get", "--entry-id", "bad"},
		{"create", "--kind", "decision", "--message", strings.Repeat("x", 8193)},
		{"read", "--entry-id", entry, "--revision", "1", "--actor", " "},
		{"resolve", "--entry-id", entry, "--revision", "1", "--actor", "Resolver", "--disposition", "approved"},
	} {
		prefix := []string{"--json", "inbox", args[0], "--project-id", owner}
		jsonError(t, f.call(t, append(prefix, args[1:]...)...), 4, "invalid_input")
	}
	jsonError(t, f.call(t, "--json", "inbox", "get", "--entry-id", entry, "--project-id", owner), 3, "unavailable")
	jsonError(t, f.call(t, "--json", "inbox", "list", "--repo", f.root), 1, "project_discovery")
	overfull := []string{"--json", "inbox", "create", "--project-id", owner, "--kind", "notification", "--message", "Message", "--task-id", entry}
	for range tracking.MaxInboxArtifactRefs + 1 {
		overfull = append(overfull, "--artifact", entry+":1")
	}
	jsonError(t, f.call(t, overfull...), 2, "invalid_arguments")
	if err := os.Mkdir(f.config, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.config, "config.json"), []byte("not JSON"), 0600); err != nil {
		t.Fatal(err)
	}
	jsonError(t, f.call(t, "--json", "inbox", "list", "--project-id", owner), 1, "configuration_error")
}

func TestInboxCLIRejectsImpossibleFilteredContinuation(t *testing.T) {
	f := newCLIFixture(t)
	owner := strings.Repeat("a", 64)
	peer, listener := f.withPeer(t, "filtered")
	await := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
		if req.Method != "inbox.list" || req.Params["project_id"] != owner ||
			req.Params["unread"] != true || req.Params["unresolved"] != false ||
			req.Params["cursor"] != "" || req.Params["limit"] != float64(2) {
			return fmt.Errorf("unexpected list request: %+v", req)
		}
		next := fmt.Sprintf("inbox.entries.%s.true.false:%032x", owner, 0)
		return replyFrame(conn, fmt.Appendf(nil, "{\"version\":1,\"result\":{\"items\":[],\"next_cursor\":%q}}\n", next))
	})
	got := peer.call(t, "--json", "inbox", "list", "--project-id", owner, "--unread", "--limit", "2")
	await()
	jsonError(t, got, 1, "protocol_error")
}

func TestInboxCLITransportOutcomes(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("a", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Inbox")
	entry := successJSON[tracking.InboxEntry](t, f, "inbox", "create", "--project-id", owner,
		"--kind", "notification", "--message", "Review")
	scope := []string{"--project-id", owner, "--entry-id", string(entry.ID)}
	read := append([]string{"inbox", "read", "--revision", "1", "--actor", "Reader"}, scope...)
	get := append([]string{"inbox", "get"}, scope...)

	cmd := f.command(t, append([]string{"--json"}, read...)...)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = closedReaderPipe(t), &stderr
	jsonError(t, cliResult{code: startPipeCommand(t, cmd)(), errOut: stderr.String()}, 1, "output_error")
	afterRead := successJSON[tracking.InboxEntry](t, f, get...)
	if afterRead.Read == nil || afterRead.Read.Actor != "Reader" || afterRead.Revision != 2 {
		t.Fatalf("output failure lost committed read: %+v", afterRead)
	}

	for _, tc := range []struct {
		name, method, code string
		args               []string
		exit               int
	}{
		{"mutates", "inbox.resolve", "uncertain_write", append([]string{"inbox", "resolve", "--revision", "2", "--actor", "Resolver",
			"--disposition", "acknowledged"}, scope...), 7},
		{"read-only", "inbox.get", "canceled", get, 130},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, listener := f.withPeer(t, tc.name)
			dispatched := make(chan struct{})
			await := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
				if req.Method != tc.method {
					return fmt.Errorf("unexpected method %s", req.Method)
				}
				if _, err := forwardFrame(f.run, req); err != nil {
					return err
				}
				close(dispatched)
				var byteReceived [1]byte
				if n, err := conn.Read(byteReceived[:]); n != 0 || !errors.Is(err, io.EOF) {
					return fmt.Errorf("client did not close on cancellation: %d bytes, %w", n, err)
				}
				return nil
			})
			var stdout, stderr bytes.Buffer
			cmd := proxy.command(t, append([]string{"--json"}, tc.args...)...)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			wait := startPipeCommand(t, cmd)
			select {
			case <-dispatched:
			case <-time.After(5 * time.Second):
				t.Fatal("inbox command did not dispatch")
			}
			if err := cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			jsonError(t, cliResult{code: wait(), out: stdout.String(), errOut: stderr.String()}, tc.exit, tc.code)
			await()
		})
	}
	if got := successJSON[tracking.InboxEntry](t, f, get...); got.Resolution == nil ||
		got.Resolution.Actor != "Resolver" || got.Resolution.Disposition != tracking.InboxAcknowledged ||
		!reflect.DeepEqual(got.Read, afterRead.Read) || got.Revision != 3 {
		t.Fatalf("canceled resolve lost committed result: %+v", got)
	}
}
