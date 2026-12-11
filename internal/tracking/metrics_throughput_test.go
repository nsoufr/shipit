package tracking

import (
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
)

func TestThroughputReadyBuildRecordsPublicationAndMerge(t *testing.T) {
	f := newBuildLedgerFixture(t)
	owner, id := f.task.ProjectID, f.run.ID
	candidate := f.stop(t)
	require(t, f.local.FenceBuildPush(owner, id, candidate))
	require(t, f.local.FenceBuildDraft(owner, id))
	row, err := f.local.GetBuild(owner, id)
	require(t, err)
	repo := f.spec.SCM.Repository
	pull := BuildPull{Number: 41, ID: 4100, Branch: row.Branch, Head: candidate.Head}
	receipt := scm.PublicationReceipt{Pull: scm.PullRequest{Repository: repo, Number: pull.Number}, PullID: pull.ID, ObjectID: pull.ID,
		AuthorID: f.spec.SCM.AuthorID, Head: scm.PublicationRevision{Repository: repo, Branch: pull.Branch, SHA: pull.Head},
		Base: scm.PublicationRevision{Repository: repo, Branch: f.spec.SCM.BaseBranch, SHA: f.spec.BaseSHA}, Evidence: scm.CreatedPublication}
	published := fixtureTime.Add(90 * time.Minute)
	clock := published
	f.local.now = func() time.Time { return clock }
	require(t, f.local.FinishBuild(owner, id, BuildResult{Outcome: BuildReady, Pull: pull, BranchObserved: true, BranchHead: candidate.Head,
		Publication: publication.Result{ID: string(id), Status: publication.Confirmed, Receipt: receipt}}))
	row, err = f.local.GetBuild(owner, id)
	require(t, err)
	assertEqual(t, row.PublicationRecordedAt, published)
	withoutPublication := row
	withoutPublication.Publication = publication.Result{}
	assertEqual(t, withoutPublication.valid(), false)
	repair := withoutPublication
	repair.Prior, repair.DraftFenced = pull, false
	assertEqual(t, repair.valid(), false)
	repair.PublicationRecordedAt = time.Time{}
	assertEqual(t, repair.valid(), true)
	task, err := f.local.GetTask(owner, f.task.ID)
	require(t, err)
	assertEqual(t, task.PR, pull.Revision(repo))

	subject := QAPullSubject{Pull: scm.PullRequest{Repository: repo, Number: pull.Number}, ID: pull.ID,
		Head: receipt.Head, Base: receipt.Base}
	merged := pendingPull(subject)
	merged.State, merged.Merge.Revision, merged.Merge.MergedAt = PRMerged, strings.Repeat("e", 40), published.Add(2*time.Hour)
	clock = published.Add(3 * time.Hour)
	require(t, f.local.RecordPRObservation(t.Context(), task, PRObservation{}, merged, nil))

	observation, err := f.local.GetPRObservation(owner, task.ID)
	require(t, err)
	assertEqual(t, observation.Merge.MergedAt, merged.Merge.MergedAt)
}
