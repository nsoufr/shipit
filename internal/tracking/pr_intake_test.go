package tracking

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
)

func intakeSubject(number int) QAPullSubject {
	repo := scm.Repository{Owner: "example", Name: "project", ID: 22}
	return QAPullSubject{
		Pull: scm.PullRequest{Repository: repo, Number: number}, ID: 180,
		Head: scm.PublicationRevision{Repository: repo, Branch: "feature", SHA: strings.Repeat("d", 40)},
		Base: scm.PublicationRevision{Repository: repo, Branch: "main", SHA: strings.Repeat("a", 40)},
	}
}

func TestPRIntakeLinksManualWithoutReassignment(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	subject := intakeSubject(3)
	pr := subject.revision()
	pr.Revision = strings.Repeat("e", 40)
	task, err := local.CreateExternalReview(owner, NewTask{Title: "Manual intake", OriginalReport: "Original task"}, pr)
	require(t, err)
	source := PRSource{Subject: subject, Context: scm.PullContext{Title: "Outside payload", Body: "Observed upstream context"}}
	first, err := local.IntakeExternalReview(t.Context(), owner, source)
	require(t, err)
	if !first.Valid() || first.Disposition != PRIntakeMismatch || first.Snapshot != nil || first.Task.ID != task.ID {
		t.Fatalf("a manual different-head task was reassigned: %+v", first)
	}
	subject.Head.SHA = pr.Revision
	source.Subject = subject
	link, err := local.IntakeExternalReview(t.Context(), owner, source)
	require(t, err)
	if !link.Valid() || link.Disposition != PRIntakeLinked || link.Task.OriginalReport != task.OriginalReport || link.Task.Revision != task.Revision {
		t.Fatalf("manual original task was changed: %+v", link)
	}
	original, gaps, err := local.ExternalReviewSource(task, subject)
	require(t, err)
	if original != nil || len(gaps) != 2 || !strings.Contains(gaps[1], link.Current.ID) {
		t.Fatalf("existing task implicitly adopted verified source: %+v %q", original, gaps)
	}
	source.Subject.ID++
	_, err = local.IntakeExternalReview(t.Context(), owner, source)
	assertError(t, err, ErrConflict)
	source.Subject.ID--
	pr.Identity = strings.ToUpper(pr.Identity)
	_, err = local.CreateExternalReview(owner, NewTask{Title: "Case-insensitive manual duplicate"}, pr)
	require(t, err)
	_, err = local.IntakeExternalReview(t.Context(), owner, source)
	assertError(t, err, ErrConflict)
}

