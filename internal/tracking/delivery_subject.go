package tracking

import (
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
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
