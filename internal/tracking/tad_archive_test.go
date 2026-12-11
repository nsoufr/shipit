package tracking

import (
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

func TestTADArchiveRejectsDamagedHistoricalRows(t *testing.T) {
	for _, name := range []string{
		"invalid task", "missing task", "invalid schedule", "unknown schedule", "invalid decision window", "missing decision window",
		"plan head", "plan row", "active link", "active row", "schedule row", "delivery receipt", "anchor",
		"plan missing", "plan subject", "attempt row", "attempt subject", "decision row",
	} {
		t.Run(name, func(t *testing.T) {
			f := openLegacyHistory(t)
			owner, id := f.Task.ProjectID, f.Task.ID
			schedule, plan := *f.Monitoring.Schedule, *f.Monitoring.Plan
			selector := schedule.ID
			want := error(store.ErrCorrupt)
			window := 1
			readDecisions := false
			write := func(ns, key string, value any) {
				t.Helper()
				damageDeliveryFixture(t, f.db, ns, key, tadRaw(t, value))
			}
			switch name {
			case "invalid task":
				id, want = "invalid", ErrInvalid
			case "missing task":
				id, want = TaskID(strings.Repeat("f", 32)), ErrNotFound
			case "invalid schedule":
				selector, want = "invalid", ErrInvalid
			case "unknown schedule":
				selector, want, readDecisions = strings.Repeat("f", 32), ErrNotFound, true
			case "invalid decision window":
				window, want, readDecisions = 9, ErrInvalid, true
			case "missing decision window":
				window, want, readDecisions = len(schedule.Jobs)+1, ErrNotFound, true
			case "plan head":
				write(tadPlanHeads, buildIndexKey(owner, id), uint64(0))
			case "plan row":
				plan.Actor = ""
				write(tadPlans(owner, id), versionKey(plan.Version), plan)
			case "active link":
				damageDeliveryFixture(t, f.db, tadActive, buildIndexKey(owner, id), []byte("invalid"))
			case "active row":
				damageDeliveryFixture(t, f.db, tadSchedules(owner, id), schedule.ID, nil)
			case "schedule row":
				schedule.Jobs[0].State = "unsupported"
				schedule.Jobs[0].Run = ""
				write(tadSchedules(owner, id), schedule.ID, schedule)
			case "delivery receipt":
				schedule.DeploymentID = "wrong deployment"
				write(tadSchedules(owner, id), schedule.ID, schedule)
			case "anchor":
				schedule.Anchor = schedule.Anchor.Add(-time.Second)
				for i := range schedule.Jobs {
					schedule.Jobs[i].Due = schedule.Jobs[i].Due.Add(-time.Second)
				}
				write(tadSchedules(owner, id), schedule.ID, schedule)
			case "plan missing":
				damageDeliveryFixture(t, f.db, tadPlanHeads, buildIndexKey(owner, id), nil)
				damageDeliveryFixture(t, f.db, tadPlans(owner, id), versionKey(plan.Version), nil)
			case "plan subject":
				plan.PR.Revision = strings.Repeat("a", 40)
				write(tadPlans(owner, id), versionKey(plan.Version), plan)
			case "attempt row":
				attempt := f.Monitoring.Attempts[0]
				attempt.Outcome = "unsupported"
				write(tadAttempts(owner), string(attempt.RunID), attempt)
			case "attempt subject":
				attempt := f.Monitoring.Attempts[0]
				attempt.Window = 2
				write(tadAttempts(owner), string(attempt.RunID), attempt)
			case "decision row":
				history, err := f.local.ListTADDecisions(owner, id, schedule.ID, 1, PageRequest{})
				require(t, err)
				decision := history.Items[0]
				decision.DueAt = decision.DueAt.Add(time.Second)
				write(tadDecisions(owner, id, schedule.ID, 1), versionKey(decision.Version), decision)
				readDecisions = true
			}
			var err error
			if readDecisions {
				_, err = f.local.ListTADDecisions(owner, id, selector, window, PageRequest{})
			} else {
				_, err = f.local.InspectTAD(owner, id, selector)
			}
			assertError(t, err, want)
		})
	}
}

func TestTADArchiveReadsAnIncompleteAndSupersededSchedule(t *testing.T) {
	f := openLegacyHistory(t)
	owner, id := f.Task.ProjectID, f.Task.ID
	schedule := *f.Monitoring.Schedule
	schedule.PlanVersion = 0
	schedule.ID = tadScheduleID(schedule.Attempt, schedule.PlanVersion)
	schedule.Gaps = []string{"Archived setup gap"}
	for i, job := range schedule.Jobs {
		schedule.Jobs[i] = TADJob{State: TADSetupGap, Revision: 1, Due: job.Due, Intent: job.Due}
	}
	damageDeliveryFixture(t, f.db, tadSchedules(owner, id), schedule.ID, tadRaw(t, schedule))
	historical, err := f.local.InspectTAD(owner, id, schedule.ID)
	require(t, err)
	assertEqual(t, historical.BlockedReason, "Monitoring schedule is superseded.")
	assertEqual(t, historical.Schedule, &schedule)
	damageDeliveryFixture(t, f.db, tadActive, buildIndexKey(owner, id), []byte(schedule.ID))
	current, err := f.local.InspectTAD(owner, id, schedule.ID)
	require(t, err)
	assertEqual(t, current.BlockedReason, "Monitoring setup was incomplete.")
	assertEqual(t, current.Schedule, historical.Schedule)
	assertEqual(t, current.Valid(), true)
}

func TestTADArchiveValidatesPlanSetupAndAttemptReceipts(t *testing.T) {
	f := openLegacyHistory(t)
	view := f.Monitoring
	schedule, plan := *view.Schedule, *view.Plan
	t.Run("setup gaps", func(t *testing.T) {
		prSource := strings.Repeat("a", 64)
		check := plan.Checks[0]
		for _, checks := range [][]TADCheck{{}, {check, check}, {{ID: "unknown", Command: "bad\ncommand"}}} {
			candidate := plan
			candidate.Checks = checks
			assertEqual(t, candidate.Valid(), false)
		}
		source := TADSource{PRSource: prSource}
		external := TADPlan{}
		assertEqual(t, tadGaps(source, external, nil), []string{
			"Matching QA evidence is unavailable.", "Reviewed monitoring instructions are missing.",
			"The monitoring environment is unspecified.", "The required monitoring capability is unspecified.",
		})
		source = TADSource{QARun: view.Attempts[0].RunID, QAReport: InboxArtifactRef{ID: plan.Source.ReleasePlan.ArtifactID, Version: 1}}
		assertEqual(t, source.Valid(), true)
		external.Environment = "different"
		external.Capability, external.Instructions = plan.Capability, plan.Instructions
		assertEqual(t, tadGaps(source, external, []string{plan.Environment}), []string{
			"Matching pinned PR context is unavailable.", "The approved deployment evidence does not cover the monitoring environment.",
		})
	})
	t.Run("attempt and window boundaries", func(t *testing.T) {
		attempt := view.Attempts[0]
		attempt.Route.Harness = config.ClaudeCode
		attempt.LaunchAt = attempt.ReservedAt
		attempt.Outcome = TADUncertain
		assertEqual(t, attempt.adapter(), "claude")
		copy := view
		copy.Attempts = []TADAttempt{attempt}
		assertEqual(t, copy.Valid(), true)
		copy.Attempts = nil
		assertEqual(t, copy.Valid(), false)
		copy = view
		copy.Schedule = &schedule
		schedule.Subject.Owner = project.ID(strings.Repeat("f", 64))
		assertEqual(t, copy.Valid(), false)
		copy = view
		copy.TaskRevision = 0
		assertEqual(t, copy.Valid(), false)
		copy = view
		copy.Schedule = nil
		assertEqual(t, copy.Valid(), false)
		invalid := *view.Schedule
		invalid.ID = strings.Repeat("f", 32)
		assertEqual(t, invalid.Valid(), false)
		job := schedule.Jobs[1]
		job.State = TADMissed
		job.Notice = InboxID(strings.Repeat("a", 32))
		assertEqual(t, job.valid(schedule.CreatedAt), true)
	})
}

func TestTADArchiveReadsEmptyHistoryAndScopesCursors(t *testing.T) {
	f := openLegacyHistory(t)
	owner := f.Task.ProjectID
	task, err := f.local.CreateTask(owner, NewTask{Title: "No monitoring archive"})
	require(t, err)
	view, err := f.local.InspectTAD(owner, task.ID, "")
	require(t, err)
	assertEqual(t, view.Valid(), true)
	assertEqual(t, view.BlockedReason, "No recorded monitoring schedule.")
	assertEqual(t, view.Schedule, nil)

	schedule := f.Monitoring.Schedule.ID
	assertEqual(t, ValidTADScheduleID(schedule), true)
	assertEqual(t, ValidTADScheduleID("invalid"), false)
	ns := tadDecisions(owner, f.Task.ID, schedule, 1)
	request := PageRequest{Cursor: ns + ":" + versionKey(1), Limit: 3}
	after, limit, err := TADHistoryBounds(owner, f.Task.ID, schedule, 1, request)
	require(t, err)
	assertEqual(t, after, uint64(1))
	assertEqual(t, limit, 3)
	_, _, err = TADHistoryBounds(owner, task.ID, schedule, 1, request)
	assertError(t, err, ErrInvalid)
	_, _, err = TADHistoryBounds(owner, f.Task.ID, schedule, 2, request)
	assertError(t, err, ErrInvalid)

	var at time.Time
	require(t, UnmarshalTADTime([]byte(`"2026-01-02T03:04:05.000000006Z"`), &at))
	assertEqual(t, at.Nanosecond(), 6)
	assertError(t, UnmarshalTADTime([]byte(`"2026-01-02T03:04:05.0000000061Z"`), &at), store.ErrCorrupt)
}