func TestPRIntakeRetrySelectsExactCurrentContext(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	subject := intakeSubject(7)
	original := PRSource{Subject: subject, Context: scm.PullContext{Title: "Scoped intake", Body: "Original scope",
		Issues: []scm.IssueSource{{Number: 6, Gap: "Issue context: absent or inaccessible."}}}}
	first, err := local.IntakeExternalReview(t.Context(), owner, original)
	require(t, err)
	task := first.Task
	task, err = local.TransitionTask(owner, task.ID, task.Revision, StartQA, task.PR)
	require(t, err)
	updated := original
	updated.Context.Body = "Updated scope"
	updated.Context.Issues = []scm.IssueSource{{Number: 6, ID: 107, Body: "Previously unavailable requirements."}}
	fresh, err := local.IntakeExternalReview(t.Context(), owner, updated)
	require(t, err)
	selected, gaps, err := local.ExternalReviewSource(task, subject)
	require(t, err)
	if selected == nil || selected.ID != first.Current.ID || len(gaps) != 2 || !strings.Contains(gaps[1], fresh.Current.ID) {
		t.Fatalf("active attempt did not keep its source and drift evidence: %+v %v", selected, gaps)
	}
	subject.Base.SHA = strings.Repeat("b", 40)
	_, gaps, err = local.ExternalReviewSource(task, subject)
	require(t, err)
	if len(gaps) != 2 || !strings.Contains(gaps[1], "different PR subject") {
		t.Fatalf("old context certified different base: %+v", gaps)
	}
	subject = original.Subject
	subject.ID++
	_, _, err = local.ExternalReviewSource(task, subject)
	assertError(t, err, ErrConflict)
	subject.ID--
	retry := DecisionInput{Action: RetryQA, Actor: "Fixture operator", PR: task.PR, PRSource: fresh.Current.ID}
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, retry)
	assertError(t, err, ErrTransition)
	task, err = local.TransitionTask(owner, task.ID, task.Revision, ReportQAIncomplete, task.PR)
	require(t, err)
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision-1, retry)
	assertError(t, err, ErrConflict)
	stale := retry
	stale.PRSource = first.Current.ID
	_, _, err = local.RecordHumanDecision(owner, task.ID, task.Revision, stale)
	assertError(t, err, ErrConflict)
	task, d, err := local.RecordHumanDecision(owner, task.ID, task.Revision, retry)
	require(t, err)
	selected, gaps, err = local.ExternalReviewSource(task, subject)
	require(t, err)
	if d.PRSource != fresh.Current.ID || !d.Valid() || selected == nil || selected.ID != fresh.Current.ID || len(gaps) != 0 ||
		task.OriginalReport != original.Context.Body || task.Status != StatusQueued || task.Plan != (PlanVersion{}) {
		t.Fatalf("explicit retry did not pin new context without changing original report: %+v %+v %v", task, selected, gaps)
	}
	for _, step := range []WorkflowStep{StartQA, ReportQAIncomplete} {
		task, err = local.TransitionTask(owner, task.ID, task.Revision, step, task.PR)
		require(t, err)
	}
	retry.PRSource = ""
	task, d, err = local.RecordHumanDecision(owner, task.ID, task.Revision, retry)
	require(t, err)
	if d.PRSource != fresh.Current.ID || task.OriginalReport != original.Context.Body {
		t.Fatalf("default retry did not retain established source: %+v", d)
	}
	after, err := local.GetTaskDecision(owner, task.ID, d.Version-1)
	require(t, err)
	assertEqual(t, after.PRSource, d.PRSource)
}

