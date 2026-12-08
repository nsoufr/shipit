package tracking

import (
	json "encoding/json/v2"
	"strings"
	"time"
	"unicode"

	"github.com/contribyard/shipit/internal/config"
)

const TADShellCapability = "native-shell"
const MaxTADChecksFile = 16 << 10

func DecodeTADChecks(raw []byte) ([]TADCheck, error) {
	var checks []TADCheck
	if len(raw) > MaxTADChecksFile || json.Unmarshal(raw, &checks, json.RejectUnknownMembers(true)) != nil ||
		checks == nil || !validTADChecks(checks) {
		return nil, ErrInvalid
	}
	return checks, nil
}

type TADCheck struct {
	ID       string `json:"id"`
	Service  string `json:"service"`
	Command  string `json:"command"`
	Expected string `json:"expected"`
	Defect   string `json:"defect"`
}

func validTADChecks(checks []TADCheck) bool {
	if checks != nil && (len(checks) == 0 || len(checks) > 8) {
		return false
	}
	seen := make(map[string]bool, len(checks))
	commands := make(map[string]bool, len(checks))
	for _, check := range checks {
		if seen[check.ID] || commands[check.Command] || !tadLine(check.ID, 64) || !tadLine(check.Service, 128) ||
			!tadLine(check.Command, 512) || !tadLine(check.Expected, 128) ||
			!tadLine(check.Defect, 128) || check.Expected == check.Defect {
			return false
		}
		seen[check.ID], commands[check.Command] = true, true
	}
	return true
}

func tadLine(text string, max int) bool {
	return validInboxText(text, max, true) && strings.IndexFunc(text, unicode.IsControl) < 0
}

type TADOutcome string

const (
	TADPassed       TADOutcome = "passed"
	TADPartial      TADOutcome = "partial"
	TADDefect       TADOutcome = "confirmed_defect"
	TADInconclusive TADOutcome = "inconclusive"
	TADHistorical   TADOutcome = "historical"
	TADUncertain    TADOutcome = "process_uncertain"
)

// TADReading is the actual structured output of one completed foreground tool.
type TADReading struct {
	Deployment  string `json:"deployment_id"`
	Revision    string `json:"revision"`
	Environment string `json:"environment"`
	Service     string `json:"service"`
	Value       string `json:"value"`
}

type TADObservation struct {
	Check      string      `json:"check_id"`
	ToolID     string      `json:"tool_id"`
	Reading    *TADReading `json:"reading,omitempty"`
	Outcome    TADOutcome  `json:"outcome"`
	Reason     string      `json:"reason,omitempty"`
	DefectTask TaskID      `json:"defect_task_id,omitempty"`
}

type TADAttempt struct {
	RunID      RunID             `json:"run_id"`
	ScheduleID string            `json:"schedule_id"`
	Window     int               `json:"window"`
	Revision   uint64            `json:"intent_revision"`
	DueAt      time.Time         `json:"due_at"`
	IntentAt   time.Time         `json:"intent_at"`
	Decision   uint64            `json:"decision_version"`
	Route      config.Route      `json:"route"`
	Repository ProjectRepository `json:"repository"`
	Control    uint64            `json:"execution_revision"`
	ReservedAt time.Time         `json:"reserved_at"`
	LaunchAt   time.Time         `json:"launch_intent_at,omitzero"`
	FinishedAt time.Time         `json:"finished_at,omitzero"`
	ObservedAt time.Time         `json:"observed_at,omitzero"`
	Outcome    TADOutcome        `json:"outcome,omitempty"`
	Reason     string            `json:"reason,omitempty"`
	Evidence   *InboxArtifactRef `json:"native_evidence,omitempty"`
	Readings   []TADObservation  `json:"observations,omitempty"`
}

func (a TADAttempt) adapter() string {
	if a.Route.Harness == config.Codex {
		return "codex"
	}
	return "claude"
}

func (a TADAttempt) matches(s TADSchedule, window int) bool {
	j := s.Jobs[window-1]
	return a.ScheduleID == s.ID && a.Window == window && a.Repository.ProjectID == s.Subject.Owner &&
		a.RunID == j.Run && a.Revision == j.Revision && a.Decision == j.Decision &&
		a.DueAt.Equal(j.Due) && a.IntentAt.Equal(j.Intent)
}

func (a TADAttempt) valid() bool {
	return a.RunID.Valid() && ValidTADWindow(a.ScheduleID, a.Window) && a.Revision > a.Decision &&
		a.Control > 0 && a.Repository.Valid() && validTADRoute(a.Route) &&
		validTADTime(a.DueAt) && validTADTime(a.IntentAt) && validTADTime(a.ReservedAt) &&
		!a.ReservedAt.Before(a.IntentAt) && tadTimeAtOrAfter(a.LaunchAt, a.ReservedAt) &&
		tadTimeAtOrAfter(a.FinishedAt, laterTime(a.ReservedAt, a.LaunchAt)) &&
		(a.ObservedAt.IsZero() || a.ObservedAt.Equal(a.FinishedAt) && !a.LaunchAt.IsZero() && a.Evidence != nil) &&
		len(a.Readings) <= 8 && validInboxText(a.Reason, 512, false) &&
		(a.Evidence == nil || a.Evidence.ID.Valid() && a.Evidence.Version > 0) && a.validOutcome()
}

func tadTimeAtOrAfter(at, minimum time.Time) bool {
	return at.IsZero() || validTADTime(at) && !at.Before(minimum)
}

func (a TADAttempt) validOutcome() bool {
	switch a.Outcome {
	case "":
		return a.FinishedAt.IsZero() && a.Evidence == nil && len(a.Readings) == 0 && a.Reason == ""
	case TADUncertain:
		return !a.LaunchAt.IsZero() && len(a.Readings) == 0 && a.Reason != ""
	case TADPassed, TADPartial, TADDefect, TADHistorical, TADInconclusive:
		return !a.FinishedAt.IsZero()
	default:
		return false
	}
}

func validTADRoute(route config.Route) bool {
	return (route.Harness == config.Codex || route.Harness == config.ClaudeCode) &&
		(route.Model == "" || tadLine(route.Model, 256))
}

func (r TADReading) Valid() bool {
	return ValidProbeText(r.Deployment) && validBuildOID(r.Revision) && tadLine(r.Environment, 256) &&
		tadLine(r.Service, 128) && tadLine(r.Value, 128)
}
