package tracking

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestInboxRequiresUnambiguousProjectIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity string
		valid    bool
	}{
		{"canonical", `"id":OWNER`, true},
		{"escaped canonical", `"\u0069d":OWNER`, true},
		{"unrelated metadata", `"id":OWNER,"future_metadata":{"ID":FOREIGN}`, true},
		{"missing", `"unrelated":OWNER`, false},
		{"malformed member", `"id":OWNER,"bad\q":3`, false},
		{"malformed value", `"id":OWNER,"bad":`, false},
		{"foreign", `"id":FOREIGN`, false},
		{"alias only", `"Id":OWNER`, false},
		{"alias after foreign", `"id":FOREIGN,"ID":OWNER`, false},
		{"alias before foreign", `"ID":OWNER,"id":FOREIGN`, false},
		{"same-value alias", `"id":OWNER,"\u0049D":OWNER`, false},
		{"duplicate after foreign", `"id":FOREIGN,"id":OWNER`, false},
		{"duplicate before foreign", `"id":OWNER,"id":FOREIGN`, false},
		{"same-value duplicate", `"id":OWNER,"\u0069d":OWNER`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			foreign := projectID(2)
			createProject(t, local, foreign)
			plan := planArtifact(t, artifacts, task)
			draft := newInboxDraft()
			draft.TaskID = task.ID
			draft.Artifacts = []InboxArtifactRef{{ID: plan.ArtifactID, Version: plan.Version}}
			entry := createInbox(t, local, owner, draft)
			toResolve := createInbox(t, local, owner, draft)
			resolution := InboxResolutionInput{Actor: "reviewer", Disposition: InboxDismissed}

			projectRow, err := db.Get(projectNamespace, string(owner))
			require(t, err)
			identity := bytes.ReplaceAll([]byte(tc.identity), []byte("OWNER"), []byte(`"`+string(owner)+`"`))
			identity = bytes.ReplaceAll(identity, []byte("FOREIGN"), []byte(`"`+string(foreign)+`"`))
			projectRow = bytes.Replace(projectRow, []byte(`"id":"`+string(owner)+`"`), identity, 1)
			overwriteHistory(t, db, projectNamespace, string(owner), projectRow)
			taskRow, err := db.Get(taskNamespace(owner), string(task.ID))
			require(t, err)
			beforeRows, err := db.Scan(inboxNamespace(owner), "", 10)
			require(t, err)
			beforeEvents, err := db.Events(0, 100)
			require(t, err)
			clockCalls := 0
			local = NewLocal(db, func() time.Time {
				clockCalls++
				return fixtureTime
			})

			loaded, getErr := local.GetInboxEntry(owner, entry.ID)
			page, listErr := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
			created, createErr := local.CreateInboxEntry(owner, draft)
			read, readErr := local.AcknowledgeInboxEntry(owner, entry.ID, entry.Revision, "reader")
			resolved, resolveErr := local.ResolveInboxEntry(owner, toResolve.ID, toResolve.Revision, resolution)

			if tc.valid {
				for _, err := range []error{getErr, listErr, createErr, readErr, resolveErr} {
					require(t, err)
				}
				assertEqual(t, loaded, entry)
				assertEqual(t, len(page.Items), 2)
				assertEqual(t, created.InboxDraft, draft)
				assertEqual(t, read.Read, &InboxRead{Actor: "reader", At: fixtureTime, Revision: 2})
				assertEqual(t, resolved.Resolution, &InboxResolution{InboxResolutionInput: resolution, At: fixtureTime, Revision: 2})
				events, err := db.Events(0, 100)
				require(t, err)
				assertEqual(t, len(events)-len(beforeEvents), 3)
				assertEqual(t, clockCalls, 3)
			} else {
				for _, action := range []struct {
					name string
					err  error
				}{{"get", getErr}, {"list", listErr}, {"create", createErr}, {"read", readErr}, {"resolve", resolveErr}} {
					t.Run(action.name, func(t *testing.T) { assertError(t, action.err, store.ErrCorrupt) })
				}
				rows, err := db.Scan(inboxNamespace(owner), "", 10)
				require(t, err)
				assertEqual(t, len(rows), len(beforeRows))
				assertEqual(t, rows, beforeRows)
				events, err := db.Events(0, 100)
				require(t, err)
				assertEqual(t, len(events), len(beforeEvents))
				assertEqual(t, events, beforeEvents)
				assertEqual(t, clockCalls, 0)
			}
			sameProject, err := db.Get(projectNamespace, string(owner))
			require(t, err)
			assertEqual(t, sameProject, projectRow)
			sameTask, err := db.Get(taskNamespace(owner), string(task.ID))
			require(t, err)
			assertEqual(t, sameTask, taskRow)
		})
	}
}

