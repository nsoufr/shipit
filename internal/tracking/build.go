package tracking

import (
	json "encoding/json/v2"
	"strconv"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
)

const (
	buildNamespace = "execution.builds"
)

type BuildOutcome string

const (
	BuildReady      BuildOutcome = "ready"
	BuildFailed     BuildOutcome = "failed"
	BuildDeferred   BuildOutcome = "deferred"
	BuildSuperseded BuildOutcome = "superseded"
)

type BuildSpec struct {
	Route         config.Route
	Repository    ProjectRepository
	Source        string
	GraphRevision string
	Split         SplitOrigin
	SCM           config.BuildSCM
	BaseSHA       string
	Prior         BuildPull
}

func validBuildOID(value string) bool { return len(value) == 40 && ValidResourceCommit(value) }

type BuildPull struct {
	Number int
	ID     int64
	Branch string
	Head   string
}

func (p BuildPull) valid() bool {
	return p.Number > 0 && p.ID > 0 && scm.ValidBranch(p.Branch) && validBuildOID(p.Head)
}

func (p BuildPull) Revision(repo scm.Repository) PRRevision {
	return PRRevision{Identity: repo.Owner + "/" + repo.Name + "#" + strconv.Itoa(p.Number), Revision: p.Head}
}

type BuildCandidate struct {
	Head   string
	Tree   string
	Report InboxArtifactRef
}

// The candidate commits the one-shot Git dispatch fence. DraftFenced marks
// authorization for the publication journal's one-shot draft POST.
type Build struct {
	BuildSpec
	ProjectID      project.ID
	RunID          RunID
	TaskID         TaskID
	Branch         string
	Candidate      BuildCandidate
	DraftFenced    bool
	BranchObserved bool
	BranchHead     string
	Publication    publication.Result
	CurrentPull    BuildPull
	Outcome        BuildOutcome
	// PublicationRecordedAt is when Shipit recorded this run's verified new
	// draft-PR receipt with its ready outcome. Older receipts have none.
	PublicationRecordedAt time.Time `json:",omitzero"`
}

func (b BuildSpec) adapter() string {
	if b.Route.Harness == config.Codex {
		return "codex"
	}
	return "claude"
}

func buildIndexKey(owner project.ID, task TaskID) string { return string(owner) + "/" + string(task) }

func (b Build) valid() bool {
	if !b.ProjectID.Valid() || !b.RunID.Valid() || !b.TaskID.Valid() || !b.Repository.Valid() ||
		b.Repository.ProjectID != b.ProjectID || !validBuildOID(b.Source) ||
		!project.ID(b.GraphRevision).Valid() || b.Split != (SplitOrigin{}) && !b.Split.Valid() ||
		b.Route.Harness != config.Codex && b.Route.Harness != config.ClaudeCode || !b.SCM.Valid() ||
		!validBuildOID(b.BaseSHA) || b.Branch == b.SCM.BaseBranch {
		return false
	}
	if b.Prior == (BuildPull{}) {
		if b.Branch != "shipit/"+string(b.RunID) {
			return false
		}
	} else if !b.Prior.valid() || b.Branch != b.Prior.Branch {
		return false
	}
	if b.Candidate != (BuildCandidate{}) &&
		(!validBuildOID(b.Candidate.Head) || !validBuildOID(b.Candidate.Tree) ||
			!b.Candidate.Report.ID.Valid() || b.Candidate.Report.Version != 1) {
		return false
	}
	if b.DraftFenced && (b.Candidate == (BuildCandidate{}) || b.Prior != (BuildPull{})) {
		return false
	}
	if b.Publication != (publication.Result{}) && (!b.DraftFenced || b.Publication.ID != string(b.RunID)) {
		return false
	}
	if !b.PublicationRecordedAt.IsZero() && (b.Publication == (publication.Result{}) || b.Prior != (BuildPull{})) {
		return false
	}
	if b.BranchHead != "" && (!b.BranchObserved || !validBuildOID(b.BranchHead)) {
		return false
	}
	if b.CurrentPull != (BuildPull{}) && (!b.CurrentPull.valid() || b.CurrentPull.Branch != b.Branch ||
		b.CurrentPull.Head != b.Candidate.Head) {
		return false
	}
	switch b.Outcome {
	case "", BuildFailed, BuildDeferred, BuildSuperseded:
		return true
	case BuildReady:
		return b.CurrentPull != (BuildPull{}) && b.BranchObserved && b.BranchHead == b.Candidate.Head
	}
	return false
}

func decodeBuild(_ string, key string, data []byte) (Build, error) {
	var row Build
	if json.Unmarshal(data, &row, json.RejectUnknownMembers(true)) != nil || string(row.RunID) != key || !row.valid() {
		return Build{}, store.ErrCorrupt
	}
	return row, nil
}

func readBuild(db recordGetter, owner project.ID, id RunID) (Build, error) {
	row, _, err := read(db, buildNamespace, string(id), decodeBuild)
	if err == nil && row.ProjectID != owner {
		return Build{}, store.ErrCorrupt
	}
	return row, err
}
