package tracking

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestCorruptOriginalReportLeavesRecordAndAuditUntouched(t *testing.T) {
	for _, tc := range []struct {
		name        string
		replacement string
	}{
		{"invalid UTF-8", "\"original_report\":\"A\xffC\","},
		{"lone high surrogate", `"original_report":"A\ud800C",`},
		{"lone low surrogate", `"original_report":"A\udc00C",`},
		{"missing", ""},
		{"null", `"original_report":null,`},
		{"wrong JSON type", `"original_report":42,`},
		{"duplicate", `"original_report":"Original report","original_report":"Other text",`},
		{"duplicate escaped name", `"original\u005freport":"Other text","original_report":"Original report",`},
		{"case variant without canonical member", `"ORIGINAL_REPORT":"Other text",`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "tracking.db")
			db := openFixture(t, path)
			clock := func() time.Time { return fixtureTime }
			local := NewLocal(db, clock)
			owner := projectID(1)
			createProject(t, local, owner)
			task := createTask(t, local, owner)
			namespace, key := taskNamespace(owner), string(task.ID)

			raw, err := db.Get(namespace, key)
			require(t, err)
			corrupt := bytes.Replace(raw, []byte(`"original_report":"Original report",`), []byte(tc.replacement), 1)
			if bytes.Equal(corrupt, raw) {
				t.Fatal("fixture did not replace the original report")
			}
			require(t, db.Write([]store.Change{
				{Namespace: namespace, Key: key, Value: corrupt},
			}, []store.NewEvent{{Namespace: "fixture"}}))
			before, err := db.Events(0, 20)
			require(t, err)
			require(t, db.Close())

			db = openFixture(t, path)
			local = NewLocal(db, clock)
			got, getErr := local.GetTask(owner, task.ID)
			if !errors.Is(getErr, store.ErrCorrupt) {
				t.Errorf("GetTask returned report %q and error %v, want ErrCorrupt", got.OriginalReport, getErr)
			}
			page, listErr := local.ListTasks(owner, PageRequest{})
			if !errors.Is(listErr, store.ErrCorrupt) {
				t.Errorf("ListTasks returned %d items and error %v, want ErrCorrupt", len(page.Items), listErr)
			}
			updated, updateErr := local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Edited"})
			if !errors.Is(updateErr, store.ErrCorrupt) {
				t.Errorf("UpdateTask returned revision %d and error %v, want ErrCorrupt", updated.Revision, updateErr)
			}
			after, err := db.Get(namespace, key)
			require(t, err)
			if !bytes.Equal(after, corrupt) {
				t.Error("stored task bytes changed")
			}
			events, err := db.Events(0, 20)
			require(t, err)
			if len(events) != len(before) {
				t.Errorf("audit event count changed from %d to %d", len(before), len(events))
			} else {
				assertEqual(t, events, before)
			}
		})
	}
}

func TestOriginalReportRoundTripsWithoutNormalization(t *testing.T) {
	for _, tc := range []struct {
		name             string
		report           string
		storedReportJSON string
	}{
		{"empty", "", ""},
		{"Unicode and literal escapes", "é🚀�\\ud800\r\n\x00", ""},
		{"escaped surrogate pair", "🚀", `"original_report":"\uD83D\uDE80",`},
		{"case variants alongside canonical member", "🚀", `"Original_Report":"Before","original_report":"🚀","ORIGINAL_REPORT":"After",`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(1)
			createProject(t, local, owner)
			task, err := local.CreateTask(owner, NewTask{Title: "Report", OriginalReport: tc.report})
			require(t, err)
			assertEqual(t, task.OriginalReport, tc.report)
			assertEqual(t, task.Description, tc.report)
			if tc.storedReportJSON != "" {
				namespace, key := taskNamespace(owner), string(task.ID)
				raw, err := db.Get(namespace, key)
				require(t, err)
				escaped := bytes.Replace(raw, []byte(`"original_report":"🚀",`), []byte(tc.storedReportJSON), 1)
				if bytes.Equal(escaped, raw) {
					t.Fatal("fixture did not replace the original report")
				}
				require(t, db.Write([]store.Change{
					{Namespace: namespace, Key: key, Value: escaped},
				}, []store.NewEvent{{Namespace: "fixture"}}))
			}

			got, err := local.GetTask(owner, task.ID)
			require(t, err)
			assertEqual(t, got, task)
			page, err := local.ListTasks(owner, PageRequest{})
			require(t, err)
			assertEqual(t, page.Items, []Task{task})

			updated, err := local.UpdateTask(owner, task.ID, task.Revision, TaskDraft{Title: "Revised", Description: "New text"})
			require(t, err)
			assertEqual(t, updated.OriginalReport, tc.report)
			assertEqual(t, updated.Description, "New text")
			got, err = local.GetTask(owner, task.ID)
			require(t, err)
			assertEqual(t, got, updated)
		})
	}
}
