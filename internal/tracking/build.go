package tracking

import (
	json "encoding/json/v2"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
)

const (
	buildNamespace       = "execution.builds"
	buildLatestNamespace = "execution.builds.latest"
	buildActor           = "Shipit Build"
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

func newBuild(run Run, spec BuildSpec) Build {
	branch := "shipit/" + string(run.ID)
	if spec.Prior != (BuildPull{}) {
		branch = spec.Prior.Branch
	}
	return Build{BuildSpec: spec, ProjectID: run.ProjectID, RunID: run.ID, TaskID: run.TaskID, Branch: branch}
}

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

func (l *Local) GetBuild(owner project.ID, id RunID) (Build, error) {
	return readBuild(l.db, owner, id)
}

func (l *Local) ListBuilds(page PageRequest) (Page[Build], error) {
	return list(l.db, buildNamespace, page, func(key string) bool { return RunID(key).Valid() }, decodeBuild)
}

func readLatestBuild(db recordGetter, task Task) (Build, error) {
	data, err := db.Get(buildLatestNamespace, buildIndexKey(task.ProjectID, task.ID))
	if err != nil || data == nil {
		return Build{}, err
	}
	row, err := readBuild(db, task.ProjectID, RunID(data))
	if err != nil || row.TaskID != task.ID {
		return Build{}, store.ErrCorrupt
	}
	return row, nil
}

// BuildPrior selects a proven owned PR or holds an uncertain push or draft.
func (l *Local) BuildPrior(task Task, binding config.BuildSCM) (BuildPull, error) {
	return buildPrior(l.db, task, binding)
}

func buildPrior(db recordGetter, task Task, binding config.BuildSCM) (BuildPull, error) {
	prior, err := readLatestBuild(db, task)
	if err != nil {
		return BuildPull{}, err
	}
	if prior.RunID == "" || prior.Candidate == (BuildCandidate{}) && prior.Prior == (BuildPull{}) {
		if task.PR != (PRRevision{}) {
			return BuildPull{}, ErrConflict
		}
		return BuildPull{}, nil
	}
	pull := prior.CurrentPull
	if pull == (BuildPull{}) && prior.Candidate == (BuildCandidate{}) {
		pull = prior.Prior
	}
	if prior.Outcome == "" || pull == (BuildPull{}) || prior.SCM.Repository != binding.Repository ||
		prior.SCM.BaseBranch != binding.BaseBranch || pull.Revision(binding.Repository).Identity != task.PR.Identity ||
		!validBuildOID(task.PR.Revision) {
		return BuildPull{}, ErrConflict
	}
	pull.Head = task.PR.Revision
	return pull, nil
}

func (l *Local) BindBuild(claim Reservation, spec BuildSpec) (Run, error) {
	return l.bindRun(claim.ProjectID, claim.ID, claim.Revision, nil, &spec, nil)
}

func bindBuild(db *eligibilityRecords, run Run, task Task, spec BuildSpec) ([]store.Change, store.NewEvent, error) {
	row := newBuild(run, spec)
	decision, err := checkBuildAuthorization(db, task)
	if err != nil || !row.valid() || task.Phase != PhaseBuild || decision.Handoff == nil ||
		decision.Handoff.Repository != row.Repository || decision.Handoff.SourceCommit != row.Source ||
		decision.Handoff.GraphRevision != row.GraphRevision || task.Split != row.Split {
		return nil, store.NewEvent{}, errors.Join(ErrConflict, err)
	}
	prior, err := buildPrior(db, task, row.SCM)
	if err != nil || prior != row.Prior {
		return nil, store.NewEvent{}, errors.Join(ErrConflict, err)
	}
	change, event, err := buildWrite(row)
	db.conditions = append(db.conditions, store.Condition{Namespace: buildNamespace, Key: string(run.ID)})
	index := store.Change{Namespace: buildLatestNamespace, Key: buildIndexKey(task.ProjectID, task.ID), Value: []byte(run.ID)}
	return []store.Change{change, index}, event, err
}

func buildWrite(row Build) (store.Change, store.NewEvent, error) {
	if !row.valid() {
		return store.Change{}, store.NewEvent{}, ErrInvalid
	}
	value, err := json.Marshal(row)
	return store.Change{Namespace: buildNamespace, Key: string(row.RunID), Value: value},
		store.NewEvent{Namespace: buildNamespace, Data: value}, err
}

func (l *Local) buildTaskWrite(task Task, steps []WorkflowStep, pr PRRevision) (store.Change, []store.NewEvent, error) {
	if task.Revision > math.MaxUint64-uint64(len(steps)) {
		return store.Change{}, nil, ErrConflict
	}
	var events []store.NewEvent
	for _, step := range steps {
		event := workflowAudit(task, "workflow."+string(step))
		task = workflowStepResult(task, step, workflowSteps[step].to, pr)
		task.Revision++
		task.UpdatedAt = l.updatedAt(task.UpdatedAt)
		event.Revision, event.At, event.Phase, event.Status, event.PR = task.Revision, task.UpdatedAt, task.Phase, task.Status, task.PR
		audit, err := json.Marshal(event)
		if err != nil {
			return store.Change{}, nil, err
		}
		events = append(events, store.NewEvent{Namespace: auditNamespace, Data: audit})
	}
	value, err := json.Marshal(task)
	return store.Change{Namespace: taskNamespace(task.ProjectID), Key: string(task.ID), Value: value}, events, err
}
