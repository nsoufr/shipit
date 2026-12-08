package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestDeploymentDeliveryCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	sessionOK(t, os.WriteFile(filepath.Join(repo, "delivery.md"), []byte("fixture controller ships production\n"), 0600))
	gitFixture(t, repo, "add", "--", "delivery.md")
	gitFixture(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "delivery")
	commit := buildFixtureGit(t, repo, "rev-parse", "HEAD")
	for _, dir := range []string{f.data, f.config} {
		sessionOK(t, os.Mkdir(dir, 0700))
	}
	settings := fmt.Sprintf(`{"version":1,"roles":{"deployment-probe":{"harness":"codex","model":"probe-fixture"}},
		"projects":{%q:{"build_scm":{"repository":{"owner":"fixture","name":"delivery","id":24},"author_id":71,"base_branch":"main","token_env":"SHIPIT_BUILD_TOKEN_UNUSED_FIXTURE"}}}}`, owner.ID)
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"), []byte(settings), 0600))
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(owner.ID, tracking.ProjectDraft{Name: "Delivery"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(owner)
	sessionOK(t, err)
	_, err = local.EnableProjectExecution(owner.ID, 0, "fixture")
	sessionOK(t, err)
	parent, err := local.CreateTask(owner.ID, tracking.NewTask{Title: "Delivery parent"})
	sessionOK(t, err)
	seed := func(number int) tracking.Task {
		t.Helper()
		task, err := local.CreateExternalReview(owner.ID, tracking.NewTask{Title: "Observed change"},
			tracking.PRRevision{Identity: fmt.Sprintf("fixture/delivery#%d", number), Revision: commit})
		sessionOK(t, err)
		pull := scm.PullRequest{Repository: scm.Repository{Owner: "fixture", Name: "delivery", ID: 24}, Number: number}
		sessionOK(t, local.RecordPRObservation(t.Context(), task, tracking.PRObservation{}, tracking.PRObservation{
			Pull: pull, PullID: int64(40 + number), State: tracking.PRMerged, Head: commit, Base: commit, Merge: tracking.PRMergeReceipt{Revision: commit},
		}, nil))
		return task
	}
	delivered := seed(1)
	unknown := seed(2)
	apiOnly := seed(3)
	sessionOK(t, local.AttachTask(owner.ID, delivered.ID, parent.ID))
	sessionOK(t, db.Close())
	script := fmt.Sprintf(`#!/bin/sh
read -r input
case "$input" in
*'"id":"41","number":1'*'"gap_requirements":['*'"service":"worker","environment":"production"'*) printf '%%s\n' '{"state":"deployed","deployment_id":"delivery-1","deployed_revision":"%s","evidence":["rollout succeeded"],"gap_resolutions":[{"index":2,"service":"worker","environment":"production","deployed_revision":"%s","evidence":["worker rollout succeeded"]}]}' ;;
*'"id":"43","number":3'*) printf '%%s\n' '{"state":"deployed","deployment_id":"api-only","deployed_revision":"%s","evidence":["controller only"]}' ;;
*) printf '%%s\n' '{"state":"deployed","deployment_id":"unproven","deployed_revision":"%s","evidence":["other revision"]}' ;;
esac
`, commit, commit, commit, strings.Repeat("a", 40))
	const caveat = "Live credentials are untested before probe acceptance."
	const workerGap = "Worker rollout evidence remains to be observed."
	answer, err := json.Marshal(map[string]any{"revision": commit, "script": script, "sources": []string{"delivery.md"},
		"services": []string{"fixture"}, "environments": []string{"production"},
		"observations": []string{"repository defines production rollout"}, "gaps": []string{caveat, workerGap},
		"gap_requirements": []tracking.ProbeGapRequirement{
			{Index: 1, Gap: caveat, Kind: tracking.ProbeGapRuntimeUntested},
			{Index: 2, Gap: workerGap, Kind: tracking.ProbeGapRequiredTarget, Service: "worker", Environment: "production"},
		}})
	sessionOK(t, err)
	bin, _ := probeCLIFixtureProvider(t, f, string(answer))
	cmd := f.command(t, "daemon")
	cmd.Env = append(cmd.Env, "PATH="+bin+":"+os.Getenv("PATH"), "SHIPIT_BUILD_TOKEN_UNUSED_FIXTURE=")
	stop := startCLIDaemon(t, cmd, f.run)
	defer stop(syscall.SIGTERM)
	client := daemon.Client{RuntimeDir: f.run}
	run := successJSON[tracking.ProbeView](t, f, "project", "probe", "investigate", "--repo", repo)
	awaitProbeCLI(t, client, owner.ID, run.ID, tracking.ProbeReady)
	shown, err := client.Probe(t.Context(), "show", owner.ID, run.ID, "")
	sessionOK(t, err)
	successJSON[tracking.ProbeView](t, f, "project", "probe", "accept", "--repo", repo, string(run.ID), shown.Token)
	await := func(task tracking.Task, want tracking.DeliveryState) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			current, err := client.GetTask(t.Context(), owner.ID, task.ID)
			sessionOK(t, err)
			if current.Delivery.State == want {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("task %s never reached %s", task.ID, want)
	}
	await(delivered, tracking.DeliveryDeployed)
	await(unknown, tracking.DeliveryUnknown)
	await(apiOnly, tracking.DeliveryUnknown)
	result := successJSON[tracking.Task](t, f, "task", "get", "--repo", repo, "--task-id", string(delivered.ID))
	if result.Delivery.DeploymentID != "delivery-1" || result.Delivery.Revision != commit ||
		result.Delivery.TimeSource != "first_confirmed_observation" || result.Phase != tracking.PhaseQA {
		t.Fatalf("CLI lost delivery or changed QA history: %+v", result)
	}
	page := f.call(t, "task", "list", "--repo", repo)
	for _, evidence := range []string{"All implementation children delivered", "delivery-1", "rollout succeeded", "different-revision-inclusion-unverified", "deployment-gaps-unresolved"} {
		if page.code != 0 || !strings.Contains(page.out, evidence) {
			t.Fatalf("CLI list missing %q: %+v", evidence, page)
		}
	}
}
