package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

func (session overviewSession) batchLauncher(host daemonHost) func(context.Context, []overview.Dispatch) []string {
	return func(ctx context.Context, requests []overview.Dispatch) []string {
		var root string
		check := func(request overview.Dispatch) error {
			task, err := session.client.GetTask(ctx, request.ProjectID, request.TaskID)
			if err != nil {
				return err
			}
			if task.Revision != request.Revision || task.Phase != request.Phase {
				return errors.New("Card changed since the review.")
			}
			root, _, err = checkDispatch(ctx, session.client, session.settings, request, session.configFile, true)
			return err
		}
		start := func(request overview.Dispatch) (string, bool) {
			request.Dir = root
			return startBatchCard(ctx, request, session.client.StartDispatchSession, host.findBatchSession)
		}
		return dispatchBatch(requests, check, start)
	}
}

func startBatchCard(ctx context.Context, request overview.Dispatch,
	start func(context.Context, daemon.DispatchRequest) (tracking.DispatchSession, error),
	find func(context.Context, overview.Dispatch) (string, bool)) (string, bool) {
	record, err := start(ctx, daemon.DispatchRequest{
		ProjectID: request.ProjectID, TaskID: request.TaskID, Revision: request.Revision,
		Harness: string(request.Harness), Kind: tracking.DispatchKindDispatch, Phase: request.Phase,
		Skill: request.Skill, Dir: request.Dir, Prompt: request.Prompt, DispatchToken: request.Token,
	})
	if err == nil {
		return "Started " + record.Session, true
	}
	if errors.Is(err, tracking.ErrConflict) {
		return "Failed · card changed since the review", false
	}
	refusal := dispatchRefusal(err, request.Harness.Name(), false)
	if !errors.Is(err, daemon.ErrUncertainWrite) && refusal.Code != "dispatch_start" && refusal.Code != "dispatch_failed" {
		return "Failed · " + refusal.Message, false
	}
	reconcile, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	id, recorded := find(reconcile, request)
	if recorded {
		return "Started " + id + " · confirmed after uncertain reply; batch stopped", false
	}
	outcome := "Uncertain"
	if id != "" {
		outcome += " · live session " + id + " has no confirmed record"
	}
	return outcome + " · check Dispatch under the card’s Summary before retrying · token " + request.Token, false
}

func dispatchBatch(requests []overview.Dispatch, check func(overview.Dispatch) error, start func(overview.Dispatch) (string, bool)) []string {
	results := make([]string, len(requests))
	for i, request := range requests {
		results[i] = batchOutcome(request, "Unattempted")
	}
	for i, request := range requests {
		if err := check(request); err != nil {
			results[i] = batchOutcome(request, "Failed · "+err.Error())
			return results
		}
	}
	for i, request := range requests {
		if err := check(request); err != nil {
			results[i] = batchOutcome(request, "Failed · "+err.Error())
			break
		}
		outcome, next := start(request)
		results[i] = batchOutcome(request, outcome)
		if !next {
			break
		}
	}
	return results
}

func batchOutcome(request overview.Dispatch, outcome string) string {
	return fmt.Sprintf("%s · %s · %s", request.TaskID, outcome, request.Title)
}

func (host daemonHost) findBatchSession(ctx context.Context, request overview.Dispatch) (string, bool) {
	records, _ := host.client.DispatchSessions(ctx, request.ProjectID, request.TaskID)
	if i := slices.IndexFunc(records.Sessions, func(s tracking.DispatchSession) bool {
		return s.DispatchToken == request.Token && s.Kind == tracking.DispatchKindDispatch &&
			s.Harness == string(request.Harness) && s.Phase == request.Phase && s.Skill == request.Skill && s.Dir == request.Dir
	}); i >= 0 {
		return records.Sessions[i].Session, true
	}
	live, _ := host.List(ctx)
	if i := slices.IndexFunc(live, func(s sessionhost.Session) bool {
		return s.Labels.DispatchToken == request.Token && s.Labels.Task == string(request.TaskID) &&
			s.Labels.Project == string(request.ProjectID) && s.Labels.Harness == string(request.Harness) &&
			s.Labels.Phase == string(request.Phase) && s.Labels.Kind == request.Skill && s.Dir == request.Dir
	}); i >= 0 {
		return live[i].ID, false
	}
	return "", false
}
