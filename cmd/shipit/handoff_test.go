package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestShapingHandoffCLISmoke(t *testing.T) {
	t.Run("single task releases the reviewed subjects", testSingleShapingHandoff)
	t.Run("children release and qualify independently", testSplitShapingHandoff)
}

func testSingleShapingHandoff(t *testing.T) {
	f, task, repo, commit, marker, stop := investigationCLIFixture(t)
	defer stop(syscall.SIGTERM)
	scope := handoffScope(repo, task.ID)
	oldInbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--repo", repo)
	if len(oldInbox.Items) != 1 || len(oldInbox.Items[0].Artifacts) == 0 {
		t.Fatalf("investigation did not leave an inbox handoff with evidence: %+v", oldInbox)
	}
	entry := oldInbox.Items[0]
	_ = successJSON[tracking.InboxEntry](t, f, "inbox", "resolve", "--repo", repo, "--entry-id", string(entry.ID),
		"--revision", strconv.FormatUint(entry.Revision, 10), "--actor", "Human reviewer", "--disposition", "acknowledged")
	open := f.command(t, "--json", "session", "open", "--repo", repo, string(task.ID))
	terminal, out, stderr, wait := runNativeCLI(t, open)
	cliReadUntil(t, bufio.NewReader(terminal), "Same investigation conversation")
	_, err := io.WriteString(terminal, "Human reviewed the plan\n")
	sessionOK(t, err)
	sessionOK(t, wait())
	if stderr.Len() != 0 || !strings.Contains(out.String(), cliNativeUUID) {
		t.Fatalf("native exit receipt missing its exact conversation ID: %s %s", out, stderr)
	}
	plan := uploadHandoffPlan(t, f, scope, "Verified acceptance and validation commands")
	unchanged := successJSON[tracking.Task](t, f, scopedHandoff(scope, "task", "get")...)
	if !reflect.DeepEqual(unchanged, task) {
		t.Fatalf("inbox, native session or artifact granted authority: %+v", unchanged)
	}

	graph := handoffGraph(t, f, scope)
	if graph.GraphRevision == "" {
		t.Fatal("relationship snapshot has no reviewed graph revision")
	}
	plain := releaseHandoffArgs(task, plan, scope)
	jsonError(t, f.call(t, append([]string{"--json"}, plain...)...), 4, "invalid_input")
	jsonError(t, f.call(t, append(append([]string{"--json"}, plain...), "--source-commit", commit)...), 2, "invalid_arguments")
	absent := append(slices.Clone(plain), "--source-commit", strings.Repeat("0", 40), "--graph-revision", graph.GraphRevision)
	jsonError(t, f.call(t, append([]string{"--json"}, absent...)...), 5, "not_found")

	gitFixture(t, repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "HEAD after review", "--allow-empty")
	args := append(slices.Clone(plain), "--source-commit", commit, "--graph-revision", graph.GraphRevision)
	released := successJSON[daemon.DecisionReceipt](t, f, args...)
	if released.Task.Phase != tracking.PhaseBuild || released.Task.Status != tracking.StatusQueued ||
		released.Task.OriginalReport != task.OriginalReport || released.Decision.Actor != "Human reviewer" ||
		released.Decision.Plan.ArtifactID != plan.ID || released.Decision.Plan.Version != 1 || released.Decision.ReviewedRevision != task.Revision ||
		released.Decision.Handoff == nil || released.Decision.Handoff.SourceCommit != commit ||
		released.Decision.Handoff.Repository.ProjectID != task.ProjectID || released.Decision.Handoff.GraphRevision != graph.GraphRevision {
		t.Fatalf("release did not bind the reviewed source and exact subjects: %+v", released)
	}
	human := f.call(t, scopedHandoff(scope, "task", "decision", "get", "--version", "1")...)
	if human.code != 0 || !strings.Contains(human.out, commit) || !strings.Contains(human.out, graph.GraphRevision) {
		t.Fatalf("human decision output did not identify the handoff: %+v", human)
	}
	evidence := entry.Artifacts[0]
	file := filepath.Join(t.TempDir(), "investigation.md")
	_ = successJSON[exportedArtifact](t, f, scopedHandoff(scope, "task", "artifact", "export",
		"--artifact-id", string(evidence.ID), "--version", strconv.FormatUint(evidence.Version, 10), "--output", file)...)
	preserved, err := os.ReadFile(file)
	sessionOK(t, err)
	native := successJSON[tracking.NativeStatus](t, f, "session", "status", "--repo", repo, string(task.ID))
	if !strings.Contains(string(preserved), commit) || native.Last == nil || native.Last.SessionID != cliNativeUUID || native.Last.State != tracking.NativeExited {
		t.Fatalf("release lost exact investigation or native context: evidence=%q native=%+v", preserved, native)
	}
	launches, err := os.ReadFile(marker)
	sessionOK(t, err)
	if string(launches) != "batch\n" {
		t.Fatalf("human release started another provider process: %q", launches)
	}
}

