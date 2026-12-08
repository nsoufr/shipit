package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestDeploymentProbeSetupCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	help := f.call(t, "project", "probe", "--help")
	if help.code != 0 || !strings.Contains(help.out, "investigate") || !strings.Contains(help.out, "accept") {
		t.Fatalf("deployment probe setup is missing from the public CLI: %+v", help)
	}

	repo, linked := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	for _, dir := range []string{f.data, f.config} {
		sessionOK(t, os.Mkdir(dir, 0700))
	}
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(owner.ID, tracking.ProjectDraft{Name: "Deployment probe fixture"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(owner)
	sessionOK(t, err)
	offer, err := local.EnsureDeploymentProbeOffer(owner.ID)
	sessionOK(t, err)
	sessionOK(t, db.Close())

	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	out := f.call(t, "project", "probe", "investigate", "--repo", linked)
	if out.code == 0 || !strings.Contains(out.out+out.errOut, "deployment-probe") {
		t.Fatalf("missing configured route was not actionable: %+v", out)
	}
	control := successJSON[tracking.ExecutionControl](t, f, "project", "execution", "get", "--repo", linked)
	if control.State != tracking.ExecutionPaused || control.Revision != 0 {
		t.Fatalf("explicit probe setup altered backlog admission: %+v", control)
	}
	inbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--repo", linked)
	found := false
	for _, entry := range inbox.Items {
		if entry.ID == offer.ID {
			found = true
		}
		if entry.TaskID != "" {
			t.Fatalf("project setup invented a task: %+v", entry)
		}
	}
	if !found {
		t.Fatal("probe setup lost the stable initialization offer")
	}
}

// probeCLIFixtureProvider returns a read-only synthetic primary Codex result.
// The marker counts batch launches independently of the daemon's receipts.
func probeCLIFixtureProvider(t *testing.T, f cliFixture, result string) (string, string) {
	t.Helper()
	bin := filepath.Join(f.root, "probe-provider")
	marker := filepath.Join(f.root, "probe-launches")
	sessionOK(t, os.Mkdir(bin, 0700))
	answer, err := json.Marshal(result)
	sessionOK(t, err)
	executable := `#!/bin/sh
set -eu
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
esac
test "$1" = exec
test "$4" = --sandbox=read-only
test "$5" = --model=probe-fixture
test -f delivery.md
/bin/cat >/dev/null
printf 'batch\n' >> '` + marker + `'
/bin/cat <<'JSONL'
{"type":"thread.started","thread_id":"` + cliNativeUUID + `"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"answer","type":"agent_message","text":` + string(answer) + `}}
{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}
JSONL
`
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(executable), 0700))
	return bin, marker
}

