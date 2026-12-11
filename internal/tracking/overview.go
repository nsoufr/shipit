package tracking

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

var overviewPhases = []Phase{PhaseBacklog, PhaseShaping, PhaseBuild, PhaseQA, PhaseShip, PhaseTAD}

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
	Phase     Phase  `json:"phase,omitempty"`
	TaskID    TaskID `json:"task_id"`
	Revision  uint64 `json:"revision"`
	Title     string `json:"title"`
	Status    Status `json:"status"`
	Summary   string `json:"summary,omitempty"`
	Attention bool   `json:"attention,omitempty"`
	FlowCard  bool   `json:"flow_card,omitempty"`
	// Decisions are the decisions the canonical task's state allows, from
	// the same check that records them. A delivered task has none.
	Decisions []DecisionAction `json:"decisions,omitempty"`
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
	PhaseCounts  map[Phase]int `json:"phase_counts,omitempty"`
	FlowPhases   []string      `json:"flow_phases,omitempty"`
	FlowTADCount int           `json:"flow_tad_count,omitempty"`
}

func (s OverviewSnapshot) Matches(q OverviewRequest) bool {
	if s.OverviewRequest != q || s.Name == "" || len(s.Name) > overviewTitleBytes || s.At.IsZero() || s.Cards == nil || len(s.Cards) > overviewPageSize ||
		s.Next != "" && (!s.Next.Valid() || s.Next <= q.After) {
		return false
	}
	previous := q.After
	for _, card := range s.Cards {
		if !card.TaskID.Valid() || card.TaskID <= previous || s.Next != "" && card.TaskID > s.Next ||
			card.Title == "" || len(card.Title) > overviewTitleBytes || len(card.Summary) > overviewTitleBytes || card.Revision == 0 || !slices.Contains([]Status{
			StatusQueued, StatusRunning, StatusWaitingForUser, StatusBlocked, StatusFailed, StatusComplete}, card.Status) ||
			slices.ContainsFunc(card.Decisions, func(a DecisionAction) bool { return !a.valid() }) {
			return false
		}
		if q.Phase == "overview" && !flow.ValidName(string(card.Phase)) || q.Phase != "overview" && card.Phase != "" {
			return false
		}
		previous = card.TaskID
	}
	if !s.validCounts() {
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
	if len(s.FlowPhases) == 0 {
		return slices.Contains(overviewPhases, s.Phase) && validPhaseCounts(s.PhaseCounts, s.Phase, len(s.Cards), s.FlowTADCount)
	}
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

// validPhaseCounts accepts absent counts or exactly one bounded count per
// phase. Every task has one placement before TAD, and a TAD card always
// belongs to a task displayed as delivered in Ship.
func validPhaseCounts(counts map[Phase]int, phase Phase, cards, flowTAD int) bool {
	if counts == nil {
		return true
	}
	if len(counts) != len(overviewPhases) {
		return false
	}
	tasks := 0
	for _, p := range overviewPhases {
		n, ok := counts[p]
		if !ok || n < 0 || n > overviewCountLimit {
			return false
		}
		if p != PhaseTAD {
			tasks += n
		}
	}
	return flowTAD >= 0 && flowTAD <= counts[PhaseTAD] && tasks+flowTAD <= overviewCountLimit &&
		counts[PhaseTAD]-flowTAD <= counts[PhaseShip] && counts[phase] >= cards
}

func (l *Local) Overview(ctx context.Context, q OverviewRequest) (OverviewSnapshot, error) {
	return l.overview(ctx, q, nil, flow.Default())
}

func (l *Local) OverviewWithFlow(ctx context.Context, q OverviewRequest, definition flow.Definition) (OverviewSnapshot, error) {
	return l.overview(ctx, q, definition.Names(), definition)
}

func (l *Local) overview(ctx context.Context, q OverviewRequest, names []string, definition flow.Definition) (OverviewSnapshot, error) {
	known := slices.Contains(overviewPhases, q.Phase)
	if names != nil {
		known = q.Phase == "overview" || slices.Contains(names, string(q.Phase))
	}
	if !q.Valid() || !known {
		return OverviewSnapshot{}, ErrInvalid
	}
	result := OverviewSnapshot{OverviewRequest: q, FlowPhases: names, At: l.now().UTC(), Cards: []OverviewCard{}}
	boardCtx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
	defer cancel()
	err := l.db.ReadRecords(func(view store.RecordView) error {
		if err := readOverview(boardCtx, view, &result); err != nil {
			return err
		}
		if names == nil {
			result.PhaseCounts = overviewCounts(boardCtx, view, q.ProjectID, overviewCountLimit, &result.FlowTADCount)
		} else {
			result.PhaseCounts = overviewCountsForFlow(boardCtx, view, q.ProjectID, overviewCountLimit, names)
		}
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

func readOverview(ctx context.Context, view store.RecordView, result *OverviewSnapshot) error {
	db := &overviewReader{Context: ctx, RecordView: view, remaining: 16 << 20}
	owner, _, err := readProject(db, result.ProjectID)
	if err != nil {
		return err
	}
	result.Name = overviewTitle(owner.Name)
	graph, _, err := readTaskGraph(db, owner.ID)
	if err != nil {
		return err
	}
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
			card, err := result.card(db, graph, task)
			if err != nil {
				// The project already resolved. A missing linked record is
				// incomplete evidence, not a missing project.
				return inboxReferenceError(err)
			}
			if card.TaskID != "" {
				result.Cards = append(result.Cards, card)
			}
		}
		if len(records) < batch {
			return nil
		}
	}
}

func (s OverviewSnapshot) card(db recordGetter, graph taskGraph, task Task) (OverviewCard, error) {
	if s.FlowPhases == nil {
		return overviewCard(db, graph, task, s.Phase)
	}
	if s.Phase != "overview" && s.Phase != task.Phase {
		return OverviewCard{}, nil
	}
	card := OverviewCard{TaskID: task.ID, Revision: task.Revision, Title: overviewTitle(task.Title), Status: task.Status, FlowCard: task.FlowCard}
	if s.Phase == "overview" {
		card.Phase = task.Phase
	}
	return card, nil
}

// overviewCounts places every project task with the same rules as the
// board. It uses its own evidence budget and returns nil, never a partial
// count, when the scan exceeds limit tasks or any read fails.
func overviewCounts(ctx context.Context, view store.RecordView, owner project.ID, limit int, flowTAD ...*int) map[Phase]int {
	return overviewCountsForFlow(ctx, view, owner, limit, nil, flowTAD...)
}

func overviewCountsForFlow(ctx context.Context, view store.RecordView, owner project.ID, limit int, names []string, flowTAD ...*int) map[Phase]int {
	db := &overviewReader{Context: ctx, RecordView: view, remaining: 16 << 20}
	graph, _, err := readTaskGraph(db, owner)
	if err != nil {
		return nil
	}
	counts := make(map[Phase]int, len(overviewPhases))
	flowTADCount := 0
	if names == nil {
		for _, phase := range overviewPhases {
			counts[phase] = 0
		}
	} else {
		counts["overview"] = 0
		for _, name := range names {
			counts[Phase(name)] = 0
		}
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
			if names != nil {
				counts["overview"]++
				if _, visible := counts[task.Phase]; visible {
					counts[task.Phase]++
				}
				continue
			}
			// Generic cards from a previous flow are only shown when the
			// project has a custom overview.
			if task.FlowCard && !slices.Contains(overviewPhases, task.Phase) {
				continue
			}
			placed, err := placeOverview(db, graph, task, true)
			if err != nil {
				return nil
			}
			counts[placed.phase]++
			if placed.phase == PhaseTAD {
				flowTADCount++
			}
			if placed.monitoring.TaskID != "" {
				counts[PhaseTAD]++
			}
		}
		if len(records) < 8 {
			if len(flowTAD) != 0 {
				*flowTAD[0] = flowTADCount
			}
			return counts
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

func overviewCard(db recordGetter, graph taskGraph, task Task, phase Phase) (OverviewCard, error) {
	if phase != task.Phase && phase != PhaseShip && phase != PhaseTAD {
		return OverviewCard{}, nil
	}
	placed, err := placeOverview(db, graph, task, phase == PhaseTAD)
	switch {
	case err != nil:
		return OverviewCard{}, err
	case phase == PhaseTAD && !task.FlowCard:
		return placed.monitoring, nil
	case phase != placed.phase:
		return OverviewCard{}, nil
	}
	return placed.card, nil
}

// overviewPlacement is the single display placement of one task before TAD,
// plus its independent monitoring card when one was requested and exists.
type overviewPlacement struct {
	phase      Phase
	card       OverviewCard
	monitoring OverviewCard
}

func placeOverview(db recordGetter, graph taskGraph, task Task, monitoring bool) (overviewPlacement, error) {
	card := OverviewCard{TaskID: task.ID, Revision: task.Revision, Title: overviewTitle(task.Title), Status: task.Status, FlowCard: task.FlowCard}
	placed := overviewPlacement{phase: task.Phase, card: card}
	if task.FlowCard {
		return placed, nil
	}
	delivery, err := inspectDeliveryGraph(db, task, graph)
	if err != nil {
		return overviewPlacement{}, err
	}
	if delivery.State != DeliveryDeployed {
		placed.card.Decisions = AllowedDecisions(task)
		if task.CompletedOutside() {
			placed.card.Summary = "Done outside Shipit"
		}
		return placed, nil
	}
	if monitoring && !delivery.Aggregate {
		if placed.monitoring, err = overviewMonitoring(db, task, delivery, card); err != nil {
			return overviewPlacement{}, err
		}
	}
	placed.phase = PhaseShip
	placed.card.Status, placed.card.Summary = StatusComplete, "Delivered"
	switch {
	case delivery.Aggregate:
		placed.card.Summary += " · aggregate"
	case task.ExternalReview:
		placed.card.Summary += " · external PR"
	}
	return placed, nil
}

func overviewMonitoring(db recordGetter, task Task, delivery DeliveryOutcome, card OverviewCard) (OverviewCard, error) {
	schedule, err := readTADActive(db, task.ProjectID, task.ID)
	if err != nil || schedule.ID == "" || schedule.Attempt != delivery.Attempt || schedule.DeploymentID != delivery.DeploymentID {
		return OverviewCard{}, err
	}
	head, err := readTADPlanHead(db, task.ProjectID, task.ID)
	if err != nil {
		return OverviewCard{}, err
	}
	if schedule.PlanVersion != 0 && head.Version == 0 {
		return OverviewCard{}, store.ErrCorrupt
	}
	source, err := readTADSource(db, task)
	if err != nil || schedule.PlanVersion != head.Version || schedule.Source != source ||
		head.Version != 0 && !head.matches(task, source) {
		return OverviewCard{}, err
	}
	var next, last time.Time
	var outcome TADOutcome
	var skipped, incomplete int
	var status Status
	for i, job := range schedule.Jobs {
		if job.State == TADSuperseded {
			continue
		}
		position, attempt, err := overviewWindow(db, schedule, head, i, job)
		if err != nil {
			return OverviewCard{}, err
		}
		if overviewRank[position] > overviewRank[status] {
			status = position
		}
		if position == StatusQueued && (next.IsZero() || job.Intent.Before(next)) {
			next = job.Intent
		}
		if attempt.Outcome != "" && (last.IsZero() || !attempt.FinishedAt.Before(last)) {
			last, outcome = attempt.FinishedAt, attempt.Outcome
		}
		if job.State == TADSkipped {
			skipped++
		}
		if position == StatusFailed || attempt.Outcome == TADUncertain {
			incomplete++
		}
	}
	if status == "" {
		return OverviewCard{}, nil
	}
	card.Status, card.Summary = status, "Monitoring"
	if len(schedule.Gaps) != 0 {
		card.Attention = true
		card.Summary += " · setup incomplete"
	} else {
		proof, err := readDeliveryReceipt(db, deliveryReceipt{Subject: schedule.Subject, Attempt: schedule.Attempt,
			DeploymentID: schedule.DeploymentID, ObservedAt: schedule.ConfirmedAt})
		if err != nil {
			return OverviewCard{}, err
		}
		if gap := tadExecutionGap(head, proof); gap != "" {
			card.Attention = true
			card.Summary += " · " + gap
			if card.Status == StatusQueued {
				card.Status = StatusBlocked
			}
		}
	}
	if !next.IsZero() {
		card.Summary += " · next intent " + next.UTC().Format("Jan 02 15:04Z")
	}
	if outcome != "" {
		card.Summary += " · latest " + string(outcome)
	}
	if incomplete+skipped != 0 {
		card.Attention = true
		card.Summary += fmt.Sprintf(" · %d failed/incomplete, %d skipped", incomplete, skipped)
	}
	return card, nil
}

var overviewRank = map[Status]int{StatusComplete: 1, StatusFailed: 2, StatusQueued: 3, StatusBlocked: 4, StatusWaitingForUser: 5, StatusRunning: 6}

func overviewWindow(db recordGetter, schedule TADSchedule, plan TADPlan, i int, job TADJob) (Status, TADAttempt, error) {
	switch job.State {
	case TADScheduled, TADRequested:
		return StatusQueued, TADAttempt{}, nil
	case TADSetupGap:
		return StatusBlocked, TADAttempt{}, nil
	case TADMissed:
		return StatusWaitingForUser, TADAttempt{}, nil
	case TADSkipped:
		return StatusComplete, TADAttempt{}, nil
	default: // The caller has excluded superseded jobs from a validated schedule.
		attempt, err := readTADAttempt(db, schedule.Subject.Owner, job.Run)
		if err != nil || !attempt.matches(schedule, i+1) {
			return "", attempt, errors.Join(store.ErrCorrupt, err)
		}
		switch {
		case attempt.Outcome == "" && attempt.LaunchAt.IsZero():
			return StatusQueued, attempt, nil
		case attempt.Outcome == "":
			return StatusRunning, attempt, nil
		case attempt.Outcome == TADUncertain:
			return StatusBlocked, attempt, nil
		default:
			checks, err := overviewAttemptChecks(db, schedule, plan, attempt)
			if err != nil {
				return "", attempt, err
			}
			if attempt.Outcome == TADPassed {
				if len(checks) == 0 || len(checks) != len(plan.Checks) || slices.ContainsFunc(checks, func(outcome TADOutcome) bool {
					return outcome != TADPassed
				}) {
					return "", attempt, store.ErrCorrupt
				}
				return StatusComplete, attempt, nil
			}
			return StatusFailed, attempt, nil
		}
	}
}

func overviewAttemptChecks(view recordGetter, schedule TADSchedule, plan TADPlan, attempt TADAttempt) ([]TADOutcome, error) {
	var checks []TADOutcome
	if attempt.Outcome == TADPassed || attempt.Outcome == TADDefect || attempt.Outcome == TADPartial {
		if attempt.ObservedAt.IsZero() || len(attempt.Readings) != len(plan.Checks) {
			return nil, store.ErrCorrupt
		}
		for i, finding := range attempt.Readings {
			check := plan.Checks[i]
			if finding.Outcome != TADPassed && finding.Outcome != TADDefect {
				continue
			}
			if finding.Check != check.ID || finding.Reading == nil ||
				finding.Reading.Deployment != schedule.DeploymentID || finding.Reading.Revision != schedule.Subject.MergedRevision ||
				finding.Reading.Environment != plan.Environment || finding.Reading.Service != check.Service {
				return nil, store.ErrCorrupt
			}
			key := tadDefectKey(schedule, plan, check)
			value := check.Expected
			if finding.Outcome == TADDefect {
				link, err := deliveryRecord[tadDefectLink](view, tadDefects, key)
				if err != nil || !finding.DefectTask.Valid() || finding.DefectTask != link.Task {
					return nil, store.ErrCorrupt
				}
				value = check.Defect
			}
			if finding.Reading.Value != value {
				return nil, store.ErrCorrupt
			}
			checks = append(checks, finding.Outcome)
		}
	}
	return checks, nil
}