func TestInboxStoredTimesMustBeLossless(t *testing.T) {
	for _, field := range []string{"created_at", "updated_at", "read", "resolution"} {
		t.Run(field, func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				value string
				valid bool
			}{
				{"nanosecond", `"2026-01-02T03:04:05.000000006Z"`, true},
				{"exact extra zeros", `"2026-01-02T03:04:05.00000000600000Z"`, true},
				{"exact escaped", `"2026-01-02T03:04:05\u002e000000006\u0030\u005a"`, true},
				{"nonzero tenth digit", `"2026-01-02T03:04:05.0000000069Z"`, false},
				{"nonzero beyond tenth digit", `"2026-01-02T03:04:05.000000006000900Z"`, false},
				{"escaped nonzero fraction", `"2026-01-02T03:04:05\u002e000000006\u0039\u005a"`, false},
				{"different nanosecond", `"2026-01-02T03:04:05.000000007Z"`, false},
				{"comma decimal", `"2026-01-02T03:04:05,000000006Z"`, false},
				{"numeric", `123`, false},
				{"null", `null`, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					_, db := backendFixture(t)
					clockCalls := 0
					local := NewLocal(db, func() time.Time {
						clockCalls++
						return fixtureTime
					})
					owner := projectID(1)
					createProject(t, local, owner)
					entry := createInbox(t, local, owner, newInboxDraft())
					resolution := InboxResolutionInput{Actor: "resolver", Disposition: InboxDismissed}
					var err error
					switch field {
					case "read", "updated_at":
						entry, err = local.AcknowledgeInboxEntry(owner, entry.ID, entry.Revision, "reader")
					case "resolution":
						entry, err = local.ResolveInboxEntry(owner, entry.ID, entry.Revision, resolution)
					}
					require(t, err)

					namespace, key := inboxNamespace(owner), string(entry.ID)
					raw, err := db.Get(namespace, key)
					require(t, err)
					var row map[string]json.RawMessage
					require(t, json.Unmarshal(raw, &row))
					if field == "read" || field == "resolution" {
						var receipt map[string]json.RawMessage
						require(t, json.Unmarshal(row[field], &receipt))
						receipt["at"] = json.RawMessage(tc.value)
						row[field], err = json.Marshal(receipt)
						require(t, err)
					} else {
						row[field] = json.RawMessage(tc.value)
					}
					damaged, err := json.Marshal(row)
					require(t, err)
					overwriteHistory(t, db, namespace, key, damaged)
					before, err := db.Events(0, 100)
					require(t, err)
					clockCalls = 0

					loaded, getErr := local.GetInboxEntry(owner, entry.ID)
					page, listErr := local.ListInboxEntries(owner, InboxFilter{Unresolved: true}, PageRequest{})
					alreadyActed := entry.Read != nil || entry.Resolution != nil
					var replay InboxEntry
					var replayErr error
					if entry.Read != nil {
						replay, replayErr = local.AcknowledgeInboxEntry(owner, entry.ID, entry.Revision, "another reader")
					} else if entry.Resolution != nil {
						replay, replayErr = local.ResolveInboxEntry(owner, entry.ID, entry.Revision, resolution)
					}
					if tc.valid {
						require(t, getErr)
						require(t, listErr)
						assertEqual(t, loaded, entry)
						if entry.Resolution != nil {
							assertEqual(t, len(page.Items), 0)
						} else {
							assertEqual(t, page.Items, []InboxEntry{entry})
						}
						if alreadyActed {
							require(t, replayErr)
							assertEqual(t, replay, entry)
						}
					}
					unchanged, err := db.Get(namespace, key)
					require(t, err)
					assertEqual(t, unchanged, damaged)
					assertEqual(t, clockCalls, 0)
					afterQueries, err := db.Events(0, 100)
					require(t, err)
					assertEqual(t, len(afterQueries), len(before))
					assertEqual(t, afterQueries, before)

					var updated InboxEntry
					if entry.Read == nil {
						updated, err = local.AcknowledgeInboxEntry(owner, entry.ID, entry.Revision, "reader")
					} else {
						updated, err = local.ResolveInboxEntry(owner, entry.ID, entry.Revision, resolution)
					}
					after, eventErr := db.Events(0, 100)
					require(t, eventErr)
					if tc.valid {
						require(t, err)
						assertEqual(t, updated.Revision, entry.Revision+1)
						assertEqual(t, updated.CreatedAt, entry.CreatedAt)
						assertEqual(t, updated.InboxDraft, entry.InboxDraft)
						if entry.Read != nil {
							assertEqual(t, updated.Read, entry.Read)
						}
						if entry.Resolution != nil {
							assertEqual(t, updated.Resolution, entry.Resolution)
						}
						assertEqual(t, len(after)-len(before), 1)
						assertEqual(t, clockCalls, 1)
						persisted, err := local.GetInboxEntry(owner, entry.ID)
						require(t, err)
						assertEqual(t, persisted, updated)
						return
					}
					t.Run("get", func(t *testing.T) { assertError(t, getErr, store.ErrCorrupt) })
					t.Run("list", func(t *testing.T) { assertError(t, listErr, store.ErrCorrupt) })
					if alreadyActed {
						t.Run("replay", func(t *testing.T) { assertError(t, replayErr, store.ErrCorrupt) })
					}
					t.Run("write", func(t *testing.T) { assertError(t, err, store.ErrCorrupt) })
					assertEqual(t, len(after), len(before))
					assertEqual(t, after, before)
					unchanged, err = db.Get(namespace, key)
					require(t, err)
					assertEqual(t, unchanged, damaged)
					assertEqual(t, clockCalls, 0)
				})
			}
		})
	}
}