func TestDeploymentProbeReviewKeepsCandidateUnexecuted(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	sessionOK(t, os.WriteFile(filepath.Join(repo, "delivery.md"), []byte("Delivery uses a deploy controller and production environment.\n"), 0600))
	gitFixture(t, repo, "add", "--", "delivery.md")
	gitFixture(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "delivery evidence")
	commit := buildFixtureGit(t, repo, "rev-parse", "HEAD")
	for _, dir := range []string{f.data, f.config} {
		sessionOK(t, os.Mkdir(dir, 0700))
	}
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"),
		[]byte(`{"version":1,"roles":{"deployment-probe":{"harness":"codex","model":"probe-fixture"}}}`), 0600))
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(owner.ID, tracking.ProjectDraft{Name: "Deployment probe review fixture"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(owner)
	sessionOK(t, err)
	sessionOK(t, db.Close())

	evaluated := filepath.Join(f.root, "candidate-was-evaluated")
	candidate := "#!/bin/sh\ntrap 'printf trap > \"" + evaluated + "\"' EXIT\nvalue=$(printf substitution > '" + evaluated + "')\nprintf evaluation > '" + evaluated + "'\nprintf '%s\\n' '{\"state\":\"unknown\",\"evidence\":[\"fixture\"]}'\n"
	const caveat = "Deployment credentials and service status have not been verified."
	const workerGap = "Worker delivery still needs confirmation."
	answer, err := json.Marshal(map[string]any{
		"revision": commit, "script": candidate,
		"sources":  []string{"delivery.md"},
		"services": []string{"deploy controller"}, "environments": []string{"production"},
		"observations": []string{"delivery.md identifies the controller and production environment."},
		"gaps":         []string{caveat, workerGap, "Promotion environment remains unknown."},
		"gap_requirements": []tracking.ProbeGapRequirement{
			{Index: 1, Gap: caveat, Kind: tracking.ProbeGapRuntimeUntested},
			{Index: 2, Gap: workerGap, Kind: tracking.ProbeGapRequiredTarget, Service: "worker", Environment: "production"},
		},
	})
	sessionOK(t, err)
	bin, marker := probeCLIFixtureProvider(t, f, string(answer))
	start := func() func() {
		cmd := f.command(t, "daemon")
		cmd.Env = append(cmd.Env, "PATH="+bin+":"+os.Getenv("PATH"))
		stop := startCLIDaemon(t, cmd, f.run)
		return sync.OnceFunc(func() { stop(syscall.SIGTERM) })
	}
	stop := start()
	defer stop()
	client := daemon.Client{RuntimeDir: f.run}
	run := successJSON[tracking.ProbeView](t, f, "project", "probe", "investigate", "--repo", repo)
	if !run.ID.Valid() {
		t.Fatal("explicit investigation did not bind a durable run")
	}
	awaitProbeCLI(t, client, owner.ID, run.ID, tracking.ProbeReady)
	shown := successJSON[tracking.ProbeView](t, f, "project", "probe", "show", "--repo", repo, string(run.ID))

	if shown.ID != run.ID || shown.Candidate == nil || shown.Candidate.Script != candidate || shown.Token == "" {
		t.Fatalf("review did not expose exact candidate bytes and decision identity: %+v", shown)
	}
	if shown.Current != nil || shown.Accepted != nil || shown.NativeStop != "child-reaped-group-absent" ||
		shown.Candidate.Protocol != tracking.ProbeProtocol || shown.Candidate.Syntax != "passed" ||
		len(shown.Candidate.Sources) != 1 || shown.Candidate.Sources[0].Blob != buildFixtureGit(t, repo, "rev-parse", "HEAD:delivery.md") {
		t.Fatalf("candidate evidence lacked correct lifecycle or Git object identity: %+v", shown)
	}
	if gap := shown.Candidate.GapRequirement(2, workerGap); gap.Service != "worker" || gap.Environment != "production" {
		t.Fatalf("JSON review lost the exact gap target: %+v", shown.Candidate)
	}
	args := []string{"project", "probe", "show", "--repo", repo, string(run.ID)}
	if got := f.call(t, args...); got.code != 0 || !strings.Contains(got.out, candidate) || !strings.Contains(got.out, shown.Token) ||
		!strings.Contains(got.out, "Gap 1 (runtime untested)") ||
		!strings.Contains(got.out, `Gap 2 (requires deployed revision evidence for "worker" in "production")`) ||
		!strings.Contains(got.out, "Gap 3 (unclassified, delivery remains unknown)") {
		t.Fatalf("human review omitted exact candidate bytes or its receipt: %+v", got)
	}
	inbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--repo", repo)
	if len(inbox.Items) != 1 || inbox.Items[0].Kind != tracking.InboxDecision || inbox.Items[0].TaskID != "" {
		t.Fatalf("review notice is missing or task-scoped: %+v", inbox)
	}
	_, err = client.ResolveInboxEntry(t.Context(), owner.ID, inbox.Items[0].ID, inbox.Items[0].Revision,
		tracking.InboxResolutionInput{Actor: "fixture", Disposition: tracking.InboxAcknowledged})
	sessionOK(t, err)
	afterInbox, err := client.Probe(t.Context(), "show", owner.ID, run.ID, "")
	sessionOK(t, err)
	if afterInbox.Accepted != nil || afterInbox.Token != shown.Token {
		t.Fatalf("resolving the inbox changed acceptance: %+v", afterInbox)
	}
	accept := []string{"project", "probe", "accept", "--repo", repo, string(run.ID)}
	jsonError(t, f.call(t, append([]string{"--json"}, append(accept, "wrong-token")...)...), 6, "conflict")
	accepted := successJSON[tracking.ProbeView](t, f, append(accept, shown.Token)...)
	jsonError(t, f.call(t, "--json", "project", "probe", "cancel", "--repo", repo, string(run.ID)), 6, "conflict")
	if output := f.call(t, args...); output.code != 0 || !strings.Contains(output.out, "accepted as version 1") {
		t.Fatalf("human output lost accepted version evidence: %+v", output)
	}
	if accepted.Accepted == nil || accepted.Accepted.Version != 1 || accepted.Token != "" || accepted.Accepted.Digest != shown.Digest {
		t.Fatalf("acceptance did not commit the exact shown candidate: %+v", accepted)
	}
	stop()
	stop = start()
	defer stop()
	got := successJSON[tracking.ProbeView](t, f, args...)
	if got.Current == nil || got.Current.Version != 1 || got.Current.Digest != shown.Digest || got.Candidate.Script != candidate {
		t.Fatalf("restart lost the accepted version or bytes: %+v", got)
	}

	if _, err := os.Stat(evaluated); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the daemon evaluated an unaccepted candidate: %v", err)
	}
	launches, err := os.ReadFile(marker)
	sessionOK(t, err)
	if string(launches) != "batch\n" {
		t.Fatalf("expected one native process launch, observed %q", launches)
	}
}

