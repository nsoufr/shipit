package tracking

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	overviewPageSize   = 250
	overviewTitleBytes = 1024
	// overviewCountLimit bounds the whole-project task scan behind the
	// per-phase counts. Larger projects publish no counts.
	overviewCountLimit = 2000
	// The board's flow figures cover seven days to the snapshot minute.
	overviewFlowWindow = 7 * 24 * time.Hour
)

var ErrOverviewLimit = errors.New("overview exceeds its relationship or evidence read budget")

// OverviewRequest scans the next bounded range of task IDs for one display
// phase. A range can contain no cards even though more source tasks exist.
type OverviewRequest struct {
	ProjectID project.ID `json:"project_id"`
	Phase     Phase      `json:"phase"`
	After     TaskID     `json:"after"`
}

func (q OverviewRequest) Valid() bool {
	return q.ProjectID.Valid() &&
		flow.ValidName(string(q.Phase)) &&
		(q.After == "" || q.After.Valid())
}

type OverviewCard struct {
	Retry            AutopilotRetry `json:"retry,omitzero"`
	FailedRuns       RunCount       `json:"failed_runs,omitzero"`
	PrerequisiteWait string         `json:"prerequisite_wait,omitempty"`
	Phase            Phase          `json:"phase,omitempty"`
	TaskID           TaskID         `json:"task_id"`
	Revision         uint64         `json:"revision"`
	Title            string         `json:"title"`
	Status           Status         `json:"status"`
	Summary          string         `json:"summary,omitempty"`
	Attention        bool           `json:"attention,omitempty"`
	FlowCard         bool           `json:"flow_card,omitempty"`
	// Pinned reports the operator's board pin of the task. Older daemons
	// omit it, which shows every card unpinned.
	Pinned bool `json:"pinned,omitempty"`
	// UpdatedAt is the task's last update, read with the card. Older daemons
	// omit it, which keeps the board in ID order.
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

type OverviewSnapshot struct {
	OverviewRequest
	Name    string         `json:"project_name"`
	At      time.Time      `json:"as_of"`
	Cards   []OverviewCard `json:"cards"`
	Next    TaskID         `json:"next,omitempty"`
	Metrics *MetricsReport `json:"metrics,omitempty"`
	// PhaseCounts holds the number of cards each phase displays across all
	// pages, read in the same transaction as Cards. It is absent from older
	// daemons and whenever the bounded count read cannot complete.
	PhaseCounts   map[Phase]int       `json:"phase_counts,omitempty"`
	PhaseStatuses map[string][]string `json:"phase_statuses,omitempty"`
	FlowPhases    []string            `json:"flow_phases,omitempty"`
	// OpenInbox counts the project's unresolved inbox entries, read in the
	// same transaction as Cards. It is nil from older daemons, which the
	// board shows as unknown.
	OpenInbox *int `json:"open_inbox,omitempty"`
}

func (s OverviewSnapshot) Matches(q OverviewRequest) bool {
	if s.OverviewRequest != q || s.Name == "" || len(s.Name) > overviewTitleBytes || s.At.IsZero() || s.Cards == nil || len(s.Cards) > overviewPageSize ||
		s.Next != "" && (!s.Next.Valid() || s.Next <= q.After) {
		return false
	}
	previous := q.After
	for _, card := range s.Cards {
		phase := q.Phase
		if phase == "overview" {
			phase = card.Phase
		}
		if !card.TaskID.Valid() || card.TaskID <= previous || s.Next != "" && card.TaskID > s.Next ||
			card.Title == "" || len(card.Title) > overviewTitleBytes || len(card.Summary) > overviewTitleBytes || card.Revision == 0 || !card.Retry.valid() || !card.FailedRuns.Valid() || len(card.PrerequisiteWait) > overviewTitleBytes || !flow.ValidStatus(string(card.Status)) && !slices.Contains(s.PhaseStatuses[string(phase)], string(card.Status)) {
			return false
		}
		if q.Phase == "overview" && !flow.ValidName(string(card.Phase)) || q.Phase != "overview" && card.Phase != "" {
			return false
		}
		previous = card.TaskID
	}
	if !s.validCounts() || s.OpenInbox != nil && (*s.OpenInbox < 0 || *s.OpenInbox > overviewCountLimit) {
		return false
	}
	if r := s.Metrics; r != nil {
		end := s.At.UTC().Truncate(time.Minute)
		return r.ProjectID == q.ProjectID && r.To.Equal(end) && r.From.Equal(end.Add(-overviewFlowWindow)) &&
			!r.AsOf.Before(r.To) && r.EvidenceWatermark <= r.SourceWatermark &&
			r.CaughtUp == (r.EvidenceWatermark == r.SourceWatermark) && r.CaughtUp == (r.MetricsValues != nil)
	}
	return true
}

func (s OverviewSnapshot) validCounts() bool {
	if s.Phase != "overview" && !slices.Contains(s.FlowPhases, string(s.Phase)) {
		return false
	}
	if s.PhaseCounts == nil {
		return true
	}
	total := 0
	for _, name := range s.FlowPhases {
		count, ok := s.PhaseCounts[Phase(name)]
		if !ok || count < 0 || count > overviewCountLimit {
			return false
		}
		total += count
	}
	all := s.PhaseCounts["overview"]
	return len(s.PhaseCounts) == len(s.FlowPhases)+1 && total <= all && all <= overviewCountLimit &&
		s.PhaseCounts[s.Phase] >= len(s.Cards)
}

func (l *Local) Overview(ctx context.Context, q OverviewRequest) (OverviewSnapshot, error) {
	return l.OverviewWithFlow(ctx, q, flow.Default())
}

func (l *Local) OverviewWithFlow(ctx context.Context, q OverviewRequest, definition flow.Definition) (OverviewSnapshot, error) {
	if !q.Valid() {
		return OverviewSnapshot{}, ErrInvalid
	}
	result := OverviewSnapshot{OverviewRequest: q, At: l.now().UTC(), Cards: []OverviewCard{}}
	boardCtx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	err := l.db.ReadRecords(func(view store.RecordView) error {
		effective, err := readEffectiveFlow(view, FlowView{ProjectID: q.ProjectID, Definition: definition})
		if err != nil {
			return err
		}
		definition = effective.Definition
		names := definition.Names()
		if q.Phase != "overview" && !slices.Contains(names, string(q.Phase)) {
			return ErrInvalid
		}
		result.FlowPhases, result.PhaseStatuses = names, make(map[string][]string)
		for _, phase := range definition.Phases {
			if phase.Statuses != nil {
				result.PhaseStatuses[phase.Name] = phase.EffectiveStatuses()
			}
		}
		if err := readOverview(boardCtx, view, &result, definition); err != nil {
			return err
		}
		result.PhaseCounts = overviewCountsForFlow(boardCtx, view, q.ProjectID, overviewCountLimit, names)
		result.OpenInbox = overviewOpenInbox(boardCtx, view, q.ProjectID, overviewCountLimit)
		return nil
	})
	if err != nil {
		return OverviewSnapshot{}, err
	}
	// The metrics projection has its own budget and transaction. Its partial
	// or failed read must leave the board usable.
	metricsCtx, cancelMetrics := context.WithTimeout(ctx, 850*time.Millisecond)
	defer cancelMetrics()
	end := result.At.Truncate(time.Minute)
	report, err := l.QueryMetricsWithFlow(metricsCtx, MetricsQuery{ProjectID: q.ProjectID, From: end.Add(-overviewFlowWindow), To: end}, definition)
	if err == nil {
		result.Metrics = &report
	}
	return result, nil
}

type overviewReader struct {
	context.Context
	store.RecordView
	remaining int
}

func (r *overviewReader) Get(namespace, key string) ([]byte, error) {
	if err := r.Err(); err != nil {
		return nil, err
	}
	raw, err := r.RecordView.Get(namespace, key)
	return raw, errors.Join(err, r.consume(raw))
}

func (r *overviewReader) consume(raw []byte) error {
	r.remaining -= 256 + len(raw)
	if r.remaining < 0 {
		return ErrOverviewLimit
	}
	return r.Err()
}

func readOverview(ctx context.Context, view store.RecordView, result *OverviewSnapshot, definition flow.Definition) error {
	db := &overviewReader{Context: ctx, RecordView: view, remaining: 16 << 20}
	owner, _, err := readProject(db, result.ProjectID)
	if err != nil {
		return err
	}
	result.Name = overviewTitle(owner.Name)
	rule := prerequisiteRule(definition)
	dependencies := sync.OnceValues(func() (taskGraph, error) {
		graph, _, err := readTaskGraphScoped(db, owner.ID, false)
		return graph, err
	})
	namespace := taskNamespace(owner.ID)
	after := string(result.After)
	// Limit each copy from the record view and keep only compact cards. Use
	// one lookahead source record to distinguish a final page from a partial one.
	for remaining := overviewPageSize; ; {
		batch := min(8, remaining+1)
		records, err := view.Scan(namespace, after, batch)
		if err != nil {
			return err
		}
		for _, row := range records {
			if remaining == 0 {
				result.Next = TaskID(after)
				return nil
			}
			remaining--
			after = row.Key
			if err := db.consume(row.Value); err != nil {
				return err
			}
			task, err := decodeTask(namespace, row.Key, row.Value)
			if err != nil {
				return err
			}
			if err := validateSplitPublication(db, owner.ID, task.ID, task); err != nil {
				return err
			}
			card := result.card(task)
			if card.TaskID != "" {
				if card.Pinned, err = readCardPin(db, owner.ID, task.ID); err != nil {
					return err
				}
				if task.Status == StatusBlocked && task.PrerequisiteWait != "" {
					graph, err := dependencies()
					if err != nil {
						return err
					}
					for _, id := range graph.Dependencies[task.ID] {
						prerequisite, ready, err := autopilotPrerequisite(db, task, id, rule)
						if err != nil {
							return err
						}
						if !ready {
							card.PrerequisiteWait = fmt.Sprintf("%.8s · %s", id, prerequisite.Status)
							break
						}
					}
				}
				result.Cards = append(result.Cards, card)
			}
		}
		if len(records) < batch {
			return nil
		}
	}
}

func (s OverviewSnapshot) card(task Task) OverviewCard {
	if s.Phase != "overview" && s.Phase != task.Phase {
		return OverviewCard{}
	}
	card := OverviewCard{Retry: task.Retry, TaskID: task.ID, Revision: task.Revision, Title: overviewTitle(task.Title), Status: task.Status, FlowCard: task.FlowCard, UpdatedAt: task.UpdatedAt}
	if s.Phase == "overview" {
		card.Phase = task.Phase
	}
	if task.Status == StatusFailed {
		card.FailedRuns = task.FailedRuns
	}
	return card
}

// overviewCountsForFlow counts all canonical placements in the same read snapshot.
func overviewCountsForFlow(ctx context.Context, view store.RecordView, owner project.ID, limit int, names []string) map[Phase]int {
	db := &overviewReader{Context: ctx, RecordView: view, remaining: 16 << 20}
	counts := make(map[Phase]int, len(names)+1)
	counts["overview"] = 0
	for _, name := range names {
		counts[Phase(name)] = 0
	}
	namespace := taskNamespace(owner)
	for after, scanned := "", 0; ; {
		records, err := view.Scan(namespace, after, 8)
		if err != nil {
			return nil
		}
		for _, row := range records {
			after, scanned = row.Key, scanned+1
			if scanned > limit || db.consume(row.Value) != nil {
				return nil
			}
			task, err := decodeTask(namespace, row.Key, row.Value)
			if err != nil || validateSplitPublication(db, owner, task.ID, task) != nil {
				return nil
			}
			counts["overview"]++
			if _, visible := counts[task.Phase]; visible {
				counts[task.Phase]++
			}
		}
		if len(records) < 8 {
			return counts
		}
	}
}

// overviewOpenInbox counts the project's unresolved inbox entries in the same
// read snapshot. Read entries stay open. The count is nil when the bounded
// scan cannot complete, so the board shows it as unknown rather than wrong.
func overviewOpenInbox(ctx context.Context, view store.RecordView, owner project.ID, limit int) *int {
	db := &overviewReader{Context: ctx, RecordView: view, remaining: 16 << 20}
	namespace := inboxNamespace(owner)
	filter := InboxFilter{Unresolved: true}
	open := 0
	for after, scanned := "", 0; ; {
		records, err := view.Scan(namespace, after, 8)
		if err != nil {
			return nil
		}
		for _, row := range records {
			after, scanned = row.Key, scanned+1
			if scanned > limit || db.consume(row.Value) != nil {
				return nil
			}
			entry, err := decodeInboxEntry(namespace, row.Key, row.Value)
			if err != nil {
				return nil
			}
			if filter.Matches(entry) {
				open++
			}
		}
		if len(records) < 8 {
			return &open
		}
	}
}

func overviewTitle(title string) string {
	if len(title) <= overviewTitleBytes {
		return title
	}
	end := overviewTitleBytes - len("…")
	for !utf8.RuneStart(title[end]) {
		end--
	}
	return title[:end] + "…"
}
