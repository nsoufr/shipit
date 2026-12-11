package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestDailyReportsCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	sessionOK(t, os.MkdirAll(f.data, 0700))
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, func() time.Time {
		return time.Date(2025, 3, 9, 5, 0, 0, 0, time.UTC)
	})
	_, err = local.CreateProject(owner.ID, tracking.ProjectDraft{Name: "Daily reports"})
	sessionOK(t, err)
	_, err = local.CreateTask(owner.ID, tracking.NewTask{Title: "Queued on the DST boundary"})
	sessionOK(t, err)
	sessionOK(t, db.Close())

	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	args := []string{"report", "daily", "--repo", repo, "--date", "2025-03-09", "--timezone", "America/New_York"}
	human := f.call(t, args...)
	if human.code != 0 || !strings.Contains(human.out, "2025-03-09") || !strings.Contains(human.out, "queued 82800.000s") {
		t.Fatalf("daily report did not count the 23-hour calendar day: %+v", human)
	}
	day := successJSON[tracking.DailyReport](t, f, args...)
	if !day.CompleteDay || day.DayEnd.Sub(day.DayStart) != 23*time.Hour || !day.Metrics.CaughtUp ||
		day.Metrics.Phases[0].StatusSeconds[tracking.StatusQueued] != 82800 || day.Metrics.ProjectID != owner.ID {
		t.Fatalf("daily JSON lost its scope or metrics: %+v", day)
	}
	state := f.call(t, "report", "daily", "schedule", "show", "--repo", repo)
	if state.code != 0 || !strings.Contains(state.out, "disabled") {
		t.Fatalf("project registration unexpectedly enabled reports: %+v", state)
	}
	for _, options := range [][]string{
		{"--date", "2025-03-09"},
		{"--date", "2025-03-09", "--timezone", "Local"},
		{"--date", "2025-03-09", "--timezone", "No/Such_Zone"},
		{"--date", "9999-01-01", "--timezone", "UTC"},
	} {
		base := []string{"--json", "report", "daily", "--repo", repo}
		jsonError(t, f.call(t, append(base, options...)...), 4, "invalid_input")
	}
	jsonError(t, f.call(t, "--json", "report", "daily", "--repo", repo, "--date", "2011-12-30", "--timezone", "Pacific/Apia"), 4, "daily_calendar")

}

func TestDailyReportCLIUsage(t *testing.T) {
	f := newCLIFixture(t)
	for _, args := range [][]string{
		{"report", "--help"},
		{"report", "daily", "--help"},
		{"report", "daily", "schedule", "--help"},
		{"report", "daily", "published", "--help"},
	} {
		result := f.call(t, args...)
		if result.code != 0 || !strings.Contains(result.out, "report daily") {
			t.Fatalf("missing help for %q: %+v", args, result)
		}
	}
	for _, args := range [][]string{
		{"report", "weekly"},
		{"report", "daily", "extra"},
		{"report", "daily", "--timezone", ""},
		{"report", "daily", "--date", ""},
		{"report", "daily", "--project-id", "fixture", "--repo", "/tmp"},
		{"report", "daily", "schedule", "set", "--at", "09:00"},
		{"report", "daily", "schedule", "enable", "--at", "09:00"},
		{"report", "daily", "schedule", "bogus"},
		{"report", "daily", "published"},
	} {
		jsonError(t, f.call(t, append([]string{"--json"}, args...)...), 2, "invalid_arguments")
	}
}