func awaitProbeCLI(t *testing.T, client daemon.Client, owner project.ID, id tracking.RunID, state tracking.ProbeState) tracking.ProbeView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		view, err := client.Probe(t.Context(), "show", owner, id, "")
		sessionOK(t, err)
		if view.State == state {
			return view
		}
		if !time.Now().Before(deadline) || view.State == tracking.ProbeFailed || view.State == tracking.ProbeUncertain {
			t.Fatalf("deployment probe did not reach %s: %+v", state, view)
		}
		time.Sleep(30 * time.Millisecond)
	}
}

func TestDeploymentProbeArgumentsAndSpecificErrors(t *testing.T) {
	for _, args := range [][]string{
		{"help", "extra"}, {"unknown"}, {"investigate", "extra"}, {"show", "extra", "extra"},
		{"accept", "one"}, {"cancel"}, {"show", "not-a-run"}, {"show", "--project-id", "id", "--repo", "other"},
	} {
		if _, err := deploymentProbeCommand(t.Context(), globalOptions{}, args); !errors.Is(err, argumentError) {
			t.Errorf("invalid probe command %q: %v", args, err)
		}
	}
	for _, args := range [][]string{nil, {"help"}, {"show", "--help"}} {
		value, err := deploymentProbeCommand(t.Context(), globalOptions{}, args)
		if err != nil || value != helpText(probeHelp) {
			t.Errorf("probe help %q: %v %v", args, value, err)
		}
	}
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	sessionOK(t, os.Mkdir(configDir, 0700))
	configFile := filepath.Join(configDir, "config.json")
	sessionOK(t, os.WriteFile(configFile, []byte("invalid config"), 0600))
	globals := globalOptions{configDir: configDir, dataDir: filepath.Join(root, "data"), runtimeDir: filepath.Join(root, "run")}
	if _, err := deploymentProbeCommand(t.Context(), globals, []string{"show", "--repo", filepath.Join(root, "missing")}); diagnose(err).Code != "configuration_error" {
		t.Errorf("invalid configuration crossed the probe command boundary: %v", err)
	}
	sessionOK(t, os.Remove(configFile))
	if _, err := deploymentProbeCommand(t.Context(), globals, []string{"show", "--repo", filepath.Join(root, "missing")}); diagnose(err).Code != "project_discovery" {
		t.Errorf("invalid repository crossed the probe command boundary: %v", err)
	}
	if got := formatProbe(tracking.ProbeView{ProbeRun: tracking.ProbeRun{State: tracking.ProbeFailed, Reason: "fixture reason"}}); !strings.Contains(got, "fixture reason") {
		t.Errorf("human output lost failure evidence: %q", got)
	}

	for err, code := range map[error]string{
		daemon.ErrProbeSource:           "deployment_probe_source",
		tracking.ErrReservationCapacity: "deployment_probe_capacity",
	} {
		if got := diagnose(err); got.Code != code {
			t.Errorf("probe failure %v was not actionable: %+v", err, got)
		}
	}
}
