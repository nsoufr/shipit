package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestProbeHistoryCLI(t *testing.T) {
	f := newCLIFixture(t)
	owner := project.ID(strings.Repeat("b", 64))
	id := tracking.RunID("run_" + strings.Repeat("a", 32))
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	run := tracking.ProbeRun{
		ProjectID: owner, ID: id, State: tracking.ProbeFailed, Reason: "Archived fixture failure.",
		Route: config.Route{Harness: config.Codex, Model: "history-fixture"}, Commit: strings.Repeat("a", 40),
		CreatedAt: at, UpdatedAt: at,
	}
	sessionOK(t, os.Mkdir(f.data, 0700))
	path := filepath.Join(f.data, "shipit.db")
	db, err := store.Open(path)
	sessionOK(t, err)
	_, err = tracking.NewLocal(db, nil).CreateProject(owner, tracking.ProjectDraft{Name: "Archived probes"})
	sessionOK(t, err)
	row, err := json.Marshal(run)
	sessionOK(t, err)
	namespace := "deployment.probe.runs." + string(owner)
	sessionOK(t, db.Write([]store.Change{
		{Namespace: namespace, Key: string(id), Value: row},
		{Namespace: "deployment.probe.heads", Key: string(owner), Value: fmt.Appendf(nil, `{"latest":%q,"active":false,"version":0}`, id)},
	}, []store.NewEvent{{Namespace: "historical-fixture"}}))
	sessionOK(t, db.Close())

	help := f.call(t, "project", "probe-history", "--help")
	if help.code != 0 || !strings.Contains(help.out, "[RUN_ID]") {
		t.Fatalf("probe history help = %+v", help)
	}
	for _, flags := range [][]string{{"bad"}, {string(id), "extra"}, {"--repo", ".", "--project-id", string(owner)}} {
		jsonError(t, f.call(t, append([]string{"--json", "project", "probe-history"}, flags...)...), 2, "invalid_arguments")
	}
	args := []string{"project", "probe-history", "--project-id", string(owner)}
	jsonError(t, f.call(t, append([]string{"--json", "--runtime-dir", "relative"}, args...)...), 1, "unsafe_path")
	jsonError(t, f.call(t, "--json", "project", "probe-history", "--repo", f.root), 1, "project_discovery")
	stop := f.startDaemon(t, "daemon")
	for _, request := range [][]string{args, append(args, string(id))} {
		got := successJSON[tracking.ProbeView](t, f, request...)
		if !reflect.DeepEqual(got.ProbeRun, run) {
			t.Fatalf("probe archive differs: %+v", got)
		}
		human := f.call(t, request...)
		if human.code != 0 || !strings.Contains(human.out, string(id)) || !strings.Contains(human.out, run.Reason) {
			t.Fatalf("probe archive receipt = %+v", human)
		}
	}
	stop(syscall.SIGTERM)
	db, err = store.Open(path)
	sessionOK(t, err)
	defer db.Close()
	persisted, err := db.Get(namespace, string(id))
	sessionOK(t, err)
	if string(persisted) != string(row) {
		t.Fatal("reading probe history changed the stored record")
	}
}

func TestProbeHistoryFormatsRetainedEvidence(t *testing.T) {
	candidate := &tracking.ProbeCandidate{
		Script: "#!/bin/sh\nexit 0\n", Sources: []tracking.ProbeSource{{Path: "release.sh", Blob: strings.Repeat("b", 40)}},
		Syntax: "passed", Protocol: tracking.ProbeProtocol, Services: []string{"api"}, Environments: []string{"fixture"},
		Observations: []string{"Inspected release script"}, Gaps: []string{"network", "api revision", "other"},
		GapRequirements: []tracking.ProbeGapRequirement{
			{Index: 1, Gap: "network", Kind: tracking.ProbeGapRuntimeUntested},
			{Index: 2, Gap: "api revision", Kind: tracking.ProbeGapRequiredTarget, Service: "api", Environment: "fixture"},
		},
	}
	view := tracking.ProbeView{
		ProbeRun: tracking.ProbeRun{Candidate: candidate}, Accepted: &tracking.ProbeVersion{Version: 1},
		Current: &tracking.ProbeVersion{Version: 2},
	}
	text := humanResult(view)
	for _, want := range []string{"accepted as version 1", "Current accepted version 2", "Git blob", "Inspected release script",
		"runtime untested", "requires deployed revision evidence", "unclassified", candidate.Script} {
		if !strings.Contains(text, want) {
			t.Fatalf("archived probe lost %q: %s", want, text)
		}
	}
}