func TestDailyReportsCLIScheduled(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	sessionOK(t, os.MkdirAll(f.data, 0700))
	sessionOK(t, os.MkdirAll(f.config, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"), []byte(`{"version":1,"backend":"todoist"}`), 0600))
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, func() time.Time {
		return time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC)
	})
	_, err = local.CreateProject(owner.ID, tracking.ProjectDraft{Name: "Scheduled reports"})
	sessionOK(t, err)
	_, err = local.ChangeDailySchedule(t.Context(), tracking.DailyScheduleChange{
		ProjectID: owner.ID, Action: tracking.DailyScheduleSet, LocalTime: "00:00", Timezone: "UTC",
	})
	sessionOK(t, err)
	_, err = local.ChangeDailySchedule(t.Context(), tracking.DailyScheduleChange{ProjectID: owner.ID, Action: tracking.DailyScheduleEnable})
	sessionOK(t, err)
	sessionOK(t, db.Close())

	schedule := func(action string, options ...string) tracking.DailySchedule {
		t.Helper()
		args := []string{"report", "daily", "schedule", action, "--repo", repo}
		return successJSON[tracking.DailySchedule](t, f, append(args, options...)...)
	}
	list := func(filter ...string) tracking.Page[tracking.InboxEntry] {
		t.Helper()
		args := []string{"inbox", "list", "--repo", repo}
		return successJSON[tracking.Page[tracking.InboxEntry]](t, f, append(args, filter...)...)
	}
	stop := f.startDaemon(t, "daemon")
	jsonError(t, f.call(t, "--json", "task", "list", "--repo", repo), 1, "unsupported_backend")
	entry := waitDailyCLIInbox(t, list)
	inboxID := string(entry.ID)
	if entry.Read != nil || entry.Resolution != nil || entry.Kind != tracking.InboxNotification ||
		!strings.Contains(entry.Message, "Daily report") || !strings.Contains(entry.ActionHint, inboxID) {
		t.Fatalf("scheduled report did not reach the inbox as an unread notification: %+v", entry)
	}
	publishedArgs := []string{"report", "daily", "published", "--inbox-id", inboxID, "--repo", repo}
	published := successJSON[tracking.PublishedDailyReport](t, f, publishedArgs...)
	if !published.CompleteDay || published.Timezone != "UTC" || published.ScheduleVersion != 2 ||
		published.PublishedAt != entry.CreatedAt || published.ScheduledAt != published.DayEnd {
		t.Fatalf("wrong original publication metadata: %+v", published)
	}
	human := f.call(t, publishedArgs...)
	if human.code != 0 || !strings.Contains(human.out, "Published ") || !strings.Contains(human.out, "scheduled ") {
		t.Fatalf("missing publication times: %+v", human)
	}
	shown := f.call(t, "report", "daily", "schedule", "show", "--repo", repo)
	if shown.code != 0 || !strings.Contains(shown.out, "enabled") || !strings.Contains(shown.out, published.Date) {
		t.Fatalf("published date absent from human schedule: %+v", shown)
	}
	page := list("--unread", "--unresolved")
	if len(page.Items) != 1 || page.Items[0].ID != entry.ID {
		t.Fatalf("reading the snapshot changed inbox state: %+v", page)
	}
	if changed := schedule("set", "--at", "09:30", "--timezone", "America/Sao_Paulo"); !changed.Enabled || changed.Version != 3 {
		t.Fatalf("editing an active schedule lost opt-in or version: %+v", changed)
	}
	if disabled := schedule("disable"); disabled.Enabled || disabled.Version != 4 {
		t.Fatalf("disable did not fence the running schedule: %+v", disabled)
	}
	if enabled := schedule("enable"); !enabled.Enabled || enabled.Version != 5 {
		t.Fatalf("explicit enable failed: %+v", enabled)
	}
	if repeated := schedule("enable"); repeated.Version != 5 {
		t.Fatalf("enable replay changed version: %+v", repeated)
	}
	defaultView := successJSON[tracking.DailyReport](t, f, "report", "daily", "--repo", repo)
	if defaultView.Timezone != "America/Sao_Paulo" || !defaultView.CompleteDay {
		t.Fatalf("on-demand default lost the schedule zone: %+v", defaultView)
	}
	control := successJSON[tracking.ExecutionControl](t, f, "project", "execution", "get", "--repo", repo)
	if control.State != tracking.ExecutionPaused || control.Revision != 0 {
		t.Fatalf("report generation changed execution authority: %+v", control)
	}
	stop(syscall.SIGTERM)

	stop = f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	if reopened := successJSON[tracking.PublishedDailyReport](t, f, publishedArgs...); !reflect.DeepEqual(published, reopened) {
		t.Fatalf("reconfiguration or restart mutated publication: %+v -> %+v", published, reopened)
	}
	if page := list(); len(page.Items) != 1 || page.Items[0].ID != entry.ID {
		t.Fatalf("restart duplicated the scheduled item: %+v", page)
	}
	t.Log("read the immutable on-time-slot report through actual CLI and daemon restart while execution remained paused")
}

func waitDailyCLIInbox(t *testing.T, list func(...string) tracking.Page[tracking.InboxEntry]) tracking.InboxEntry {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		page := list()
		if len(page.Items) == 1 {
			return page.Items[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("daemon did not publish the latest due report on startup")
	return tracking.InboxEntry{}
}

func TestDailyReportCLIUnavailableMetricsAndInvalidScope(t *testing.T) {
	f, listener := newCLIFixture(t).withPeer(t, "daily-budget")
	done := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
		if req.Method != "report.daily" {
			return fmt.Errorf("unexpected report method %q", req.Method)
		}
		return json.NewEncoder(conn).Encode(map[string]any{"version": 1, "error": "metrics_evidence_limit"})
	})
	valid := []string{"report", "daily", "--project-id", strings.Repeat("a", 64), "--timezone", "UTC"}
	badDir := f.call(t, append([]string{"--runtime-dir", "relative"}, valid...)...)
	if badDir.code == 0 || badDir.errOut == "" {
		t.Fatalf("relative daemon runtime path was accepted: %+v", badDir)
	}
	badRepo := f.call(t, "report", "daily", "--repo", filepath.Join(f.root, "missing"), "--timezone", "UTC")
	if badRepo.code == 0 || badRepo.errOut == "" {
		t.Fatalf("invalid repository selection was accepted: %+v", badRepo)
	}
	result := f.call(t, append([]string{"--json"}, valid...)...)
	done()
	jsonError(t, result, 1, "metrics_evidence_limit")
	if strings.Contains(result.out, "delivered") {
		t.Fatalf("retrieval limit displayed counters: %+v", result)
	}
}
