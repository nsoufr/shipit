package tracking

import (
	json "encoding/json/v2"
	"strings"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const investigationNamespace = "execution.investigations"

type InvestigationSpec struct {
	Route     config.Route `json:"route"`
	CommonDir string       `json:"common_dir"`
	Commit    string       `json:"commit"`
}

type Investigation struct {
	ProjectID project.ID `json:"project_id"`
	RunID     RunID      `json:"run_id"`
	InvestigationSpec
	Outcome            InvestigationOutcome `json:"outcome,omitempty"`
	TransitionRevision uint64               `json:"transition_revision,omitempty"`
	RetryVersion       uint64               `json:"retry_version,omitempty"`
}

type InvestigationOutcome string

const (
	InvestigationHandoff     InvestigationOutcome = "handoff"
	InvestigationFailed      InvestigationOutcome = "failed"
	InvestigationInterrupted InvestigationOutcome = "interrupted"
	InvestigationDeferred    InvestigationOutcome = "deferred"
	InvestigationSuperseded  InvestigationOutcome = "superseded"
)

func investigationPhase(phase Phase) bool { return phase == PhaseBacklog || phase == PhaseShaping }

func (spec InvestigationSpec) valid(owner project.ID) bool {
	identity := project.Identity{ID: owner, CommonDir: spec.CommonDir}
	return identity.ValidReference() && ValidResourceCommit(spec.Commit) &&
		(spec.Route.Harness == config.Codex || spec.Route.Harness == config.ClaudeCode) &&
		strings.IndexByte(spec.Route.Model, 0) == -1
}

func (spec InvestigationSpec) adapter() string {
	if spec.Route.Harness == config.Codex {
		return "codex"
	}
	return "claude"
}

func decodeInvestigation(_ string, key string, value []byte) (Investigation, error) {
	var row Investigation
	if json.Unmarshal(value, &row, json.RejectUnknownMembers(true)) != nil ||
		!row.RunID.Valid() || string(row.RunID) != key || !row.InvestigationSpec.valid(row.ProjectID) ||
		row.RetryVersion != 0 && !row.recoverable() ||
		row.TransitionRevision != 0 && (row.Outcome == "" || row.Outcome == InvestigationDeferred) {
		return Investigation{}, store.ErrCorrupt
	}
	switch row.Outcome {
	case "", InvestigationHandoff, InvestigationFailed, InvestigationInterrupted, InvestigationDeferred, InvestigationSuperseded:
		return row, nil
	default:
		return Investigation{}, store.ErrCorrupt
	}
}

func (row Investigation) recoverable() bool {
	return row.Outcome == InvestigationFailed || row.Outcome == InvestigationSuperseded
}

func readInvestigation(db recordGetter, owner project.ID, id RunID) (Investigation, error) {
	row, _, err := read(db, investigationNamespace, string(id), decodeInvestigation)
	if err == nil && row.ProjectID != owner {
		return Investigation{}, store.ErrCorrupt
	}
	return row, err
}

func readInvestigationFailure(db recordGetter, task Task, id RunID, reviewedRevision, retryVersion uint64) (Investigation, error) {
	row, _, err := read(db, investigationNamespace, string(id), decodeInvestigation)
	if err != nil {
		return row, err
	}
	run, _, err := read(db, runNamespace(task.ProjectID), string(id), decodeRun)
	if err != nil {
		return row, err
	}
	if retryVersion == 0 {
		retryVersion = row.RetryVersion
	}
	// The archived retry must name the original failed attempt.
	if row.ProjectID != task.ProjectID || !run.Investigation || run.TaskID != task.ID ||
		!row.recoverable() || retryVersion == 0 || run.DecisionVersion != retryVersion-1 ||
		row.TransitionRevision <= run.TaskRevision || row.TransitionRevision > reviewedRevision ||
		row.TransitionRevision-run.TaskRevision < run.investigationFinalDistance() {
		return row, store.ErrCorrupt
	}
	return row, nil
}

func (run Run) investigationFinalDistance() uint64 {
	distance := uint64(1)
	if run.State == RunLaunchIntended {
		distance++
	}
	if run.Phase == PhaseBacklog {
		distance++ // QueueShaping preceded launch or preparation failure.
	}
	return distance
}
