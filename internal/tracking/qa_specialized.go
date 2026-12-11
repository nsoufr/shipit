package tracking

import (
	"errors"
)

// QASpecializedKind is one of the finite post-correctness QA procedures.
type QASpecializedKind string

const (
	QAApplicability QASpecializedKind = "applicability"
	QAUIPlan        QASpecializedKind = "ui_plan"
	QAUIExecute     QASpecializedKind = "ui_execute"
	QAAPI           QASpecializedKind = "api"
	QABackground    QASpecializedKind = "background"
)

var specializedQAOrder = [...]QASpecializedKind{QAApplicability, QAUIPlan, QAUIExecute, QAAPI, QABackground}

func (k QASpecializedKind) valid() bool {
	switch k {
	case QAApplicability, QAUIPlan, QAUIExecute, QAAPI, QABackground:
		return true
	}
	return false
}

func (k QASpecializedKind) namespace() string { return "execution.qa_" + string(k) }

// QAFacets records which procedures a successful applicability report requires.
type QAFacets uint8

const (
	QAFacetUI QAFacets = 1 << iota
	QAFacetAPI
	QAFacetBackground
)

func (k QASpecializedKind) required(facets QAFacets) bool {
	switch k {
	case QAUIPlan, QAUIExecute:
		return facets&QAFacetUI != 0
	case QAAPI:
		return facets&QAFacetAPI != 0
	case QABackground:
		return facets&QAFacetBackground != 0
	default:
		return true
	}
}

// QAStageRef binds an immutable normalized report to its producing run.
type QAStageRef struct {
	Run    RunID
	Report InboxArtifactRef
}

func (r QAStageRef) valid() bool {
	return r.Run.Valid() && r.Report.ID.Valid() && r.Report.Version == 1
}

func (b QABaseline) stageRef() QAStageRef { return QAStageRef{Run: b.RunID, Report: b.Report} }

type QASpecializedSpec struct {
	Kind          QASpecializedKind
	Correctness   QAStageRef
	Applicability QAStageRef `json:",omitzero"`
	UIPlan        QAStageRef `json:",omitzero"`
}

func (s QASpecializedSpec) valid(run RunID) bool {
	return s.Kind.valid() && s.Correctness.valid() && s.Correctness.Run != run &&
		(s.Kind == QAApplicability && s.Applicability == (QAStageRef{}) ||
			s.Kind != QAApplicability && s.Applicability.valid() && s.Applicability.Run != run && s.Applicability.Run != s.Correctness.Run) &&
		(s.Kind != QAUIExecute && s.UIPlan == (QAStageRef{}) || s.Kind == QAUIExecute && s.UIPlan.valid() &&
			s.UIPlan.Run != run && s.UIPlan.Run != s.Correctness.Run && s.UIPlan.Run != s.Applicability.Run)
}

func (b QABaseline) usesSpecializedDependency(dependency QABaseline, ref QAStageRef) bool {
	return dependency.Outcome == QACorrectnessPass && dependency.stageRef() == ref &&
		dependency.ProjectID == b.ProjectID && dependency.TaskID == b.TaskID && dependency.Repository == b.Repository &&
		dependency.Subject == b.Subject && dependency.Plan == b.Plan && dependency.Split == b.Split &&
		dependency.DecisionVersion == b.DecisionVersion && dependency.PRHeadRevision == b.PRHeadRevision && dependency.BaselineRun == b.BaselineRun &&
		dependency.BaselineReport == b.BaselineReport
}

func checkSpecializedDependencies(db recordGetter, subject QABaseline) error {
	spec := subject.Specialized
	for _, dependency := range []struct {
		namespace string
		ref       QAStageRef
	}{
		{qaCorrectnessNamespace, spec.Correctness},
		{QAApplicability.namespace(), spec.Applicability},
		{QAUIPlan.namespace(), spec.UIPlan},
	} {
		if dependency.ref == (QAStageRef{}) {
			continue
		}
		row, err := readQARow(db, subject.ProjectID, dependency.ref.Run, dependency.namespace)
		if err != nil || !subject.usesSpecializedDependency(row, dependency.ref) {
			return errors.Join(ErrConflict, err)
		}
		if row.Specialized.Kind != "" && row.Specialized.Correctness != spec.Correctness ||
			row.Specialized.Kind == QAApplicability && !spec.Kind.required(row.RequiredFacets) ||
			row.Specialized.Kind == QAUIPlan && row.Specialized.Applicability != spec.Applicability {
			return ErrConflict
		}
	}
	return nil
}