func testSplitShapingHandoff(t *testing.T) {
	f, parent, repo, commit, marker, stop := investigationCLIFixture(t)
	defer func() {
		if stop != nil {
			stop(syscall.SIGTERM)
		}
	}()
	scope := handoffScope(repo, parent.ID)
	shared := uploadHandoffPlan(t, f, scope, "Shared acceptance and validation")
	a, b, unused := tracking.TaskID(strings.Repeat("a", 32)), tracking.TaskID(strings.Repeat("b", 32)), tracking.TaskID(strings.Repeat("c", 32))
	split := func(id tracking.TaskID, title, description, revision string) []string {
		return scopedHandoff(scope, "task", "split", "--revision", revision, "--child-id", string(id),
			"--title", title, "--scope", description, "--actor", "Human planner",
			"--plan-artifact-id", string(shared.ID), "--plan-version", "1")
	}
	rev := strconv.FormatUint(parent.Revision, 10)
	reject := func(exit int, code string, args ...string) {
		t.Helper()
		jsonError(t, f.call(t, append([]string{"--json"}, args...)...), exit, code)
	}
	reject(2, "invalid_arguments", split(unused, "Invalid", "Scope", "0")...)
	reject(2, "invalid_arguments", split(unused, "Empty scope", "", rev)...)
	invalidVersion := split(unused, "Invalid plan", "Scope", rev)
	invalidVersion[slices.Index(invalidVersion, "--plan-version")+1] = "0"
	reject(2, "invalid_arguments", invalidVersion...)
	reject(6, "conflict", split(unused, "Stale revision", "Scope", strconv.FormatUint(parent.Revision-1, 10))...)
	reject(5, "not_found", scopedHandoff(handoffScope(repo, unused), "task", "get")...)

	argsA := split(a, "Implement the first unit", "Keep the public input stable", rev)
	loseHandoffReply(t, f, argsA, "task.split")
	first := successJSON[tracking.SplitReceipt](t, f, argsA...)
	argsB := split(b, "Implement the second unit", "Add the second behavior after the first deploys", rev)
	second := successJSON[tracking.SplitReceipt](t, f, argsB...)
	if f.call(t, argsB...).code != 0 {
		t.Fatal("human split receipt failed")
	}
	reject(6, "conflict", split(a, "Implement the first unit", "Changed replay scope", rev)...)
	for _, child := range []tracking.SplitReceipt{first, second} {
		id := child.Task.ID
		if child.ParentID != parent.ID || child.Task.Phase != tracking.PhaseShaping || child.Task.Status != tracking.StatusWaitingForUser ||
			child.Task.DecisionVersion != 0 || child.Task.BuildDecisionVersion != 0 || child.Task.Revision != 1 ||
			child.Task.Split.ParentID != parent.ID || child.Task.Split.ParentRevision != parent.Revision ||
			child.Task.Split.SharedPlan != (tracking.PlanVersion{ArtifactID: shared.ID, Version: 1}) || child.Task.Split.Actor != "Human planner" {
			t.Fatalf("child was not created with exact human shaping context: %+v", child)
		}
		runs := successJSON[tracking.NativeStatus](t, f, "session", "status", "--repo", repo, string(id))
		if len(runs.Candidates) != 0 || runs.Last != nil {
			t.Fatalf("split fabricated investigation or session for %s: %+v", id, runs)
		}
	}
	if first.Task.ID != a || second.Task.ID != b || first.Task.OriginalReport != "Keep the public input stable" ||
		second.Task.OriginalReport != "Add the second behavior after the first deploys" {
		t.Fatalf("split children lost independent scope: %+v %+v", first, second)
	}
	scopeA, scopeB := handoffScope(repo, a), handoffScope(repo, b)
	reject(4, "cycle", scopedHandoff(scope, "task", "relationship", "attach", "--parent-id", string(b))...)
	reject(4, "cycle", scopedHandoff(scopeA, "task", "relationship", "add-dependency", "--prerequisite-id", string(parent.ID))...)
	beforeB := handoffGraph(t, f, scopeB)
	_ = successJSON[daemon.RelationshipChange](t, f, scopedHandoff(scopeB, "task", "relationship", "add-dependency", "--prerequisite-id", string(a))...)
	reject(4, "cycle", scopedHandoff(scopeA, "task", "relationship", "add-dependency", "--prerequisite-id", string(b))...)
	afterB := handoffGraph(t, f, scopeB)
	_ = successJSON[daemon.RelationshipChange](t, f, scopedHandoff(scopeB, "task", "relationship", "add-dependency", "--prerequisite-id", string(a))...)
	if beforeB.GraphRevision == afterB.GraphRevision || handoffGraph(t, f, scopeB).GraphRevision != afterB.GraphRevision {
		t.Fatal("graph fingerprint did not fence membership or changed on a no-op")
	}

	appendPath := filepath.Join(t.TempDir(), "shared-v2.md")
	sessionOK(t, os.WriteFile(appendPath, []byte("Later shared plan for future work"), 0600))
	newShared := successJSON[tracking.ArtifactVersion](t, f, scopedHandoff(scope, "task", "artifact", "append",
		"--artifact-id", string(shared.ID), "--title", "Shared plan version 2", "--input", appendPath)...)
	reject(6, "conflict", split(unused, "Old shared plan", "Scope", rev)...)
	release := func(task tracking.Task, plan tracking.ArtifactVersion, scope []string, graph string) []string {
		return append(releaseHandoffArgs(task, plan, scope), "--source-commit", commit, "--graph-revision", graph)
	}
	reject(4, "transition", release(parent, newShared, scope, handoffGraph(t, f, scope).GraphRevision)...)
	reject(5, "not_found", release(first.Task, newShared, scopeA, handoffGraph(t, f, scopeA).GraphRevision)...)
	planA := uploadHandoffPlan(t, f, scopeA, "Verified steps and acceptance for the first unit")
	planB := uploadHandoffPlan(t, f, scopeB, "Verified steps and acceptance for the second unit")
	graphA := handoffGraph(t, f, scopeA)
	reject(6, "conflict", release(second.Task, planB, scopeB, beforeB.GraphRevision)...)
	releaseA := release(first.Task, planA, scopeA, graphA.GraphRevision)
	loseHandoffReply(t, f, releaseA, "decision.record")
	reject(6, "decision_revision", releaseA...)
	storedA := successJSON[tracking.HumanDecision](t, f, scopedHandoff(scopeA, "task", "decision", "get", "--version", "1")...)
	stillB := successJSON[tracking.Task](t, f, scopedHandoff(scopeB, "task", "get")...)
	if storedA.Handoff == nil || storedA.Handoff.SourceCommit != commit || storedA.Handoff.ParentID != parent.ID ||
		storedA.Handoff.GraphRevision != graphA.GraphRevision || stillB.DecisionVersion != 0 || stillB.Status != tracking.StatusWaitingForUser {
		t.Fatalf("lost release did not reconcile independently: first=%+v second=%+v", storedA, stillB)
	}
	releasedB := successJSON[daemon.DecisionReceipt](t, f, release(second.Task, planB, scopeB, afterB.GraphRevision)...)
	if releasedB.Decision.Handoff == nil || !slices.Equal(releasedB.Decision.Handoff.PrerequisiteIDs, []tracking.TaskID{a}) ||
		releasedB.Task.Split != second.Task.Split {
		t.Fatalf("second release changed its independently reviewed context: %+v", releasedB)
	}
	t.Run("split replay checks workflow revision budget", func(t *testing.T) {
		receipt := tracking.SplitReceipt{Task: releasedB.Task, ParentID: parent.ID}
		replies := 0
		reply := func(t *testing.T, returned tracking.SplitReceipt, valid bool) {
			replies++
			peer, listener := f.withPeer(t, "split-replay-"+strconv.Itoa(replies))
			await := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
				if req.Method != "task.split" {
					t.Errorf("unexpected replay operation %s", req.Method)
				}
				raw, err := json.Marshal(map[string]any{"version": 1, "result": returned})
				if err != nil {
					return err
				}
				return replyFrame(conn, append(raw, '\n'))
			})
			if valid {
				got := successJSON[tracking.SplitReceipt](t, peer, argsB...)
				if !reflect.DeepEqual(got, returned) {
					t.Fatalf("replayed child = %+v, want %+v", got, returned)
				}
			} else {
				jsonError(t, peer.call(t, append([]string{"--json"}, argsB...)...), 7, "uncertain_write")
			}
			await()
		}
		t.Run("running needs a revision after release", func(t *testing.T) {
			running := receipt
			running.Task.Status = tracking.StatusRunning
			reply(t, running, false)
			running.Task.Revision++
			reply(t, running, true)
		})
		t.Run("both edits can share one revision", func(t *testing.T) {
			edited := receipt
			edited.Task.Title, edited.Task.Description = "Edited title", "Edited description"
			reply(t, edited, false)
			edited.Task.Revision++
			reply(t, edited, true)
		})
	})

	// The lost split acknowledgement must never reattach a subsequently moved child.
	_ = successJSON[daemon.RelationshipChange](t, f, scopedHandoff(scopeA, "task", "relationship", "detach", "--expected-parent-id", string(parent.ID))...)
	replayed := successJSON[tracking.SplitReceipt](t, f, argsA...)
	if replayed.ParentID != "" || replayed.Task.Split != first.Task.Split || replayed.Task.BuildDecisionVersion != 1 {
		t.Fatalf("split replay misreported a detached released child: %+v", replayed)
	}
	_ = successJSON[daemon.RelationshipChange](t, f, scopedHandoff(scopeA, "task", "relationship", "attach", "--parent-id", string(parent.ID))...)
	currentA := successJSON[tracking.Task](t, f, scopedHandoff(scopeA, "task", "get")...)
	staleBuildStep := scopedHandoff(scopeA, "task", "workflow", "step", "--step", "build_started", "--revision",
		strconv.FormatUint(currentA.Revision, 10), "--plan-artifact-id", string(planA.ID), "--plan-version", "1")
	reject(6, "conflict", staleBuildStep...)
	againA := handoffGraph(t, f, scopeA)
	if againA.GraphRevision == graphA.GraphRevision || againA.ParentID != graphA.ParentID || handoffGraph(t, f, scopeB).GraphRevision != afterB.GraphRevision {
		t.Fatalf("graph ABA lost the changed membership generation: before=%+v after=%+v", graphA, againA)
	}
	finalParent := successJSON[tracking.Task](t, f, scopedHandoff(scope, "task", "get")...)
	if !reflect.DeepEqual(parent, finalParent) {
		t.Fatalf("child scope/release changed aggregate parent's report, workflow or authority: %+v", finalParent)
	}
	launches, err := os.ReadFile(marker)
	sessionOK(t, err)
	if string(launches) != "batch\n" {
		t.Fatalf("splitting or releasing launched another provider process: %q", launches)
	}
	stop(syscall.SIGTERM)
	stop = nil
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	defer func() { sessionOK(t, db.Close()) }()
	local := tracking.NewLocal(db, nil)
	for id, want := range map[tracking.TaskID]tracking.EligibilityReason{
		a: tracking.EligibilityGraphSuperseded, b: tracking.EligibilityDependencyUnknown, parent.ID: tracking.EligibilityNotQueued,
	} {
		got, err := local.Eligibility(nil).InspectTask(parent.ProjectID, id)
		sessionOK(t, err)
		if got.Reason != want || id == b && got.PrerequisiteID != a {
			t.Fatalf("eligibility of %s = %+v, want %s", id, got, want)
		}
	}
	preserved, err := local.GetTaskDecision(parent.ProjectID, a, 1)
	sessionOK(t, err)
	if !reflect.DeepEqual(preserved, storedA) {
		t.Fatalf("graph changes rewrote immutable decision: %+v", preserved)
	}
}