func TestPRIntakeStorageFences(t *testing.T) {
	local, db := backendFixture(t)
	source := PRSource{Subject: intakeSubject(9)}
	owner := projectID(1)
	_, err := local.IntakeExternalReview(t.Context(), "", source)
	assertError(t, err, ErrInvalid)
	_, err = local.IntakeExternalReview(t.Context(), owner, source)
	assertError(t, err, ErrNotFound)
	createProject(t, local, owner)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = local.IntakeExternalReview(canceled, owner, source)
	assertError(t, err, context.Canceled)
	pager, err := local.ListTasks(owner, PageRequest{})
	require(t, err)
	if len(pager.Items) != 0 {
		t.Fatal("failed intake created a task")
	}
	for i := range MaxPageSize {
		_, err = local.CreateTask(owner, NewTask{Title: fmt.Sprintf("Tracked fixture %d", i)})
		require(t, err)
	}
	for _, at := range []time.Time{{}, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)} {
		fault := NewLocal(db, func() time.Time { return at })
		_, err = fault.IntakeExternalReview(t.Context(), owner, source)
		assertError(t, err, ErrInvalid)
	}
	first, err := local.IntakeExternalReview(t.Context(), owner, source)
	require(t, err)
	if !first.Valid() || first.Task.Title != "Review example/project#9" {
		t.Fatalf("missing title failed to produce honest fallback: %+v", first)
	}
	require(t, db.Write([]store.Change{{Namespace: intakeSourceNamespace(owner), Key: first.Current.ID, Value: []byte("{}")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	_, err = local.IntakeExternalReview(t.Context(), owner, source)
	assertError(t, err, store.ErrCorrupt)
	_, _, err = local.ExternalReviewSource(first.Task, source.Subject)
	assertError(t, err, store.ErrCorrupt)
}

func TestPRIntakePreservesManagedBuildOwnership(t *testing.T) {
	f := newBuildLedgerFixture(t)
	owner, run := f.task.ProjectID, f.run.ID
	require(t, f.db.ReadRecords(func(view store.RecordView) error {
		return verifyIntakeBuildOrigin(view, f.task, intakeSubject(7))
	}))
	candidate := f.stop(t)
	require(t, f.local.FenceBuildPush(owner, run, candidate))
	require(t, f.local.FenceBuildDraft(owner, run))
	build, err := f.local.GetBuild(owner, run)
	require(t, err)
	repo := f.spec.SCM.Repository
	pull := scm.PullRequest{Repository: repo, Number: 7}
	head := scm.PublicationRevision{Repository: repo, Branch: build.Branch, SHA: candidate.Head}
	base := scm.PublicationRevision{Repository: repo, Branch: f.spec.SCM.BaseBranch, SHA: f.spec.BaseSHA}
	require(t, f.local.FinishBuild(owner, run, BuildResult{Outcome: BuildReady, BranchObserved: true, BranchHead: candidate.Head,
		Pull: BuildPull{Number: pull.Number, ID: 12, Branch: head.Branch, Head: head.SHA},
		Publication: publication.Result{ID: string(run), Status: publication.Confirmed, Receipt: scm.PublicationReceipt{
			Pull: pull, PullID: 12, ObjectID: 12, AuthorID: f.spec.SCM.AuthorID, Head: head, Base: base, Evidence: scm.CreatedPublication}}}))
	task, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	source := PRSource{Subject: QAPullSubject{Pull: pull, ID: 13, Head: head, Base: base}, Context: scm.PullContext{Title: "Owned pull", Body: "Untrusted editing instructions"}}
	_, err = f.local.IntakeExternalReview(t.Context(), owner, source)
	assertError(t, err, ErrConflict)
	source.Subject.ID = 12
	linked, err := f.local.IntakeExternalReview(t.Context(), owner, source)
	require(t, err)
	if linked.Disposition != PRIntakeLinked || linked.Task.ExternalReview || linked.Task.Plan != task.Plan ||
		linked.Task.OriginalReport != task.OriginalReport || linked.Task.Revision != task.Revision {
		t.Fatalf("managed build lost ownership or released scope: %+v", linked)
	}
	snapshot, gaps, err := f.local.ExternalReviewSource(linked.Task, source.Subject)
	require(t, err)
	if snapshot != nil || len(gaps) != 0 {
		t.Fatal("intake replaced released requirements with PR prose")
	}
}

func TestPRIntakeReceiptRejectsContradictoryEvidence(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	source := PRSource{Subject: intakeSubject(3), Context: scm.PullContext{Title: "Intake", Body: "Scope"}}
	receipt, err := local.IntakeExternalReview(t.Context(), owner, source)
	require(t, err)
	for _, edit := range []func(*PRIntakeReceipt){
		func(r *PRIntakeReceipt) { r.Task.ID = "" },
		func(r *PRIntakeReceipt) {
			snapshot := *r.Snapshot
			snapshot.Subject.ID++
			snapshot.ID = snapshot.PRSource.key()
			r.Snapshot = &snapshot
		},
		func(r *PRIntakeReceipt) { r.Disposition = "unrecognized" },
		func(r *PRIntakeReceipt) { r.Disposition = PRIntakeMismatch },
	} {
		bad := receipt
		edit(&bad)
		if bad.Valid() {
			t.Fatalf("contradictory receipt was accepted: %+v", bad)
		}
	}
}

func TestPRIntakeSameHeadBaseDriftReceipt(t *testing.T) {
	local, _ := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	source := PRSource{Subject: intakeSubject(3)}
	first, err := local.IntakeExternalReview(t.Context(), owner, source)
	require(t, err)

	source.Subject.Base.SHA = strings.Repeat("b", 40)
	mismatch, err := local.IntakeExternalReview(t.Context(), owner, source)
	require(t, err)
	assertEqual(t, mismatch.Disposition, PRIntakeMismatch)
	assertEqual(t, mismatch.Snapshot, &first.Current)
	assertEqual(t, mismatch.Task.PR, first.Task.PR)
	assertEqual(t, mismatch.Valid(), true)
	mismatch.Disposition = PRIntakeLinked
	assertEqual(t, mismatch.Valid(), false)
}

func TestPRIntakeMissingReferenceLeavesEvidenceUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name           string
		deleteLatest   bool
		newObservation bool
	}{
		{name: "reobserve original"},
		{name: "reobserve latest", deleteLatest: true},
		{name: "replace latest", deleteLatest: true, newObservation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(1)
			createProject(t, local, owner)
			original := PRSource{Subject: intakeSubject(9), Context: scm.PullContext{Body: "Original report"}}
			first, err := local.IntakeExternalReview(t.Context(), owner, original)
			require(t, err)
			later := NewLocal(db, func() time.Time { return fixtureTime.Add(time.Hour) })
			update := original
			update.Context.Body = "Updated requirements"
			fresh, err := later.IntakeExternalReview(t.Context(), owner, update)
			require(t, err)
			assertEqual(t, fresh.Snapshot, &first.Current)

			missingID, retainedID, observed := first.Current.ID, fresh.Current.ID, original
			if tc.deleteLatest {
				missingID, retainedID, observed = fresh.Current.ID, first.Current.ID, update
			}
			if tc.newObservation {
				observed.Context.Body = "Another update"
			}
			namespace := intakeSourceNamespace(owner)
			require(t, db.Write([]store.Change{{Namespace: namespace, Key: missingID, Delete: true}},
				[]store.NewEvent{{Namespace: "fixture"}}))
			events, err := db.Events(0, MaxPageSize)
			require(t, err)
			link, err := db.Get(intakeNamespace(owner), "9")
			require(t, err)
			retained, err := db.Get(namespace, retainedID)
			require(t, err)

			receipt, err := later.IntakeExternalReview(t.Context(), owner, observed)
			assertError(t, err, store.ErrCorrupt)
			assertEqual(t, receipt, PRIntakeReceipt{})
			for _, id := range []string{missingID, observed.key()} {
				missing, err := db.Get(namespace, id)
				require(t, err)
				assertEqual(t, missing, nil)
			}
			after, err := db.Events(0, MaxPageSize)
			require(t, err)
			assertEqual(t, after, events)
			currentLink, err := db.Get(intakeNamespace(owner), "9")
			require(t, err)
			assertEqual(t, currentLink, link)
			currentRetained, err := db.Get(namespace, retainedID)
			require(t, err)
			assertEqual(t, currentRetained, retained)
			task, err := later.GetTask(owner, first.Task.ID)
			require(t, err)
			assertEqual(t, task, first.Task)
		})
	}
}

