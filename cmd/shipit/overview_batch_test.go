package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestDispatchBatchChecksAllBeforeStartingAndStops(t *testing.T) {
	for _, mode := range []string{"success", "stale before start", "changed after first", "uncertain after first"} {
		t.Run(mode, func(t *testing.T) {
			requests := []overview.Dispatch{{TaskID: "a"}, {TaskID: "b"}, {TaskID: "c"}}
			var checks, starts []tracking.TaskID
			results := dispatchBatch(requests, func(request overview.Dispatch) error {
				checks = append(checks, request.TaskID)
				if mode == "stale before start" && request.TaskID == "c" || mode == "changed after first" && len(starts) == 1 {
					return errors.New("changed")
				}
				return nil
			}, func(request overview.Dispatch) (string, bool) {
				starts = append(starts, request.TaskID)
				if mode == "uncertain after first" && request.TaskID == "b" {
					return "Uncertain", false
				}
				return "Started " + string(request.TaskID), true
			})
			expected := []tracking.TaskID{"a", "b", "c"}
			if !reflect.DeepEqual(checks[:3], expected) {
				t.Fatalf("checks: %v", checks)
			}
			switch mode {
			case "stale before start":
				expected = nil
				if !strings.Contains(results[2], "Failed") {
					t.Fatal(results)
				}
			case "changed after first":
				expected = expected[:1]
				if !strings.Contains(results[1], "Failed") || !strings.Contains(results[2], "Unattempted") {
					t.Fatal(results)
				}
			case "uncertain after first":
				expected = expected[:2]
				if !strings.Contains(results[1], "Uncertain") || !strings.Contains(results[2], "Unattempted") {
					t.Fatal(results)
				}
			}
			if !reflect.DeepEqual(starts, expected) {
				t.Fatalf("starts: %v", starts)
			}
		})
	}
}

func TestOverviewBatchStartsDistinctDaemonSessions(t *testing.T) {
	o, _ := newOwnedSessions(t)
	script := strings.Replace(directoryHarness, "read line", `for arg do prompt="$arg"; done
printf '%s\n' "$prompt" >> "$0.prompts"
read line`, 1)
	sessionOK(t, os.WriteFile(filepath.Join(o.bin, "claude"), []byte(script), 0700))
	second := successJSON[tracking.Task](t, o.f, "task", "create", "--title", "Second card", "--project-id", string(o.request.ProjectID))
	first, err := o.client.GetTask(t.Context(), o.request.ProjectID, o.request.TaskID)
	sessionOK(t, err)
	host := daemonHost{sessionhost.NewTmux(o.f.run, []string{o.f.binary, sessionLauncher}), o.client}
	session := overviewSession{client: o.client, configFile: filepath.Join(o.f.config, "config.json")}
	batch := session.batchLauncher(host)
	var requests []overview.Dispatch
	for i, task := range []tracking.Task{first, second} {
		token := fmt.Sprintf("22222222-2222-4222-8222-%012d", i+1)
		requests = append(requests, overview.Dispatch{ProjectID: task.ProjectID, TaskID: task.ID, Revision: task.Revision,
			Phase: task.Phase, Harness: overview.Claude, Skill: "shipit-investigate", Dir: homeDir(o.root), Token: token,
			Prompt: fmt.Sprintf("/shipit-investigate Shipit task %s (%s) %s", task.ID, token, task.Title)})
	}
	missing := requests[0]
	missing.TaskID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	if got := batch(t.Context(), []overview.Dispatch{missing}); !strings.Contains(got[0], "Failed") {
		t.Fatalf("missing card: %v", got)
	}
	requests[1].Revision++
	results := batch(t.Context(), requests)
	if !strings.Contains(results[0], "Unattempted") || !strings.Contains(results[1], "Card changed") || len(o.records(t)) != 0 {
		t.Fatal(results)
	}
	requests[1].Revision--
	results = batch(t.Context(), requests)
	for i, req := range requests {
		records, err := o.client.DispatchSessions(t.Context(), req.ProjectID, req.TaskID)
		sessionOK(t, err)
		if len(records.Sessions) != 1 {
			t.Fatalf("records %+v, results %v", records, results)
		}
		record := records.Sessions[0]
		if record.DispatchToken != req.Token || !strings.Contains(results[i], "Started "+record.Session) {
			t.Fatalf("record %+v, results %v", record, results)
		}
		req.Dir = o.root
		if id, confirmed := host.findBatchSession(t.Context(), req); !confirmed || id != record.Session {
			t.Fatalf("reconciled %q, expected %q", id, record.Session)
		}
		req.Token = "22222222-2222-4222-8222-999999999999"
		if id, confirmed := host.findBatchSession(t.Context(), req); confirmed || id != "" {
			t.Fatalf("false match %q", id)
		}
		// Simulate a session whose label was observed before its record.
		sessionOK(t, exec.Command(o.tmux, "-S", o.socket, "set-option", "-t", record.Session, "@shipit-dispatch-token", req.Token).Run())
		outcome, next := startBatchCard(t.Context(), req, func(context.Context, daemon.DispatchRequest) (tracking.DispatchSession, error) {
			return tracking.DispatchSession{}, daemon.ErrUncertainWrite
		}, host.findBatchSession)
		if next || !strings.Contains(outcome, "Uncertain") || !strings.Contains(outcome, record.Session) {
			t.Fatalf("live-only reconciliation: %s", outcome)
		}

	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		output, _ := os.ReadFile(filepath.Join(o.bin, "claude.prompts"))
		if strings.Count(string(output), "\n") == 2 {
			for _, req := range requests {
				if !strings.Contains(string(output), req.Prompt+"\n") {
					t.Fatalf("missing exact prompt in %q", output)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("prompts %q", output)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBatchStartReconcilesWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		err         error
		found, want string
		reconciles  bool
	}{
		{tracking.ErrConflict, "", "card changed", false},
		{daemon.ErrDispatchTmux, "", "tmux 3", false},
		{daemon.ErrUncertainWrite, "session-verified", "Started session-verified", true},
		{daemon.ErrDispatchHost, "", "Uncertain", true},
	} {
		request := overview.Dispatch{Token: "batch-token"}
		starts, checks := 0, 0
		outcome, next := startBatchCard(t.Context(), request, func(_ context.Context, p daemon.DispatchRequest) (tracking.DispatchSession, error) {
			starts++
			if p.DispatchToken != request.Token {
				t.Fatalf("changed dispatch token: %s", p.DispatchToken)
			}
			return tracking.DispatchSession{}, tc.err
		}, func(_ context.Context, got overview.Dispatch) (string, bool) {
			checks++
			if got.Token != request.Token {
				t.Fatalf("changed reconciliation token: %s", got.Token)
			}
			return tc.found, tc.found != ""
		})
		if starts != 1 || next || (checks == 1) != tc.reconciles || !strings.Contains(outcome, tc.want) {
			t.Fatalf("%v: %s, %v, start %d, reconcile %d", tc.err, outcome, next, starts, checks)
		}
	}
}
