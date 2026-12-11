package tracking

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

func replaceDecisionRow(t *testing.T, db *store.Store, decision HumanDecision) {
	t.Helper()
	raw, err := json.Marshal(decision)
	require(t, err)
	require(t, db.Write([]store.Change{{
		Namespace: decisionNamespace(decision.ProjectID, decision.TaskID), Key: versionKey(decision.Version), Value: raw,
	}}, []store.NewEvent{{Namespace: "fixture"}}))
}

func TestHistoryRejectsDamagedPlanVersionMetadata(t *testing.T) {
	for _, damage := range []string{"uncommitted version", "missing head", "malformed head", "missing version", "malformed version"} {
		t.Run(damage, func(t *testing.T) {
			local, db, artifacts, owner, task := workflowFixture(t)
			task = shape(t, local, task)
			plan := planArtifact(t, artifacts, task)
			if damage == "uncommitted version" {
				next, err := artifacts.AppendArtifact(owner, task.ID, plan.ArtifactID, ArtifactDraft{Title: "Superseding plan"}, strings.NewReader("Plan v2"))
				require(t, err)
				plan.Version = next.Version
			}
			task, decision := decide(t, local, task, Release, plan)
			change := store.Change{Namespace: artifactVersionNamespace(owner, task.ID, plan.ArtifactID), Key: versionKey(plan.Version)}
			switch damage {
			case "uncommitted version", "missing head", "malformed head":
				change.Namespace = historyNamespace("artifacts", owner, task.ID)
				change.Key = string(plan.ArtifactID)
				change.Value = []byte(versionKey(1))
				change.Delete = damage == "missing head"
				if damage == "malformed head" {
					change.Value = []byte("invalid")
				}
			case "missing version":
				change.Delete = true
			case "malformed version":
				change.Value = []byte("{}")
			}
			require(t, db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
			_, err := local.GetTaskDecision(owner, task.ID, decision.Version)
			assertError(t, err, store.ErrCorrupt)
			_, err = local.ListTaskDecisions(owner, task.ID, PageRequest{})
			assertError(t, err, store.ErrCorrupt)
		})
	}
}