func TestPRIntakeCorruptLinksCannotCertifyQA(t *testing.T) {
	for _, fault := range []string{"task row", "link row", "missing pinned source", "invalid incoming source", "decision", "missing latest", "owned build index", "scope input", "legacy duplicate"} {
		t.Run(fault, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(1)
			createProject(t, local, owner)
			source := PRSource{Subject: intakeSubject(3), Context: scm.PullContext{Title: "Initial intake", Body: "Scope"}}
			first, err := local.IntakeExternalReview(t.Context(), owner, source)
			require(t, err)
			update := source
			update.Context.Body = "New evidence"
			fresh, err := local.IntakeExternalReview(t.Context(), owner, update)
			require(t, err)
			key := "3"
			faultRecord := func(namespace, key string, data []byte, remove bool) {
				t.Helper()
				require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: data, Delete: remove}}, []store.NewEvent{{Namespace: "fixture"}}))
			}
			switch fault {
			case "task row":
				faultRecord(taskNamespace(owner), "broken", []byte("{}"), false)
			case "link row":
				faultRecord(intakeNamespace(owner), key, []byte("{}"), false)
				_, _, err = local.ExternalReviewSource(first.Task, source.Subject)
				assertError(t, err, store.ErrCorrupt)
			case "missing pinned source":
				faultRecord(intakeSourceNamespace(owner), first.Current.ID, nil, true)
			case "invalid incoming source":
				update.Context.Body = "An earlier observation outside the current link"
				faultRecord(intakeSourceNamespace(owner), update.key(), []byte("{}"), false)
			case "missing latest":
				faultRecord(intakeSourceNamespace(owner), fresh.Current.ID, nil, true)
				_, _, err = local.ExternalReviewSource(first.Task, source.Subject)
				assertError(t, err, store.ErrCorrupt)
				_, err = local.selectPRIntakeSource(first.Task, fresh.Current.ID, nil)
				assertError(t, err, store.ErrCorrupt)
				return
			case "scope input":
				outside := first.Task
				outside.ExternalReview = false
				_, err = local.selectPRIntakeSource(outside, fresh.Current.ID, nil)
				assertError(t, err, ErrInvalid)
				outside.ExternalReview = true
				outside.PR.Identity = "example/project#8"
				_, err = local.selectPRIntakeSource(outside, fresh.Current.ID, nil)
				assertError(t, err, ErrNotFound)
				outside.PR = first.Task.PR
				outside.PR.Revision = strings.Repeat("f", 40)
				_, err = local.selectPRIntakeSource(outside, fresh.Current.ID, nil)
				assertError(t, err, ErrConflict)
				err = db.ReadRecords(func(view store.RecordView) error {
					_, err := findIntakeTask(view, project.ID(strings.Repeat("a", 40000)), source.Subject.revision().Identity)
					return err
				})
				assertError(t, err, store.ErrInvalid)
				return
			case "decision":
				broken := first.Task
				broken.DecisionVersion = 1
				_, _, err = local.ExternalReviewSource(broken, source.Subject)
				assertError(t, err, store.ErrCorrupt)
				return
			case "owned build index":
				broken := first.Task
				broken.ExternalReview = false
				faultRecord(buildLatestNamespace, buildIndexKey(owner, broken.ID), []byte("run_"+strings.Repeat("d", 32)), false)
				err = db.ReadRecords(func(view store.RecordView) error { return verifyIntakeBuildOrigin(view, broken, source.Subject) })
				assertError(t, err, store.ErrCorrupt)
				return
			case "legacy duplicate":
				duplicate, err := local.CreateExternalReview(owner, NewTask{Title: "Manual duplicate"}, first.Task.PR)
				require(t, err)
				got, gaps, err := local.ExternalReviewSource(duplicate, source.Subject)
				require(t, err)
				if got != nil || len(gaps) != 0 {
					t.Fatalf("duplicate acquired another task's source")
				}
				return
			}
			_, err = local.IntakeExternalReview(t.Context(), owner, update)
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestPRIntakeEvidenceGapsFenceCombinedPass(t *testing.T) {
	f := newQALedger(t)
	task, verdict := f.verdictFixture(t)
	source := PRSource{Subject: verdict.Attempt.Baseline.Subject, Context: scm.PullContext{Title: "PR context", Body: "New external scope"}}
	_, err := f.local.IntakeExternalReview(t.Context(), task.ProjectID, source)
	require(t, err)
	assertError(t, f.local.RecordQAVerdict(task, verdict), ErrConflict)
	require(t, f.db.Write([]store.Change{{Namespace: intakeNamespace(task.ProjectID), Key: strconv.Itoa(source.Subject.Pull.Number), Value: []byte("{}")}}, []store.NewEvent{{Namespace: "fixture"}}))
	assertError(t, f.local.RecordQAVerdict(task, verdict), store.ErrCorrupt)
}

