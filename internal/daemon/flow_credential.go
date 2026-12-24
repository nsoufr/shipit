package daemon

import (
	"crypto/rand"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"sync"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// FlowLeaseEnv identifies the temporary, scoped identity handed to flow processes.
const FlowLeaseEnv = "SHIPIT_FLOW_CREDENTIAL"

const codeFlowDenied errorCode = "flow_credential_denied"

var ErrFlowCredential = errors.New("operation is outside the Shipit flow credential's scope")

type flowRole int

const (
	flowAgent flowRole = iota + 1
	flowScript
	flowWatcher
)

type flowGrant struct {
	role  flowRole
	owner project.ID
	phase string
	task  tracking.TaskID
	run   tracking.RunID
}

type flowCredentials struct{ active sync.Map }

func (c *flowCredentials) issue(grant flowGrant) (string, func()) {
	var entropy [32]byte
	rand.Read(entropy[:])
	key := hex.EncodeToString(entropy[:])
	c.active.Store(key, grant)
	return key, func() { c.active.Delete(key) }
}

func (c *flowCredentials) allows(req *request) bool {
	value, found := c.active.Load(req.Credential)
	if !found {
		return false
	}
	grant := value.(flowGrant)
	var subject struct {
		ProjectID project.ID      `json:"project_id"`
		TaskID    tracking.TaskID `json:"task_id"`
		RunID     tracking.RunID  `json:"run_id"`
		Phase     string          `json:"phase"`
	}
	if json.Unmarshal(req.Params, &subject) != nil || subject.ProjectID != grant.owner {
		return false
	}
	switch req.Method {
	case taskGet, cardMove, cardReport,
		artifactGetVersion, artifactList, artifactListVersions, artifactExport,
		decisionGet, decisionList, commentGet, commentList:
		req.flowRun = grant.run
		return (grant.role == flowAgent || grant.role == flowWatcher) && grant.task != "" && grant.task == subject.TaskID &&
			(subject.RunID == "" || subject.RunID == grant.run)
	case taskUpdate:
		// The run may only link the pull request of its own card, which
		// tracking.LinkRunPR enforces against the current card.
		req.flowRun = grant.run
		return grant.role == flowAgent && grant.run != "" && grant.task != "" && grant.task == subject.TaskID &&
			(subject.RunID == "" || subject.RunID == grant.run)
	case taskCreate, inboxCreate:
		return grant.role == flowAgent
	case phaseRunMethod:
		return grant.role == flowScript && subject.Phase == grant.phase
	default:
		return false
	}
}
