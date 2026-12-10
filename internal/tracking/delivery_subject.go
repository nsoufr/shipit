package tracking

import (
	"strconv"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

type DeliverySubject struct {
	Provider       string          `json:"provider"`
	Owner          project.ID      `json:"project_id"`
	Task           TaskID          `json:"task_id"`
	Pull           scm.PullRequest `json:"pull"`
	PullID         int64           `json:"pull_id"`
	Head           string          `json:"head"`
	HeadGeneration uint64          `json:"head_generation"`
	Decision       uint64          `json:"decision_version"`
	MergedRevision string          `json:"expected_merged_revision"`
}

func (s DeliverySubject) valid() bool {
	return s.Provider != "" && s.Owner.Valid() && s.Task.Valid() && s.Pull.Repository.ValidPublicationRepository() &&
		s.Pull.Number > 0 && s.PullID > 0 && validBuildOID(s.Head) && validBuildOID(s.MergedRevision)
}

func readDeliverySubject(view recordGetter, task Task, pull scm.PullRequest) (DeliverySubject, error) {
	if task.halted() || task.PR.Identity != (BuildPull{Number: pull.Number}).Revision(pull.Repository).Identity {
		return DeliverySubject{}, nil
	}
	observed, err := readPRObservation(view, task.ProjectID, task.ID)
	if err != nil {
		return DeliverySubject{}, err
	}
	merge, err := readMerge(view, task.ProjectID, pull)
	if err != nil {
		return DeliverySubject{}, err
	}
	if merge.ConflictingEvidence() || observed.PullID != 0 && (observed.Pull != pull || merge.PullID != 0 && observed.PullID != merge.PullID) {
		return DeliverySubject{}, nil
	}
	s := DeliverySubject{Owner: task.ProjectID, Task: task.ID, Pull: pull, Head: task.PR.Revision,
		HeadGeneration: task.PRHeadRevision, Decision: task.DecisionVersion}
	head := observed.MergedHead
	if observed.State == PRMerged {
		head = observed.Head
	}
	if observed.Merge.Revision != "" && head == s.Head {
		s.Provider, s.PullID, s.MergedRevision = "github", observed.PullID, observed.Merge.Revision
	}
	if merge.Merged() && merge.Head == s.Head && (merge.TaskID == "" || merge.TaskID == task.ID) {
		revision := merge.ResultRevision
		if merge.Observation.Revision != "" {
			revision = merge.Observation.Revision
		}
		if observed.Merge.Revision != "" && observed.Merge.Revision != revision {
			return DeliverySubject{}, nil
		}
		s.Provider, s.PullID, s.MergedRevision = merge.Scope.Provider, merge.PullID, revision
	}
	if s.MergedRevision == "" {
		return DeliverySubject{}, nil
	}
	return s, nil
}

func currentDeliveryProbe(view recordGetter, owner project.ID) (ProbeVersion, ProbeCandidate, error) {
	head, err := readProbeHead(view, owner)
	if err != nil || head.Version == 0 {
		return ProbeVersion{}, ProbeCandidate{}, err
	}
	version, run, err := readProbeVersionRun(view, owner, strconv.FormatUint(head.Version, 10))
	if err != nil {
		return ProbeVersion{}, ProbeCandidate{}, err
	}
	if version == nil {
		return ProbeVersion{}, ProbeCandidate{}, store.ErrCorrupt
	}
	return *version, *run.Candidate, nil
}
