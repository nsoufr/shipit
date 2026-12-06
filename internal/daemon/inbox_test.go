package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const inboxTestTime = "2026-02-03T00:00:00.123456789Z"

func inboxTestID(digit string) tracking.InboxID {
	return tracking.InboxID(strings.Repeat(digit, 32))
}

func inboxTestRecord(id tracking.InboxID) map[string]any {
	return map[string]any{
		"id": id, "project_id": projectOne, "kind": "notification", "message": "Fixture",
		"provenance": map[string]any{"source": "unknown"}, "revision": 1,
		"created_at": inboxTestTime, "updated_at": inboxTestTime,
	}
}

func TestInboxWireRequestsRejectMalformedMetadata(t *testing.T) {
	cfg := layout(t)
	cancel, stoppedResult := start(t, cfg)
	defer func() { cancel(); stopped(t, stoppedResult) }()
	c := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := c.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "Inbox"})
	check(t, err)
	create := `,"kind":"notification","message":"Fixture"`
	for _, tc := range []struct{ name, method, fields, code string }{
		{"unknown draft member", "create", create + `,"extra":true`, "invalid_request"},
		{"duplicate message", "create", create + `,"message":"alternate"`, "invalid_request"},
		{"case variant message", "create", create + `,"Message":"alternate"`, "invalid_request"},
		{"null provenance author", "create", create + `,"provenance":{"source":"unknown","author":null}`, "invalid_request"},
		{"duplicate source", "create", create + `,"provenance":{"source":"unknown","source":"human"}`, "invalid_request"},
		{"null artifact", "create", create + `,"artifacts":[null]`, "invalid_request"},
		{"null artifact version", "create", create + `,"artifacts":[{"id":"irrelevant","version":null}]`, "invalid_request"},
		{"unknown artifact member", "create", create + `,"artifacts":[{"id":"irrelevant","version":1,"future":true}]`, "invalid_request"},
		{"null task ID", "create", create + `,"task_id":null`, "invalid_request"},
		{"invalid Unicode escape", "create", create + `,"action_hint":"\uD800"`, "invalid_request"},
		{"invalid UTF-8", "create", create + `,"action_hint":"` + "\xff" + `"`, "invalid_request"},
		{"oversized confirmed inbox frame", "create", create + `,"action_hint":"` + strings.Repeat("a", maxTrackingRequest) + `"`, "request_too_large"},
		{"invalid kind", "create", `,"kind":"notify","message":"Fixture"`, "invalid_input"},
		{"numeric ID", "get", `,"entry_id":0`, "invalid_request"},
		{"string filter", "list", `,"unread":"true"`, "invalid_request"},
		{"null cursor", "list", `,"cursor":null`, "invalid_request"},
		{"out-of-range limit", "list", `,"limit":101`, "invalid_input"},
		{"negative revision", "read", `,"revision":-1`, "invalid_request"},
		{"null note", "resolve", `,"note":null`, "invalid_request"},
		{"invalid disposition", "resolve", `,"disposition":"approved"`, "invalid_input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := fmt.Sprintf("{\"version\":1,\"method\":\"inbox.%s\",\"params\":{\"project_id\":%q%s}}\n", tc.method, projectOne, tc.fields)
			want := fmt.Sprintf("{\"version\":1,\"error\":%q}\n", tc.code)
			if reply := rawTracking(t, cfg, wire); string(reply) != want {
				t.Fatalf("reply = %.500s, want %s", reply, want)
			}
		})
	}
	for _, payload := range []string{"", `,"params":null`, `,"params":[]`} {
		wire := `{"version":1,"method":"inbox.create"` + payload + "}\n"
		if reply := rawTracking(t, cfg, wire); string(reply) != `{"version":1,"error":"invalid_request"}`+"\n" {
			t.Fatalf("malformed envelope %q got %q", wire, reply)
		}
	}
	page, err := c.ListInboxEntries(t.Context(), projectOne, tracking.InboxFilter{}, tracking.PageRequest{})
	check(t, err)
	if page.Items == nil || len(page.Items) != 0 || page.NextCursor != "" {
		t.Fatalf("malformed requests changed inbox: %+v", page)
	}
}

