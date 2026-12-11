package tracking

import (
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func fixtureProbeCandidate(script string) *ProbeCandidate {
	return &ProbeCandidate{
		Script: script, Sources: []ProbeSource{{"delivery.md", strings.Repeat("c", 40)}},
		Services: []string{"service"}, Environments: []string{"production"},
		Observations: []string{"Pinned source names deployment service"}, Gaps: []string{"Credentials unverified"},
		GapRequirements: []ProbeGapRequirement{{Index: 1, Gap: "Credentials unverified", Kind: ProbeGapRuntimeUntested}},
		Syntax:          "passed", Protocol: ProbeProtocol,
	}
}

func TestArchivedProbeReadRejectsDamagedRecordLinks(t *testing.T) {
	for _, scenario := range []string{
		"unknown project", "invalid selector", "no archived run", "unknown run",
		"damaged head", "damaged run", "mismatched activity", "missing current acceptance",
		"damaged version", "missing accepted run", "acceptance beyond head",
	} {
		t.Run(scenario, func(t *testing.T) {
			f := openLegacyHistory(t)
			owner, id := f.Probe.ProjectID, f.Probe.ID
			runNamespace := probeRuns + string(owner)
			versionNamespace := probeVersions + string(owner)
			want := error(store.ErrCorrupt)
			switch scenario {
			case "unknown project":
				owner, want = project.ID(strings.Repeat("f", 64)), ErrNotFound
			case "invalid selector":
				id, want = "invalid", ErrInvalid
			case "no archived run":
				damageDeliveryFixture(t, f.db, probeHeads, string(owner), nil)
				id, want = "", ErrNotFound
			case "unknown run":
				id, want = RunID("run_"+strings.Repeat("f", 32)), ErrNotFound
			case "damaged head":
				damageDeliveryFixture(t, f.db, probeHeads, string(owner), []byte(`{"latest":"invalid"}`))
			case "damaged run":
				run := f.Probe.ProbeRun
				run.Digest = strings.Repeat("f", 64)
				damageDeliveryFixture(t, f.db, runNamespace, string(id), tadRaw(t, run))
			case "mismatched activity":
				head := probeHead{Latest: id, Active: true, Version: f.Probe.Accepted.Version}
				damageDeliveryFixture(t, f.db, probeHeads, string(owner), tadRaw(t, head))
			case "missing current acceptance":
				damageDeliveryFixture(t, f.db, versionNamespace, "1", nil)
			case "damaged version":
				version := *f.Probe.Accepted
				version.Version = 3
				damageDeliveryFixture(t, f.db, versionNamespace, "1", tadRaw(t, version))
			case "missing accepted run":
				version := *f.Probe.Accepted
				version.RunID = RunID("run_" + strings.Repeat("f", 32))
				damageDeliveryFixture(t, f.db, versionNamespace, "1", tadRaw(t, version))
			case "acceptance beyond head":
				version := *f.Probe.Accepted
				version.Version = 2
				damageDeliveryFixture(t, f.db, versionNamespace, string(id), tadRaw(t, version))
			}
			_, err := f.local.ShowProbe(owner, id)
			assertError(t, err, want)
		})
	}
}

func TestArchivedProbePreservesPriorAcceptanceAcrossLatestRunStates(t *testing.T) {
	for _, state := range []ProbeState{ProbePrepared, ProbeLaunching, ProbeFailed, ProbeInterrupted, ProbeCanceled, ProbeUncertain, "unsupported"} {
		t.Run(string(state), func(t *testing.T) {
			f := openLegacyHistory(t)
			prior := f.Probe
			run := ProbeRun{ProjectID: prior.ProjectID, ID: RunID("run_" + strings.Repeat("f", 32)),
				Commit: prior.Commit, Route: prior.Route, CreatedAt: prior.UpdatedAt.Add(time.Hour),
				UpdatedAt: prior.UpdatedAt.Add(time.Hour), State: state}
			switch state {
			case ProbeFailed, ProbeInterrupted, ProbeCanceled, ProbeUncertain:
				run.Reason = "Archived synthetic outcome."
			}
			damageDeliveryFixture(t, f.db, probeRuns+string(run.ProjectID), string(run.ID), tadRaw(t, run))
			head := probeHead{Latest: run.ID, Version: prior.Accepted.Version, Active: run.active()}
			damageDeliveryFixture(t, f.db, probeHeads, string(run.ProjectID), tadRaw(t, head))
			got, err := f.local.ShowProbe(run.ProjectID, "")
			if state == "unsupported" {
				assertError(t, err, store.ErrCorrupt)
				return
			}
			require(t, err)
			assertEqual(t, got.ProbeRun, run)
			assertEqual(t, got.Current, prior.Current)
			if got.Accepted != nil {
				t.Fatalf("latest retained attempt acquired an acceptance: %+v", got.Accepted)
			}
			got, err = f.local.ShowProbe(run.ProjectID, prior.ID)
			require(t, err)
			assertEqual(t, got, prior)
		})
	}
}

func TestArchivedProbeValidatesCandidateAndRunMetadata(t *testing.T) {
	f := openLegacyHistory(t)
	for name, damage := range map[string]func(*ProbeRun){
		"invalid route":      func(run *ProbeRun) { run.Route.Harness = "unknown" },
		"unsafe reason":      func(run *ProbeRun) { run.Reason = "note\x1b[2J" },
		"bad source blob":    func(run *ProbeRun) { run.Candidate.Sources = []ProbeSource{{Path: "release.md", Blob: "invalid"}} },
		"missing collection": func(run *ProbeRun) { run.Candidate.Services = nil },
		"unsafe observation": func(run *ProbeRun) { run.Candidate.Observations = []string{"untrusted\x1b[2J"} },
	} {
		t.Run(name, func(t *testing.T) {
			run := f.Probe.ProbeRun
			candidate := *run.Candidate
			run.Candidate = &candidate
			damage(&run)
			run.Digest = run.candidateDigest()
			if run.Valid() {
				t.Fatalf("accepted unsafe or invalid archived probe %s", name)
			}
		})
	}
}