func handoffScope(repo string, task tracking.TaskID) []string {
	return []string{"--repo", repo, "--task-id", string(task)}
}

func scopedHandoff(scope []string, action ...string) []string { return append(action, scope...) }

func handoffGraph(t *testing.T, f cliFixture, scope []string) daemon.RelationshipSnapshot {
	t.Helper()
	return successJSON[daemon.RelationshipSnapshot](t, f, scopedHandoff(scope, "task", "relationship", "get")...)
}

func releaseHandoffArgs(task tracking.Task, plan tracking.ArtifactVersion, scope []string) []string {
	return scopedHandoff(scope, "task", "decision", "release", "--revision", strconv.FormatUint(task.Revision, 10), "--actor", "Human reviewer",
		"--plan-artifact-id", string(plan.ID), "--plan-version", strconv.FormatUint(plan.Version, 10))
}

func uploadHandoffPlan(t *testing.T, f cliFixture, scope []string, content string) tracking.ArtifactVersion {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plan.md")
	sessionOK(t, os.WriteFile(path, []byte(content), 0600))
	return successJSON[tracking.ArtifactVersion](t, f, scopedHandoff(scope, "task", "artifact", "create", "--title", "Reviewed plan",
		"--input", path, "--source", "human", "--author", "Human reviewer")...)
}

func loseHandoffReply(t *testing.T, f cliFixture, args []string, method string) {
	t.Helper()
	peer, listener := f.withPeer(t, strings.ReplaceAll(method, ".", "-"))
	await := servePeer(t, listener, func(_ *net.UnixConn, req requestFrame) error {
		if req.Method != method {
			t.Errorf("unexpected forwarded operation %s, want %s", req.Method, method)
		}
		_, err := forwardFrame(f.run, req)
		return err
	})
	jsonError(t, peer.call(t, append([]string{"--json"}, args...)...), 7, "uncertain_write")
	await()
}