func TestInboxClientRejectsMalformedHistory(t *testing.T) {
	id := inboxTestID("1")
	base := inboxTestRecord(id)
	draft := tracking.InboxDraft{Kind: tracking.InboxNotification, Message: "Fixture"}
	for _, tc := range []struct {
		name, omit string
		change     map[string]any
	}{
		{name: "wrong entry", change: map[string]any{"id": inboxTestID("2")}},
		{name: "wrong project", change: map[string]any{"project_id": projectTwo}},
		{name: "foreign schema", change: map[string]any{"authority": true}},
		{name: "case variant key", change: map[string]any{"Message": "Fixture"}},
		{name: "missing provenance", omit: "provenance"},
		{name: "missing provenance source", change: map[string]any{"provenance": map[string]any{}}},
		{name: "null provenance author", change: map[string]any{"provenance": map[string]any{"source": "unknown", "author": nil}}},
		{name: "null optional field", change: map[string]any{"read": nil}},
		{name: "null optional array", change: map[string]any{"artifacts": nil}},
		{name: "invalid subject", change: map[string]any{"task_id": "bad"}},
		{name: "unpinned artifact", change: map[string]any{"artifacts": []any{map[string]any{"id": inboxTestID("3")}}}},
		{name: "unknown kind", change: map[string]any{"kind": "bogus"}},
		{name: "missing updated_at", omit: "updated_at"},
		{name: "lossy created time", change: map[string]any{"created_at": "2026-02-03T00:00:00.1234567891Z"}},
		{name: "lossy updated time", change: map[string]any{"updated_at": "2026-02-03T00:00:00.1234567891Z"}},
		{name: "lossy read time", change: map[string]any{"read": map[string]any{"actor": "Actor", "revision": 2, "at": "2026-02-03T00:00:00.1234567891Z"}, "revision": 2}},
		{name: "lossy comma fractional time", change: map[string]any{"created_at": "2026-02-03T00:00:00,1234567891Z"}},
		{name: "lossy resolution time", change: map[string]any{"resolution": map[string]any{"actor": "Actor", "disposition": "dismissed", "revision": 2, "at": "2026-02-03T00:00:00.1234567891Z"}, "revision": 2}},
		{name: "non UTC", change: map[string]any{"created_at": "2026-02-03T01:00:00.123456789+01:00"}},
		{name: "read chronology", change: map[string]any{"read": map[string]any{"actor": "Actor", "revision": 2, "at": "2026-02-02T00:00:00Z"}, "revision": 2}},
		{name: "duplicate action revision", change: map[string]any{"read": map[string]any{"actor": "Reader", "revision": 2, "at": inboxTestTime}, "resolution": map[string]any{"actor": "Resolver", "disposition": "acknowledged", "revision": 2, "at": inboxTestTime}, "revision": 3}},
		{name: "resolution without disposition", change: map[string]any{"resolution": map[string]any{"actor": "Actor", "revision": 2, "at": inboxTestTime}, "revision": 2}},
		{name: "null resolution note", change: map[string]any{"resolution": map[string]any{"actor": "Actor", "disposition": "dismissed", "note": nil, "revision": 2, "at": inboxTestTime}, "revision": 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := maps.Clone(base)
			delete(record, tc.omit)
			maps.Copy(record, tc.change)
			c, once := evidenceResultPeer(t, "inbox.get", record)
			got, err := c.GetInboxEntry(t.Context(), projectOne, id)
			wantError(t, err, ErrProtocol)
			if !reflect.DeepEqual(got, tracking.InboxEntry{}) || errors.Is(err, ErrUncertainWrite) {
				t.Fatalf("invalid get returned %+v, %v", got, err)
			}
			once()
		})
	}
	good, err := json.Marshal(base)
	check(t, err)
	for _, tc := range []struct{ name, wire string }{
		{"duplicate nested", strings.Replace(string(good), `"source":"unknown"`, `"source":"unknown","source":"human"`, 1)},
		{"duplicate escaped name", strings.Replace(string(good), `"message":"Fixture"`, `"message":"Fixture","\u006dessage":"Other"`, 1)},
		{"contradictory envelope", string(good) + `,"error":"conflict"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, once := trackingReplyPeer(t, "inbox.get", []byte(`{"version":1,"result":`+tc.wire+"}\n"))
			_, err := c.GetInboxEntry(t.Context(), projectOne, id)
			wantError(t, err, ErrProtocol)
			once()
		})
	}
	base["created_at"] = "2026-02-03T00:00:00.123456789000Z"
	c, once := evidenceResultPeer(t, "inbox.create", base)
	got, err := c.CreateInboxEntry(t.Context(), projectOne, draft)
	check(t, err)
	once()
	if got.ID != id || got.CreatedAt.Nanosecond() != 123456789 || got.Provenance.Source != tracking.SourceUnknown {
		t.Fatalf("lossless or normalized fixture = %+v", got)
	}
}

func TestInboxClientRequiresRequestedMutationOutcome(t *testing.T) {
	id := inboxTestID("1")
	task := tracking.TaskID(inboxTestID("3"))
	ref := tracking.InboxArtifactRef{ID: tracking.ArtifactID(inboxTestID("4")), Version: 2}
	draft := tracking.InboxDraft{Kind: tracking.InboxNotification, Message: "Fixture", TaskID: task,
		Provenance: tracking.Provenance{Source: tracking.SourceHuman, Author: "Author", Reference: "ref"},
		ActionHint: "Hint", Artifacts: []tracking.InboxArtifactRef{ref}}
	base := inboxTestRecord(id)
	base["task_id"], base["action_hint"], base["provenance"] = task, draft.ActionHint, draft.Provenance
	base["artifacts"] = draft.Artifacts
	for _, tc := range []struct {
		key   string
		value any
	}{
		{"message", "different"}, {"kind", "decision"}, {"task_id", inboxTestID("5")}, {"action_hint", "Else"},
		{"provenance", map[string]any{"source": "external"}},
		{"artifacts", []tracking.InboxArtifactRef{{ID: ref.ID, Version: 3}}},
		{"project_id", projectTwo},
		{"revision", 2},
	} {
		t.Run("create/"+tc.key, func(t *testing.T) {
			result := maps.Clone(base)
			result[tc.key] = tc.value
			c, once := evidenceResultPeer(t, "inbox.create", result)
			got, err := c.CreateInboxEntry(t.Context(), projectOne, draft)
			wantError(t, err, ErrProtocol)
			wantError(t, err, ErrUncertainWrite)
			once()
			if !reflect.DeepEqual(got, tracking.InboxEntry{}) {
				t.Fatalf("mismatched create returned %+v", got)
			}
		})
	}
	resolution := tracking.InboxResolutionInput{Actor: "Resolver", Disposition: tracking.InboxDismissed, Note: "later"}
	resolve := func(actual string, note string, rev int) map[string]any {
		return map[string]any{"actor": actual, "note": note, "disposition": "dismissed", "revision": rev, "at": inboxTestTime}
	}
	read := func(actor string, rev int) map[string]any {
		return map[string]any{"actor": actor, "revision": rev, "at": inboxTestTime}
	}
	for _, tc := range []struct {
		name, method     string
		expected         uint64
		actual           int
		reader, resolver any
		want             string
	}{
		{"read first", "read", 1, 2, read("Reader", 2), nil, "Reader"},
		{"read replay different actor", "read", 2, 2, read("First", 2), nil, "First"},
		{"read replay after resolution", "read", 3, 3, read("First", 2), resolve("Resolver", "later", 3), "First"},
		{"read forged new actor", "read", 1, 2, read("First", 2), nil, ""},
		{"read forged advancement", "read", 2, 3, read("Reader", 2), resolve("Resolver", "later", 3), ""},
		{"read missing action", "read", 1, 2, nil, resolve("Resolver", "later", 2), ""},
		{"read impossible jump", "read", 1, 3, read("Reader", 3), resolve("Resolver", "later", 2), ""},
		{"read regressed revision", "read", 3, 2, read("Reader", 2), nil, ""},
		{"resolve first", "resolve", 1, 2, nil, resolve("Resolver", "later", 2), "Resolver"},
		{"resolve replay after read", "resolve", 3, 3, read("Reader", 3), resolve("Resolver", "later", 2), "Resolver"},
		{"resolve needs same actor", "resolve", 2, 2, nil, resolve("Impostor", "later", 2), ""},
		{"resolve needs same note", "resolve", 1, 2, nil, resolve("Resolver", "other", 2), ""},
		{"resolve forged advancement", "resolve", 2, 3, read("Reader", 3), resolve("Resolver", "later", 2), ""},
		{"resolve missing receipt", "resolve", 1, 2, read("Reader", 2), nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := maps.Clone(base)
			result["revision"] = tc.actual
			if tc.reader != nil {
				result["read"] = tc.reader
			}
			if tc.resolver != nil {
				result["resolution"] = tc.resolver
			}
			c, once := evidenceResultPeer(t, "inbox."+tc.method, result)
			var got tracking.InboxEntry
			var err error
			if tc.method == "read" {
				got, err = c.AcknowledgeInboxEntry(t.Context(), projectOne, id, tc.expected, "Reader")
			} else {
				got, err = c.ResolveInboxEntry(t.Context(), projectOne, id, tc.expected, resolution)
			}
			if tc.want == "" {
				wantError(t, err, ErrProtocol)
				wantError(t, err, ErrUncertainWrite)
			} else {
				check(t, err)
				actor := ""
				if tc.method == "read" && got.Read != nil {
					actor = got.Read.Actor
				} else if got.Resolution != nil {
					actor = got.Resolution.Actor
				}
				if actor != tc.want || got.Revision != uint64(tc.actual) {
					t.Fatalf("receipt = %+v", got)
				}
			}
			once()
		})
	}

	// An unrelated rejection does not establish the outcome of an inbox write.
	for _, tc := range []struct {
		wire string
		want error
	}{
		{"", ErrUnavailable},
		{`{"version":1,"error":"internal_error"}` + "\n", ErrServer},
		{`{"version":1,"error":"cycle"}` + "\n", ErrProtocol},
		{`{"version":1,"error":"artifact_too_large"}` + "\n", ErrProtocol},
	} {
		t.Run(fmt.Sprintf("wire/%q", tc.wire), func(t *testing.T) {
			c, once := trackingReplyPeer(t, "inbox.create", []byte(tc.wire))
			_, err := c.CreateInboxEntry(t.Context(), projectOne, draft)
			wantError(t, err, tc.want)
			wantError(t, err, ErrUncertainWrite)
			once()
		})
	}
}

func TestInboxClientPaginationMatchesRequest(t *testing.T) {
	id := inboxTestID("1")
	row := inboxTestRecord(id)
	later := inboxTestID("2")
	laterRow := inboxTestRecord(later)
	foreign := maps.Clone(row)
	foreign["project_id"] = projectTwo
	read := maps.Clone(row)
	read["revision"] = 2
	read["read"] = map[string]any{"actor": "Reader", "revision": 2, "at": inboxTestTime}
	resolved := maps.Clone(row)
	resolved["revision"] = 2
	resolved["resolution"] = map[string]any{"actor": "Resolver", "revision": 2, "at": inboxTestTime, "disposition": "dismissed"}
	both := tracking.InboxFilter{Unread: true, Unresolved: true}
	empty := tracking.InboxFilter{}
	cursor := func(filter tracking.InboxFilter, id tracking.InboxID) string {
		return fmt.Sprintf("inbox.entries.%s.%t.%t:%s", projectOne, filter.Unread, filter.Unresolved, id)
	}
	for _, tc := range []struct {
		name         string
		filter       tracking.InboxFilter
		limit        int
		items        []any
		cursor, next string
		valid        bool
	}{
		{"empty final", empty, 1, []any{}, "", "", true},
		{"bounded regular page", empty, 1, []any{row}, "", cursor(empty, id), true},
		{"short filtered continuation", both, 2, []any{row}, "", cursor(both, later), true},
		{"short filtered ends on a match", both, 2, []any{row}, "", cursor(both, id), true},
		{"empty filtered continuation", both, 2, []any{}, cursor(both, id), cursor(both, later), true},
		{"full filtered continuation beyond last match", both, 1, []any{row}, "", cursor(both, later), true},
		{"final after cursor", both, 2, []any{laterRow}, cursor(both, id), "", true},
		{"too many records", empty, 1, []any{row, laterRow}, "", "", false},
		{"null items", empty, 1, nil, "", "", false},
		{"foreign record", empty, 1, []any{foreign}, "", "", false},
		{"known read", both, 1, []any{read}, "", "", false},
		{"known resolution", both, 1, []any{resolved}, "", "", false},
		{"non-increasing item order", empty, 2, []any{laterRow, row}, "", "", false},
		{"item repeats request cursor", empty, 2, []any{row}, cursor(empty, id), "", false},
		{"cursor fails to progress", both, 2, []any{}, cursor(both, id), cursor(both, id), false},
		{"cursor precedes returned item", both, 2, []any{laterRow}, "", cursor(both, id), false},
		{"cursor after final possible id", both, 2, []any{}, "", cursor(both, inboxTestID("f")), false},
		{"cursor has wrong filter", both, 2, []any{}, "", cursor(empty, id), false},
		{"cursor has wrong project", empty, 1, []any{row}, "", strings.Replace(cursor(empty, id), string(projectOne), string(projectTwo), 1), false},
		{"cursor invalid syntax", empty, 1, []any{row}, "", "opaque", false},
		{"unfiltered cursor skips returned item", empty, 1, []any{row}, "", cursor(empty, later), false},
		{"unfiltered short with cursor", empty, 2, []any{row}, "", cursor(empty, id), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, once := evidenceResultPeer(t, "inbox.list", map[string]any{"items": tc.items, "next_cursor": tc.next})
			request := tracking.PageRequest{Limit: tc.limit, Cursor: tc.cursor}
			got, err := c.ListInboxEntries(t.Context(), projectOne, tc.filter, request)
			if tc.valid {
				check(t, err)
				if got.Items == nil || len(got.Items) != len(tc.items) || got.NextCursor != tc.next {
					t.Fatalf("page = %+v", got)
				}
			} else {
				wantError(t, err, ErrProtocol)
				if got.Items != nil || got.NextCursor != "" || errors.Is(err, ErrUncertainWrite) {
					t.Fatalf("invalid page returned %+v, %v", got, err)
				}
			}
			once()
		})
	}

	c := Client{}
	for _, owner := range []project.ID{projectOne, "invalid"} {
		_, err := c.ListInboxEntries(t.Context(), owner, empty, tracking.PageRequest{Cursor: cursor(both, id)})
		wantError(t, err, tracking.ErrInvalid)
	}
}

func TestInboxClientFilteredCursorCapacity(t *testing.T) {
	filter := tracking.InboxFilter{Unread: true}
	id := func(hex string) tracking.InboxID {
		return tracking.InboxID(strings.Repeat("0", 32-len(hex)) + hex)
	}
	cursor := func(hex string) string {
		if hex == "" {
			return ""
		}
		return fmt.Sprintf("inbox.entries.%s.true.false:%s", projectOne, id(hex))
	}
	for _, tc := range []struct {
		name               string
		after, next, match string
		limit              int
		valid              bool
	}{
		{"initial ends at zero", "", "0", "", 2, false},
		{"initial 99 keys", "", "62", "", 2, false},
		{"initial 100 keys", "", "63", "0", 2, true},
		{"exclusive zero leaves 99 keys", "0", "63", "", 2, false},
		{"exclusive zero leaves 100 keys", "0", "64", "", 2, true},
		{"underfilled after two keys", "a", "c", "b", 2, false},
		{"full after two keys", "a", "c", "b", 1, true},
		{"64-bit rollover leaves 99 keys", "fffffffffffffffe", "10000000000000061", "", 2, false},
		{"64-bit rollover leaves 100 keys", "fffffffffffffffe", "10000000000000062", "", 2, true},
		{"near maximum leaves 99 keys", "ffffffffffffffffffffffffffffff9b", "fffffffffffffffffffffffffffffffe", "", 2, false},
		{"near maximum leaves 100 keys", "ffffffffffffffffffffffffffffff9a", "fffffffffffffffffffffffffffffffe", "", 2, true},
		{"maximum leaves no lookahead", "ffffffffffffffffffffffffffffff9a", "ffffffffffffffffffffffffffffffff", "", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := []any{}
			if tc.match != "" {
				items = append(items, inboxTestRecord(id(tc.match)))
			}
			next := cursor(tc.next)
			client, once := evidenceResultPeer(t, "inbox.list", map[string]any{"items": items, "next_cursor": next})
			got, err := client.ListInboxEntries(t.Context(), projectOne, filter, tracking.PageRequest{Cursor: cursor(tc.after), Limit: tc.limit})
			once()
			if tc.valid {
				check(t, err)
				if got.NextCursor != next || got.Items == nil || len(got.Items) != len(items) ||
					(tc.match != "" && got.Items[0].ID != id(tc.match)) {
					t.Fatalf("valid filtered continuation returned %+v", got)
				}
				return
			}
			if !errors.Is(err, ErrProtocol) || errors.Is(err, ErrUncertainWrite) || got.Items != nil || got.NextCursor != "" {
				t.Fatalf("invalid filtered continuation returned %+v, %v", got, err)
			}
		})
	}
}

func TestInboxMaximumEscapedPage(t *testing.T) {
	cfg := layout(t)
	cancel, stoppedResult := start(t, cfg)
	defer func() { cancel(); stopped(t, stoppedResult) }()
	c := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := c.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "Inbox"})
	check(t, err)
	draft := tracking.InboxDraft{Kind: tracking.InboxNotification,
		Message: "x" + strings.Repeat("\x00", 8191), ActionHint: strings.Repeat("\x01", 1024),
		Provenance: tracking.Provenance{Source: tracking.SourceExternal, Author: strings.Repeat("\x02", 256), Reference: strings.Repeat("\x03", 1024)}}
	task, err := c.CreateTask(t.Context(), projectOne, tracking.NewTask{Title: "With evidence"})
	check(t, err)
	draft.TaskID = task.ID
	evidence := tracking.ArtifactDraft{Title: "Evidence"}
	empty := ArtifactContent{SHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}
	artifact, err := c.CreateArtifact(t.Context(), projectOne, task.ID, evidence, empty, strings.NewReader(""))
	check(t, err)
	draft.Artifacts = append(draft.Artifacts, tracking.InboxArtifactRef{ID: artifact.ID, Version: artifact.Version})
	for range 15 {
		appended, err := c.AppendArtifact(t.Context(), projectOne, task.ID, artifact.ID, evidence, empty, strings.NewReader(""))
		check(t, err)
		draft.Artifacts = append(draft.Artifacts, tracking.InboxArtifactRef{ID: artifact.ID, Version: appended.Version})
	}
	actor := strings.Repeat("\x04", 256)
	resolution := tracking.InboxResolutionInput{Actor: actor, Disposition: tracking.InboxAcknowledged, Note: strings.Repeat("\x05", 2048)}
	want := make(map[tracking.InboxID]tracking.InboxEntry)
	for range tracking.MaxPageSize + 1 {
		entry, err := c.CreateInboxEntry(t.Context(), projectOne, draft)
		check(t, err)
		_, err = c.AcknowledgeInboxEntry(t.Context(), projectOne, entry.ID, 1, actor)
		check(t, err)
		entry, err = c.ResolveInboxEntry(t.Context(), projectOne, entry.ID, 2, resolution)
		check(t, err)
		want[entry.ID] = entry
	}
	page, err := c.ListInboxEntries(t.Context(), projectOne, tracking.InboxFilter{}, tracking.PageRequest{Limit: tracking.MaxPageSize})
	check(t, err)
	if len(page.Items) != tracking.MaxPageSize || page.NextCursor == "" {
		t.Fatalf("maximum page has %d rows and cursor %q", len(page.Items), page.NextCursor)
	}
	for _, entry := range page.Items {
		if !reflect.DeepEqual(entry, want[entry.ID]) {
			t.Fatalf("maximum page altered row %s", entry.ID)
		}
	}
	last, err := c.ListInboxEntries(t.Context(), projectOne, tracking.InboxFilter{}, tracking.PageRequest{Limit: 1, Cursor: page.NextCursor})
	check(t, err)
	if len(last.Items) != 1 || last.NextCursor != "" || last.Items[0].ID <= page.Items[len(page.Items)-1].ID ||
		!reflect.DeepEqual(last.Items[0], want[last.Items[0].ID]) {
		t.Fatalf("missing final entry after maximum page: %d entries, cursor %q", len(last.Items), last.NextCursor)
	}
	filter := tracking.InboxFilter{Unread: true}
	sparse, err := c.ListInboxEntries(t.Context(), projectOne, filter, tracking.PageRequest{Limit: 1})
	check(t, err)
	if sparse.Items == nil || len(sparse.Items) != 0 || sparse.NextCursor == "" {
		t.Fatalf("empty filtered page lost continuation: %+v", sparse)
	}
	sparse, err = c.ListInboxEntries(t.Context(), projectOne, filter, tracking.PageRequest{Limit: 2, Cursor: sparse.NextCursor})
	check(t, err)
	if sparse.Items == nil || len(sparse.Items) != 0 || sparse.NextCursor != "" {
		t.Fatalf("empty final filtered page: %+v", sparse)
	}
}

func TestInboxClientRejectsInvalidInputs(t *testing.T) {
	c := Client{RuntimeDir: layout(t).RuntimeDir}
	ctx := t.Context()
	draft := tracking.InboxDraft{Kind: tracking.InboxDecision, Message: "Decision"}
	id := inboxTestID("1")
	_, err := c.CreateInboxEntry(ctx, "invalid", draft)
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.CreateInboxEntry(ctx, projectOne, tracking.InboxDraft{Kind: tracking.InboxDecision, Message: " "})
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.GetInboxEntry(ctx, projectOne, "invalid")
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.AcknowledgeInboxEntry(ctx, projectOne, id, 0, "Reader")
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.AcknowledgeInboxEntry(ctx, projectOne, id, 1, strings.Repeat("x", 257))
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.ResolveInboxEntry(ctx, projectOne, id, 1, tracking.InboxResolutionInput{Actor: "Resolver", Disposition: "approved"})
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.ListInboxEntries(ctx, projectOne, tracking.InboxFilter{}, tracking.PageRequest{Limit: 101})
	wantError(t, err, tracking.ErrInvalid)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = c.CreateInboxEntry(canceled, projectOne, draft)
	wantError(t, err, context.Canceled)
	if errors.Is(err, ErrUncertainWrite) {
		t.Fatalf("undispatched create = %v", err)
	}
}