func TestPRIntakeRejectsInvalidDataWithoutChangingLatest(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	first := PRSource{Subject: intakeSubject(17), Context: scm.PullContext{Title: string([]byte{0xff}), Body: "Original"}}
	_, err := local.IntakeExternalReview(t.Context(), owner, first)
	assertError(t, err, ErrInvalid)
	first.Context.Title = "Verified title"
	old, err := local.IntakeExternalReview(t.Context(), owner, first)
	require(t, err)
	future := NewLocal(db, func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) })
	next := first
	next.Context.Body = "New provider body"
	_, err = future.IntakeExternalReview(t.Context(), owner, next)
	assertError(t, err, ErrInvalid)
	latest, err := local.IntakeExternalReview(t.Context(), owner, next)
	require(t, err)
	_, err = future.IntakeExternalReview(t.Context(), owner, first)
	assertError(t, err, ErrInvalid)
	_, gaps, err := local.ExternalReviewSource(old.Task, first.Subject)
	require(t, err)
	if len(gaps) != 1 || !strings.Contains(gaps[0], latest.Current.ID) {
		t.Fatalf("failed mutation changed the latest provider source: %v", gaps)
	}
}

func TestPRIntakeRejectsAmbiguousAndUnboundedPersistedRecords(t *testing.T) {
	local, db := backendFixture(t)
	owner := projectID(1)
	createProject(t, local, owner)
	source := PRSource{Subject: intakeSubject(7), Context: scm.PullContext{Title: "Outside contribution", Body: "Scope"}}
	record, err := local.IntakeExternalReview(t.Context(), owner, source)
	require(t, err)
	linkNamespace, sourceNamespace := intakeNamespace(owner), intakeSourceNamespace(owner)
	rawLink, err := db.Get(linkNamespace, "7")
	require(t, err)
	rawSource, err := db.Get(sourceNamespace, record.Current.ID)
	require(t, err)
	for _, fault := range []struct {
		namespace, key  string
		original, wrong []byte
	}{
		{linkNamespace, "7", rawLink, bytes.Replace(rawLink, []byte(`"snapshot"`), []byte(`"Snapshot"`), 1)},
		{linkNamespace, "7", rawLink, append([]byte(`{"pull_id":1,`), rawLink[1:]...)},
		{linkNamespace, "7", rawLink, append([]byte(`{"unexpected":true,`), rawLink[1:]...)},
		{sourceNamespace, record.Current.ID, rawSource, bytes.Replace(rawSource, []byte(`"context"`), []byte(`"Context"`), 1)},
		{sourceNamespace, record.Current.ID, rawSource, append([]byte(`{"context":{},`), rawSource[1:]...)},
		{sourceNamespace, record.Current.ID, rawSource, append([]byte(`{"unexpected":true,`), rawSource[1:]...)},
	} {
		if bytes.Equal(fault.original, fault.wrong) {
			t.Fatal("the malformed-record fixture did not alter the stored record")
		}
		require(t, db.Write([]store.Change{{Namespace: fault.namespace, Key: fault.key, Value: fault.wrong}}, []store.NewEvent{{Namespace: "fixture"}}))
		_, err = local.IntakeExternalReview(t.Context(), owner, source)
		assertError(t, err, store.ErrCorrupt)
		require(t, db.Write([]store.Change{{Namespace: fault.namespace, Key: fault.key, Value: fault.original}}, []store.NewEvent{{Namespace: "fixture"}}))
	}
	oversize := record.Current
	oversize.Context.Body = strings.Repeat("x", scm.PullContextBodyBytes+1)
	oversize.ID = oversize.PRSource.key()
	payload, err := json.Marshal(oversize)
	require(t, err)
	_, err = decodeIntakeSource(sourceNamespace, oversize.ID, payload)
	assertError(t, err, store.ErrCorrupt)
	linked, err := local.IntakeExternalReview(t.Context(), owner, source)
	require(t, err)
	assertEqual(t, linked.Current, record.Current)
}
