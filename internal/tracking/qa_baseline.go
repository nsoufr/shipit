package tracking

import (
	json "encoding/json/v2"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

const (
	qaCorrectnessNamespace = "execution.qa_correctness"
	qaCorrectnessIndex     = "execution.qa_correctness.latest"
	qaCorrectnessActor     = "Shipit QA correctness"
	qaCorrectnessTitle     = "Independent QA correctness evidence"
	qaBaselineNamespace    = "execution.qa_baselines"
	qaBaselineIndex        = "execution.qa_baselines.latest"
	qaBaselineActor        = "Shipit QA baseline"
	qaBaselineTitle        = "Repository QA baseline evidence"
)

type QABaselineOutcome string

const (
	QABaselineSucceeded   QABaselineOutcome = "succeeded"
	QABaselineFailed      QABaselineOutcome = "failed"
	QABaselineIncomplete  QABaselineOutcome = "incomplete"
	QABaselineSuperseded  QABaselineOutcome = "superseded"
	QABaselineDeferred    QABaselineOutcome = "deferred"
	QACorrectnessPass     QABaselineOutcome = "pass"
	QACorrectnessFindings QABaselineOutcome = "findings"
)

// QAPullSubject pins both sides of the upstream PR, including a fork's identity.
type QAPullSubject struct {
	Pull scm.PullRequest
	ID   int64
	Head scm.PublicationRevision
	Base scm.PublicationRevision
}

func (p QAPullSubject) revision() PRRevision {
	return (BuildPull{Number: p.Pull.Number, Head: p.Head.SHA}).Revision(p.Pull.Repository)
}

func (p QAPullSubject) valid() bool {
	sameName := p.Head.Repository.Owner == p.Base.Repository.Owner && p.Head.Repository.Name == p.Base.Repository.Name
	return p.Pull.Number > 0 && p.ID > 0 && p.Pull.Repository == p.Base.Repository &&
		p.Base.Repository.ValidPublicationRepository() && p.Head.Repository.ValidPublicationRepository() &&
		sameName == (p.Head.Repository.ID == p.Base.Repository.ID) &&
		scm.ValidBranch(p.Head.Branch) && scm.ValidBranch(p.Base.Branch) &&
		validBuildOID(p.Head.SHA) && validBuildOID(p.Base.SHA)
}

type QABaselineSpec struct {
	Route           config.Route
	Repository      ProjectRepository
	Subject         QAPullSubject
	Plan            PlanVersion
	Split           SplitOrigin
	DecisionVersion uint64
	PRHeadRevision  uint64            `json:"pr_head_revision,omitempty"`
	BaselineRun     RunID             `json:"baseline_run,omitempty"`
	BaselineReport  InboxArtifactRef  `json:"baseline_report,omitzero"`
	Specialized     QASpecializedSpec `json:"specialized,omitzero"`
}

func (s QABaselineSpec) correctness() bool { return s.BaselineRun != "" && s.Specialized.Kind == "" }

func (s QABaselineSpec) runningStage() bool { return s.BaselineRun != "" }

func (s QABaselineSpec) namespace() string {
	if s.Specialized.Kind != "" {
		return s.Specialized.Kind.namespace()
	}
	if s.correctness() {
		return qaCorrectnessNamespace
	}
	return qaBaselineNamespace
}

func (s QABaselineSpec) adapter() string {
	return (BuildSpec{Route: s.Route}).adapter()
}

type QABaseline struct {
	QABaselineSpec
	ProjectID      project.ID
	TaskID         TaskID
	RunID          RunID
	Outcome        QABaselineOutcome
	Report         InboxArtifactRef
	RequiredFacets QAFacets `json:",omitempty"`
}

func (b QABaseline) valid() bool {
	if !b.ProjectID.Valid() || !b.TaskID.Valid() || !b.RunID.Valid() || !b.Repository.Valid() ||
		b.Repository.ProjectID != b.ProjectID || !b.Subject.valid() || !b.Plan.Valid() ||
		b.Split != (SplitOrigin{}) && !b.Split.Valid() ||
		b.Route.Harness != config.Codex && b.Route.Harness != config.ClaudeCode ||
		b.Report != (InboxArtifactRef{}) && (!b.Report.ID.Valid() || b.Report.Version != 1) {
		return false
	}
	if b.Specialized.Kind != "" {
		if !b.Specialized.valid(b.RunID) || !b.runningStage() || b.BaselineRun == b.Specialized.Correctness.Run ||
			b.BaselineRun == b.Specialized.Applicability.Run || b.BaselineRun == b.Specialized.UIPlan.Run ||
			b.Specialized.Kind != QAApplicability && b.RequiredFacets != 0 ||
			b.RequiredFacets & ^(QAFacetUI|QAFacetAPI|QAFacetBackground) != 0 ||
			b.RequiredFacets != 0 && b.Outcome != QACorrectnessPass ||
			b.Specialized.Kind == QAApplicability && b.Outcome == QACorrectnessFindings ||
			b.Specialized.Kind == QAUIPlan && b.Outcome == QACorrectnessFindings {
			return false
		}
	} else if b.Specialized != (QASpecializedSpec{}) || b.RequiredFacets != 0 {
		return false
	}
	if b.runningStage() {
		if !b.BaselineRun.Valid() || b.BaselineRun == b.RunID || !b.BaselineReport.ID.Valid() || b.BaselineReport.Version != 1 {
			return false
		}
		switch b.Outcome {
		case QACorrectnessPass, QACorrectnessFindings:
			return b.Report != (InboxArtifactRef{})
		case QABaselineSucceeded, QABaselineFailed:
			return false
		}
	} else if b.BaselineReport != (InboxArtifactRef{}) {
		return false
	}
	switch b.Outcome {
	case "", QABaselineDeferred:
		return b.Report == (InboxArtifactRef{})
	case QABaselineFailed, QABaselineIncomplete, QABaselineSuperseded:
		return true
	case QABaselineSucceeded:
		return b.Report != (InboxArtifactRef{})
	}
	return false
}

func decodeQABaseline(namespace string, key string, raw []byte) (QABaseline, error) {
	var row QABaseline
	if json.Unmarshal(raw, &row, json.RejectUnknownMembers(true)) != nil || string(row.RunID) != key || !row.valid() || row.namespace() != namespace {
		return QABaseline{}, store.ErrCorrupt
	}
	return row, nil
}

func readQABaseline(db recordGetter, owner project.ID, run RunID) (QABaseline, error) {
	return readQAStage(db, owner, run, false)
}

func readQAStage(db recordGetter, owner project.ID, run RunID, correctness bool) (QABaseline, error) {
	namespace := qaBaselineNamespace
	if correctness {
		namespace = qaCorrectnessNamespace
	}
	return readQARow(db, owner, run, namespace)
}

func readRunQAStage(db recordGetter, run Run) (QABaseline, error) {
	if run.QASpecialized != "" {
		return readQARow(db, run.ProjectID, run.ID, run.QASpecialized.namespace())
	}
	return readQAStage(db, run.ProjectID, run.ID, run.QACorrectness)
}

func readQARow(db recordGetter, owner project.ID, run RunID, namespace string) (QABaseline, error) {
	row, _, err := read(db, namespace, string(run), decodeQABaseline)
	if err == nil && row.ProjectID != owner {
		return QABaseline{}, store.ErrCorrupt
	}
	return row, err
}

type QABaselineResult struct {
	Outcome        QABaselineOutcome
	Report         InboxArtifactRef
	Message        string
	RequiredFacets QAFacets
}
