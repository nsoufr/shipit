package tracking

import (
	"bytes"
	"compress/gzip"
	"embed"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// Databases that earlier versions wrote. Together they hold every record of
// the fixed workflow (monitoring, deployment probes, delivery, QA and Build)
// next to the records Shipit still reads. retired-readings.json has what the
// last version that knew those records read from each of them.
//
//go:embed testdata/*.db.gz
var retiredDatabases embed.FS

//go:embed testdata/retired-readings.json
var retiredReadings []byte

// retiredNamespaces no longer have a reader or a writer.
var retiredNamespaces = []string{
	"deployment.", "execution.builds", "execution.qa_", "pr.github_observation", "tad.",
	"tracking.tad_decisions.", "tracking.tad_plans.", "tracking.tad_schedules.",
}

func retiredNamespace(name string) bool {
	return slices.ContainsFunc(retiredNamespaces, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

func openRetiredDatabase(t *testing.T, name string) *store.Store {
	t.Helper()
	return openFixture(t, retiredDatabaseFile(t, name))
}

func retiredDatabaseFile(t *testing.T, name string) string {
	t.Helper()
	archive, err := retiredDatabases.ReadFile("testdata/" + name)
	require(t, err)
	reader, err := gzip.NewReader(bytes.NewReader(archive))
	require(t, err)
	data, err := io.ReadAll(reader)
	require(t, err)
	path := filepath.Join(t.TempDir(), "retired.db")
	require(t, os.WriteFile(path, data, 0o600))
	return path
}

type rawDatabase struct {
	records map[string]map[string]string
	events  []string
}

// readRawDatabase copies the database and reads it without Shipit's decoders.
func readRawDatabase(t *testing.T, db *store.Store) rawDatabase {
	t.Helper()
	path := filepath.Join(t.TempDir(), "raw.db")
	require(t, db.Backup(path))
	file, err := bolt.Open(path, 0o600, &bolt.Options{ReadOnly: true})
	require(t, err)
	defer file.Close()
	raw := rawDatabase{records: make(map[string]map[string]string)}
	require(t, file.View(func(tx *bolt.Tx) error {
		records := tx.Bucket([]byte("records"))
		err := records.ForEachBucket(func(namespace []byte) error {
			rows := make(map[string]string)
			raw.records[string(namespace)] = rows
			return records.Bucket(namespace).ForEach(func(key, value []byte) error {
				rows[string(key)] = string(value)
				return nil
			})
		})
		if err != nil {
			return err
		}
		return tx.Bucket([]byte("events")).ForEach(func(_, value []byte) error {
			raw.events = append(raw.events, string(value))
			return nil
		})
	}))
	return raw
}

type retiredTaskReading struct {
	Task          Task
	Decisions     []HumanDecision
	Relationships TaskRelationships
	Comments      []Comment
	Artifacts     []ArtifactVersion
}

type retiredReading struct {
	Tasks        []retiredTaskReading
	Runs         []Run
	Reservations []Reservation
	Inbox        []InboxEntry
	Executions   []HarnessExecution
	Metrics      MetricsReport
}

func readRetired(t *testing.T, db *store.Store) (*Local, project.ID, retiredReading) {
	t.Helper()
	l := NewLocal(db, func() time.Time { return fixtureTime.Add(24 * time.Hour) })
	projects, err := l.ListProjects(PageRequest{})
	require(t, err)
	assertEqual(t, len(projects.Items), 1)
	owner := projects.Items[0].ID
	var got retiredReading
	tasks, err := l.ListTasks(owner, PageRequest{Limit: MaxPageSize})
	require(t, err)
	artifacts, err := OpenArtifacts(l, t.TempDir())
	require(t, err)
	for _, listed := range tasks.Items {
		task, err := l.GetTask(owner, listed.ID)
		require(t, err)
		assertEqual(t, task, listed)
		row := retiredTaskReading{Task: task}
		decisions, err := l.ListTaskDecisions(owner, task.ID, PageRequest{})
		require(t, err)
		row.Decisions = decisions.Items
		for _, listed := range decisions.Items {
			decision, err := l.GetTaskDecision(owner, task.ID, listed.Version)
			require(t, err)
			assertEqual(t, decision, listed)
		}
		row.Relationships, err = l.GetTaskRelationships(owner, task.ID)
		require(t, err)
		comments, err := l.ListComments(owner, task.ID, PageRequest{})
		require(t, err)
		row.Comments = comments.Items
		versions, err := artifacts.ListArtifacts(owner, task.ID, PageRequest{})
		require(t, err)
		row.Artifacts = versions.Items
		got.Tasks = append(got.Tasks, row)
	}
	runs, err := l.ListRuns(owner, PageRequest{})
	require(t, err)
	for _, listed := range runs.Items {
		run, err := l.GetRun(owner, listed.ID)
		require(t, err)
		assertEqual(t, run, listed)
		execution, err := l.GetHarnessExecution(owner, run.ID)
		if run.HarnessAdapter == "" {
			assertError(t, err, ErrNotFound)
			continue
		}
		require(t, err)
		got.Executions = append(got.Executions, execution)
	}
	got.Runs = runs.Items
	claims, err := l.Reservations(reservationSettings(t, "")).List(owner, PageRequest{})
	require(t, err)
	got.Reservations = claims.Items
	inbox, err := l.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	require(t, err)
	got.Inbox = inbox.Items
	got.Metrics, err = l.QueryMetrics(t.Context(), MetricsQuery{ProjectID: owner, From: fixtureTime.Add(-time.Hour), To: fixtureTime.Add(time.Hour)})
	require(t, err)
	return l, owner, got
}

func fixtureJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	require(t, err)
	return raw
}

func compactJSON(t *testing.T, raw []byte) string {
	t.Helper()
	var compact bytes.Buffer
	require(t, json.Compact(&compact, raw))
	return compact.String()
}

func TestRetiredRecordsLeaveKeptFeaturesWorking(t *testing.T) {
	var recorded map[string]json.RawMessage
	require(t, json.Unmarshal(retiredReadings, &recorded))
	files, err := retiredDatabases.ReadDir("testdata")
	require(t, err)
	assertEqual(t, len(files), len(recorded))
	for _, file := range files {
		t.Run(file.Name(), func(t *testing.T) {
			db := openRetiredDatabase(t, file.Name())
			before := readRawDatabase(t, db)
			l, owner, reading := readRetired(t, db)
			want := compactJSON(t, recorded[file.Name()])
			assertEqual(t, string(fixtureJSON(t, reading)), want)

			// A backup reads the same and copies the unread records too.
			path := filepath.Join(t.TempDir(), "backup.db")
			require(t, db.Backup(path))
			backup := openFixture(t, path)
			_, _, copied := readRetired(t, backup)
			assertEqual(t, string(fixtureJSON(t, copied)), want)

			require(t, l.RecoverInterruptedExecutions(t.Context()))
			releaseRetiredClaim(t, l, owner, reading)
			for _, row := range reading.Tasks {
				editRetiredTask(t, l, db, row)
			}
			for _, entry := range reading.Inbox {
				if entry.Resolution != nil {
					continue
				}
				entry, err := l.AcknowledgeInboxEntry(owner, entry.ID, entry.Revision, "fixture")
				require(t, err)
				_, err = l.ResolveInboxEntry(owner, entry.ID, entry.Revision, InboxResolutionInput{Actor: "fixture", Disposition: InboxDismissed})
				require(t, err)
			}
			admitRetiredTasks(t, l, owner, reading)

			// The features above change only their own rows. Every retired
			// row, decision, comment, artifact, run and event remains exact.
			after := readRawDatabase(t, db)
			if len(after.events) <= len(before.events) {
				t.Fatal("edits recorded no events")
			}
			assertEqual(t, after.events[:len(before.events)], before.events)
			for namespace, rows := range before.records {
				if retiredNamespace(namespace) {
					assertEqual(t, after.records[namespace], rows)
					continue
				}
				for key, value := range rows {
					got, found := after.records[namespace][key]
					if !found && namespace != reservationActiveNamespace {
						t.Fatalf("deleted %s/%s", namespace, key)
					}
					if namespace == taskNamespace(owner) || namespace == inboxNamespace(owner) || namespace == reservationNamespace(owner) ||
						namespace == reservationHeadNamespace || namespace == reservationActiveNamespace || namespace == executionNamespace {
						continue
					}
					assertEqual(t, got, value)
				}
			}
			for namespace := range after.records {
				if _, found := before.records[namespace]; !found && retiredNamespace(namespace) {
					t.Fatalf("created %s", namespace)
				}
			}
			for _, row := range reading.Tasks {
				decisions, err := l.ListTaskDecisions(owner, row.Task.ID, PageRequest{})
				require(t, err)
				assertEqual(t, decisions.Items, row.Decisions)
			}
			for _, run := range reading.Runs {
				got, err := l.GetRun(owner, run.ID)
				require(t, err)
				assertEqual(t, got, run)
			}
		})
	}
}

// Damage in a record without a reader cannot hide the records beside it.
func TestRetiredRecordsStayUnread(t *testing.T) {
	var recorded map[string]json.RawMessage
	require(t, json.Unmarshal(retiredReadings, &recorded))
	for name, want := range recorded {
		t.Run(name, func(t *testing.T) {
			// Damage the rows without an event, which would change the metrics.
			path := retiredDatabaseFile(t, name)
			file, err := bolt.Open(path, 0o600, nil)
			require(t, err)
			require(t, file.Update(func(tx *bolt.Tx) error {
				records := tx.Bucket([]byte("records"))
				return records.ForEachBucket(func(namespace []byte) error {
					if !retiredNamespace(string(namespace)) {
						return nil
					}
					var keys [][]byte
					rows := records.Bucket(namespace)
					require(t, rows.ForEach(func(key, _ []byte) error {
						keys = append(keys, bytes.Clone(key))
						return nil
					}))
					for _, key := range keys {
						require(t, rows.Put(key, []byte("unreadable")))
					}
					return nil
				})
			}))
			require(t, file.Close())
			db := openFixture(t, path)
			_, _, reading := readRetired(t, db)
			assertEqual(t, string(fixtureJSON(t, reading)), compactJSON(t, want))
		})
	}
}

// releaseRetiredClaim frees a slot that a possibly launched monitoring run
// still holds after recovery. Every other claim is already released.
func releaseRetiredClaim(t *testing.T, l *Local, owner project.ID, reading retiredReading) {
	t.Helper()
	for _, claim := range reading.Reservations {
		if claim.Revision == 2 {
			continue
		}
		receipt, err := l.GetRecoveryReceipt(owner, claim.ID)
		require(t, err)
		if receipt.Disposition == RecoveryNoLaunch {
			continue
		}
		task, err := l.GetTask(owner, claim.TaskID)
		require(t, err)
		checks := 0
		_, _, err = l.ReleaseInterruptedClaim(owner, task.ID, task.Revision, ClaimReleaseInput{RunID: receipt.RunID, Actor: "fixture",
			Note: "Fixture process is absent.", ResolveInbox: true}, clearCheck(t, &checks))
		require(t, err)
	}
}

func rawTask(t *testing.T, db *store.Store, task Task) map[string]string {
	t.Helper()
	raw, err := db.Get(taskNamespace(task.ProjectID), string(task.ID))
	require(t, err)
	var members map[string]json.RawMessage
	require(t, json.Unmarshal(raw, &members))
	values := make(map[string]string)
	for name, value := range members {
		values[name] = string(value)
	}
	return values
}

func editRetiredTask(t *testing.T, l *Local, db *store.Store, row retiredTaskReading) {
	t.Helper()
	owner, id := row.Task.ProjectID, row.Task.ID
	before := rawTask(t, db, row.Task)
	current, err := l.GetTask(owner, id)
	require(t, err)
	edited, err := l.UpdateTask(owner, id, current.Revision, TaskDraft{Title: "Edited", Description: row.Task.Description,
		Priority: row.Task.Priority, Labels: current.Labels})
	require(t, err)
	after := rawTask(t, db, row.Task)
	for _, changed := range []string{"title", "revision", "updated_at", "labels"} {
		delete(before, changed)
		delete(after, changed)
	}
	// No version stored a delivery projection in the task row. If one is
	// there, it is read as an unknown member and an edit does not keep it.
	delete(before, "delivery")
	// Old versions wrote some zero members that later ones leave out.
	for name, value := range before {
		if _, kept := after[name]; !kept && slices.Contains([]string{"0", "false", `""`}, value) {
			delete(before, name)
		}
	}
	assertEqual(t, after, before)

	view := FlowView{ProjectID: owner, Definition: flow.Default()}
	moved, err := l.UpdateCard(view, id, edited.Revision, CardUpdate{Phase: PhaseShaping, Status: StatusRunning, Actor: "fixture"}, false)
	require(t, err)
	assertEqual(t, edited.Labels, current.Labels)
	reported, err := l.UpdateCard(view, id, moved.Task.Revision, CardUpdate{Status: StatusWaitingForUser, Actor: "fixture", Summary: "Reported"}, true)
	require(t, err)
	got, err := l.GetTask(owner, id)
	require(t, err)
	assertEqual(t, got, reported.Task)
	assertEqual(t, got.Status, StatusWaitingForUser)
	assertEqual(t, got.Plan, row.Task.Plan)
	assertEqual(t, got.PR, row.Task.PR)
	assertEqual(t, got.DecisionVersion, row.Task.DecisionVersion)
	assertEqual(t, got.LastInvestigationRetry, row.Task.LastInvestigationRetry)
	_, err = l.AddComment(owner, id, CommentDraft{Body: "Still here.", Provenance: Provenance{Source: SourceHuman, Author: "fixture"}})
	require(t, err)
}

// admitRetiredTasks runs each old task through the autopilot of a flow with
// one slot, so no retired claim may hold it.
func admitRetiredTasks(t *testing.T, l *Local, owner project.ID, reading retiredReading) {
	t.Helper()
	control, err := l.GetProjectExecution(owner)
	require(t, err)
	if control.State != ExecutionEnabled {
		_, err = l.EnableProjectExecution(owner, control.Revision, "fixture")
		require(t, err)
	}
	limit := 1
	view, err := l.ObserveAutopilots(t.Context(), FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{Done: "done", Phases: []flow.Phase{
		{Name: "intake", Skills: map[string]string{"inspect": "SKILL.md"}, Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "codex", Default: "on", Concurrency: &limit}},
		{Name: "done"},
	}}}, "", 0)
	require(t, err)
	// Autopilots start off in projects older than flows.
	view, err = l.ObserveAutopilots(t.Context(), view, "intake", view.Autopilots["intake"].Revision)
	require(t, err)
	for _, row := range reading.Tasks {
		task, err := l.GetTask(owner, row.Task.ID)
		require(t, err)
		_, err = l.UpdateCard(view, task.ID, task.Revision, CardUpdate{Phase: "intake", Status: StatusQueued, Actor: "fixture"}, false)
		require(t, err)
		claim, selected, err := l.SelectAutopilot(view, "intake")
		require(t, err)
		assertEqual(t, selected.ID, row.Task.ID)
		run := bindFixtureRun(t, l, claim)
		assertEqual(t, run.State, RunPrepared)
		_, err = l.Reservations(reservationSettings(t, "")).Release(owner, claim.ID, claim.Revision, "fixture")
		require(t, err)
		// Move the card on, or it would be selected again.
		_, err = l.UpdateCard(view, task.ID, selected.Revision, CardUpdate{Phase: "done", Status: StatusComplete, Actor: "fixture"}, false)
		require(t, err)
	}
	require(t, l.RecoverInterruptedExecutions(t.Context()))
}
