package todoist

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const uuidWindow = 14 * 24 * time.Hour
const uuidReplayMargin = time.Minute

func (op operation) replaySafe(now time.Time) bool {
	return op.FirstAttempt.IsZero() || !now.Before(op.FirstAttempt) && now.Before(op.FirstAttempt.Add(uuidWindow-uuidReplayMargin))
}

const (
	superseded        = "superseded"
	taskCreateKind    = "item_add"
	commentCreateKind = "note_add"
)

type operation struct {
	ID            string
	Generation    string
	Account       ResourceID
	RemoteProject ResourceID
	Origin        string
	Task          tracking.TaskID
	Comment       tracking.CommentID
	Section       tracking.Phase `json:",omitempty"`
	Revision      uint64
	Source        string
	Baseline      tracking.TaskDraft
	Before        *writeObservation
	Position      placementState
	Body          string
	Entries       []journalCommand
	State         string
	Attempts      uint64
	FirstAttempt  time.Time
	Mapped        ResourceID
}

type journalCommand struct {
	Wire    string
	UUID    OperationID
	Temp    TempID
	Kind    string
	Type    string
	Receipt journalReceipt
}

type journalReceipt struct {
	UUID         OperationID `json:"uuid"`
	TempID       TempID      `json:"temp_id,omitempty"`
	ResourceID   ResourceID  `json:"resource_id,omitempty"`
	Outcome      Outcome     `json:"outcome,omitempty"`
	ErrorCode    int         `json:"error_code,omitzero"`
	HTTPStatus   int         `json:"http_status,omitzero"`
	RetryAfterNS int64       `json:"retry_after_ns,omitzero"`
	RetryAt      time.Time   `json:"retry_at,omitzero"`
}

func durableReceipt(r CommandResult) journalReceipt {
	return journalReceipt{r.UUID, r.TempID, r.ResourceID, r.Outcome, r.ErrorCode, r.HTTPStatus, int64(r.RetryAfter), r.RetryAt}
}

func (row connection) journalNamespace() string {
	return "todoist.journal." + string(row.Project)
}

func (row connection) unresolvedNamespace() string {
	return "todoist.unresolved." + providerKey(row.Origin, row.RemoteProject)
}

func (row connection) sameOrigin(op operation) bool {
	return op.Account == row.Account && op.Generation == row.Generation && op.Origin == row.Origin && op.RemoteProject == row.RemoteProject
}

func (b *Backend) plan(row connection, raw []byte, op operation, checks []store.Condition, commands ...Command) error {
	op.ID, op.State = newUUID(), pending
	op.Generation, op.Account, op.RemoteProject, op.Origin = row.Generation, row.Account, row.RemoteProject, row.Origin
	if _, _, err := encodeBatch(commands); err != nil {
		return err
	}
	for _, cmd := range commands {
		item := journalCommand{Wire: cmd.wire, UUID: cmd.uuid, Temp: cmd.temp, Type: cmd.kind}
		if cmd.creates == taskKind {
			item.Kind = taskCreateKind
		}
		if cmd.creates == commentKind {
			item.Kind = commentCreateKind
		}
		if cmd.creates == sectionKind {
			item.Kind = sectionCreateKind
		}
		op.Entries = append(op.Entries, item)
	}
	write := tracking.TodoistReplicaChange{Conditions: append(checks, connectionCheck(row.Project, raw),
		store.Condition{Namespace: row.journalNamespace(), Key: op.ID})}
	row.Active, row.State, row.Problem, row.NextAt = op.ID, pending, "", time.Time{}
	write.Put(row.journalNamespace(), op.ID, op)
	write.Put(connectionRecords, string(row.Project), row)
	return b.commit(row, "operation-journaled", write)
}

func (item journalCommand) command() (Command, error) {
	var wire struct {
		Type string         `json:"type"`
		UUID OperationID    `json:"uuid"`
		Temp TempID         `json:"temp_id"`
		Args jsontext.Value `json:"args"`
	}
	if json.Unmarshal([]byte(item.Wire), &wire, json.RejectUnknownMembers(true)) != nil ||
		wire.Type != item.Type || wire.UUID != item.UUID || wire.Temp != item.Temp || !uuid.MatchString(string(item.UUID)) ||
		len(wire.Args) < 2 || wire.Args[0] != '{' {
		return Command{}, store.ErrCorrupt
	}
	cmd := Command{kind: wire.Type, wire: item.Wire, uuid: item.UUID, temp: item.Temp}
	switch wire.Type {
	case taskCreateKind:
		cmd.creates = taskKind
	case commentCreateKind:
		cmd.creates = commentKind
	case sectionCreateKind:
		cmd.creates = sectionKind
	case "item_update", "item_move":
	default:
		return Command{}, store.ErrCorrupt
	}
	if cmd.creates != "" && (!uuid.MatchString(string(item.Temp)) || item.Kind != wire.Type) ||
		cmd.creates == "" && (item.Temp != "" || item.Kind != "") {
		return Command{}, store.ErrCorrupt
	}
	return cmd, nil
}

func (b *Backend) dispatchOperation(ctx context.Context, c *Client, row connection, raw []byte) error {
	op, before, err := readRow[operation](b.db, row.journalNamespace(), row.Active)
	if err != nil {
		return err
	}
	if before == nil || op.ID != row.Active || !row.sameOrigin(op) || len(op.Entries) == 0 {
		return store.ErrCorrupt
	}
	checks, current, err := b.operationSource(row, op)
	if err != nil {
		return err
	}
	now := b.now().UTC()
	if !current || !op.replaySafe(now) {
		return b.fenceOperation(row, raw, op, before, current, "")
	}

	var commands []Command
	for _, entry := range op.Entries {
		if entry.Receipt.Outcome == Succeeded || entry.Receipt.Outcome == Rejected && !row.Retry && entry.Receipt.HTTPStatus != 429 {
			continue
		}
		cmd, err := entry.command()
		if err != nil {
			return err
		}
		commands = append(commands, cmd)
	}
	if len(commands) == 0 {
		return b.fenceOperation(row, raw, op, before, true, "")
	}
	if op.Section != "" && (op.FirstAttempt.IsZero() || op.State == failed) {
		sections, err := c.ListSections(ctx, row.RemoteProject)
		if err != nil {
			return err
		}
		existing, err := matchingSection(sections, op.Section)
		if err != nil {
			return err
		}
		if existing != "" {
			return b.fenceOperation(row, raw, op, before, false, "")
		}
	}
	if op.Comment != "" {
		owner, err := b.currentNoteOwner(ctx, c, row, op.Task)
		if err != nil {
			return err
		}
		if owner.ProjectID != row.RemoteProject || owner.Deleted || owner.completed() {
			return b.fenceOperation(row, raw, op, before, true, owner.ID)
		}
	}
	if op.Before != nil {
		match, err := b.verifyWrite(ctx, c, row, op, commands)
		if err != nil {
			return err
		}
		if !match {
			return b.fenceOperation(row, raw, op, before, false, "")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now = b.now().UTC()
	if !op.replaySafe(now) {
		return b.fenceOperation(row, raw, op, before, true, "")
	}
	if op.FirstAttempt.IsZero() {
		op.FirstAttempt = now
	}
	op.Attempts++
	op.State = uncertain
	write := tracking.TodoistReplicaChange{Conditions: append(checks, connectionCheck(row.Project, raw),
		store.Condition{Namespace: row.journalNamespace(), Key: op.ID, Expected: before})}
	journal := write.Put(row.journalNamespace(), op.ID, op)
	if op.Section != "" {
		write.Put(row.sectionAttempts(), string(op.Section), op.ID)
	} else if op.Entries[0].Kind != "" {
		write.Put(row.unresolvedNamespace(), op.ID, op.Generation)
	}
	if err := b.commit(row, "operation-attempted", write); err != nil {
		return err
	}

	// Check again after the durable claim. A time jump or a stalled commit
	// must not turn an older identity into a fresh command attempt.
	if !op.replaySafe(b.now().UTC()) {
		return b.fenceOperation(row, raw, op, journal.Value, true, "")
	}
	receipts, requestErr := c.Execute(ctx, commands...)
	b.forgetAuthentication(row.Origin, requestErr)
	return b.finishOperation(row, op, journal.Value, receipts, requestErr)
}

func graphSource(graph tracking.TaskRelationships) string {
	return fmt.Sprintf("%s/%v", graph.ParentID, graph.ChildIDs)
}

func (b *Backend) operationSource(row connection, op operation) ([]store.Condition, bool, error) {
	if op.Section != "" {
		return nil, row.hasPhase(op.Section) && row.Sections[op.Section] == "", nil
	}
	task, graph, checks, err := b.local.TodoistTaskSource(row.Project, op.Task)
	if err != nil {
		return nil, false, err
	}
	return checks, task.Revision == op.Revision && graphSource(graph) == op.Source &&
		(op.Comment != "" || row.hasPhase(task.Phase)), nil
}

func (b *Backend) fenceOperation(row connection, raw []byte, op operation, before []byte, current bool, remoteOwner ResourceID) error {
	if op.FirstAttempt.IsZero() || op.State == failed && !current {
		op.State, row.Active, row.State = superseded, "", pending
		row.Reading = true
	} else if op.State == failed {
		row.Blocked, row.Active, row.State, row.Reading = op.ID, "", failed, true
	} else {
		op.State, row.State, row.Problem = uncertain, uncertain, "operation-fenced"
		row.Active = ""
		row.Blocked = op.ID
	}
	if !current && op.State == uncertain {
		row.Problem = "source-changed"
	}
	row.Retry, row.NextAt = false, time.Time{}
	write := tracking.TodoistReplicaChange{Conditions: []store.Condition{connectionCheck(row.Project, raw),
		{Namespace: row.journalNamespace(), Key: op.ID, Expected: before}}}
	write.Put(row.journalNamespace(), op.ID, op)
	write.Put(connectionRecords, string(row.Project), row)

	if remoteOwner != "" {
		if err := b.taskIssue(row, op.Task, remoteOwner, "remote lifecycle or project change", nil, &write); err != nil {
			return err
		}
	}
	if op.State == uncertain {
		if err := b.notice(row, op.Task, op.ID, row.Problem, &write); err != nil {
			return err
		}
	}
	return b.commit(row, "operation-fenced", write)
}

func (b *Backend) finishOperation(row connection, op operation, before []byte, result []CommandResult, requestErr error) error {
	for range 8 {
		err := b.persistOperation(row, op, before, result, requestErr)
		if !errors.Is(err, tracking.ErrConflict) {
			return err
		}
	}
	return tracking.ErrConflict
}

func (b *Backend) persistOperation(row connection, op operation, before []byte, result []CommandResult, requestErr error) error {
	op.Entries = append([]journalCommand(nil), op.Entries...)
	now := b.now().UTC()
	var opState = confirmed
	var mapping ResourceID
	byID := make(map[OperationID]CommandResult)
	received := make([]journalReceipt, 0, len(result))
	for _, receipt := range result {
		byID[receipt.UUID] = receipt
		received = append(received, durableReceipt(receipt))
	}
	for i := range op.Entries {
		item := &op.Entries[i]
		if receipt, ok := byID[item.UUID]; ok {
			item.Receipt = durableReceipt(receipt)
		}
		switch item.Receipt.Outcome {
		case Succeeded:
			if item.Kind != "" {
				mapping = item.Receipt.ResourceID
			}
		case Rejected:
			if opState == confirmed {
				opState = failed
			}
		default:
			opState = uncertain
		}
	}
	op.State = opState
	var write tracking.TodoistReplicaChange
	if mapping != "" && op.Section == "" {
		binding, err := b.creationReceipt(row, op, mapping, &write)
		if err != nil {
			return err
		}
		if !binding {
			op.State = uncertain
		}
	}
	if op.Entries[0].Kind == "" {
		if err := b.acceptProjectedReceipt(row, op, byID, &write); err != nil {
			return err
		}
	}
	if op.Section == "" && op.Entries[0].Kind != "" && op.State != uncertain {
		write.Changes = append(write.Changes, store.Change{Namespace: row.unresolvedNamespace(), Key: op.ID, Delete: true})
	}
	attempt := write.Put(row.journalNamespace()+".attempt", fmt.Sprintf("%s.%016x", op.ID, op.Attempts), received)
	write.Conditions = append(write.Conditions, store.Condition{Namespace: row.journalNamespace(), Key: op.ID, Expected: before},
		store.Condition{Namespace: attempt.Namespace, Key: attempt.Key})

	// A newer request or binding may have arrived while the HTTP request was
	// in flight. Historical receipts always commit under their original scope.
	current, currentRaw, err := b.readConnection(row.Project)
	if err != nil {
		return err
	}
	currentOperation := current.sameOrigin(op) && current.Active == op.ID
	if op.Section != "" && op.State == confirmed {
		if currentOperation && current.bindSection(op.Section, mapping) {
			current.Invalid = true
		} else {
			op.State = uncertain
		}
	}
	if currentOperation {
		current.State, current.Retry = op.State, false
		current.NextAt, current.Problem = time.Time{}, ""
		if op.State == confirmed {
			current.Active = ""
			if err := b.retireIssue(row, "notice."+providerKey(op.Generation, ResourceID(op.ID)), &write); err != nil {
				return err
			}
		} else {
			current.Problem, current.NextAt = providerProblem(requestErr, now)
			for _, receipt := range result {
				if receipt.HTTPStatus == 429 || receipt.RetryAfter > 0 || !receipt.RetryAt.IsZero() {
					current.Problem = "rate-limit"
					current.NextAt = maxTime(current.NextAt, maxTime(now.Add(receipt.RetryAfter), receipt.RetryAt))
				}
			}
			if requestErr == nil && current.Problem != "rate-limit" {
				current.Problem = "command-outcome"
			}
			if err := b.notice(row, op.Task, op.ID, current.Problem, &write); err != nil {
				return err
			}
		}
		write.Put(connectionRecords, string(row.Project), current)
		write.Conditions = append(write.Conditions, connectionCheck(row.Project, currentRaw))
	}
	if op.Section != "" && op.State != uncertain {
		write.Changes = append(write.Changes, store.Change{Namespace: row.sectionAttempts(), Key: string(op.Section), Delete: true})
	}
	write.Put(row.journalNamespace(), op.ID, op)
	// A receipt is history even if the accepted flow changed in-flight.
	row.flowCheck = store.Condition{}
	return b.commit(row, "operation-receipts", write)
}

func (b *Backend) acceptProjectedReceipt(row connection, op operation, fresh map[OperationID]CommandResult,
	write *tracking.TodoistReplicaChange) error {
	binding, before, err := b.taskByLocal(row, op.Task)
	if err != nil {
		return err
	}
	if binding.Local == "" {
		return store.ErrCorrupt
	}
	prior := binding.Position
	for _, item := range op.Entries {
		if fresh[item.UUID].Outcome != Succeeded {
			continue
		}
		switch item.Type {
		case "item_move":
			binding.Position.Section = op.Position.Section
		case "item_update":
			binding.Position.Status = op.Position.Status
			binding.Position.ManagedParent = op.Position.ManagedParent
			binding.Position.Gap = op.Position.Gap
			binding.Base = op.Baseline
		}
	}
	if binding.Position != prior {
		binding.Prewrite = &prior
	}
	err = b.bindIdentity(row, "task", string(binding.Local), binding.Remote, binding, before, write)
	return err
}

type OperationStatus struct {
	ID           string             `json:"id"`
	State        string             `json:"state"`
	Generation   string             `json:"generation"`
	Task         tracking.TaskID    `json:"task_id,omitempty"`
	Comment      tracking.CommentID `json:"comment_id,omitempty"`
	Phase        tracking.Phase     `json:"section_phase,omitempty"`
	Revision     uint64             `json:"source_revision"`
	Attempts     uint64             `json:"attempts"`
	FirstAttempt time.Time          `json:"first_attempt,omitzero"`
	Commands     []journalReceipt   `json:"commands"`
	Mapped       ResourceID         `json:"observed_remote_id,omitempty"`
}

type OperationPage struct {
	Operations []OperationStatus `json:"operations"`
	Next       string            `json:"next_cursor,omitempty"`
}

func (b *Backend) Operations(owner project.ID, cursor string) (OperationPage, error) {
	if _, err := b.local.GetProject(owner); err != nil {
		return OperationPage{}, err
	}
	row := connection{Project: owner}
	const limit = 20
	rows, err := b.db.Scan(row.journalNamespace(), cursor, limit+1)
	if err != nil {
		return OperationPage{}, err
	}
	result := OperationPage{Operations: make([]OperationStatus, 0, min(limit, len(rows)))}
	if len(rows) > limit {
		rows = rows[:limit]
		result.Next = rows[limit-1].Key
	}
	for _, item := range rows {
		var op operation
		if json.Unmarshal(item.Value, &op, json.RejectUnknownMembers(true)) != nil || op.ID != item.Key {
			return OperationPage{}, store.ErrCorrupt
		}
		status := OperationStatus{ID: op.ID, State: op.State, Generation: op.Generation, Task: op.Task,
			Comment: op.Comment, Phase: op.Section, Revision: op.Revision, Attempts: op.Attempts, FirstAttempt: op.FirstAttempt, Mapped: op.Mapped}
		for _, command := range op.Entries {
			receipt := command.Receipt
			receipt.UUID, receipt.TempID = command.UUID, command.Temp
			status.Commands = append(status.Commands, receipt)
		}
		result.Operations = append(result.Operations, status)
	}
	return result, nil
}

type writeObservation struct {
	Task     ResourceID
	Content  tracking.TaskDraft
	Position placementState
}

// This closes the local stale-intent window. Todoist still accepts a
// concurrent writer between this observation and the command.
func (b *Backend) verifyWrite(ctx context.Context, c *Client, row connection, op operation, commands []Command) (bool, error) {
	task, _, err := c.currentTask(ctx, op.Before.Task)
	if err != nil {
		return false, err
	}
	if task.ProjectID != row.RemoteProject || task.completed() || task.Deleted {
		return false, nil
	}
	binding, _, err := b.taskByLocal(row, op.Task)
	if err != nil {
		return false, err
	}
	if task.ParentID != "" {
		parent, err := c.GetTask(ctx, task.ParentID)
		if err != nil {
			return false, err
		}
		projector := PhaseSections{project: row.RemoteProject}
		if _, err := projector.placement(task, &parent); err != nil {
			return false, nil
		}
	}
	observed := remotePosition(task)
	position, content := op.Before.Position, op.Before.Content
	if op.Attempts != 0 {
		position, content = binding.Position, binding.Base
	}
	if observed != position || !compareDraft(draftOf(task), content) {
		return false, nil
	}
	for _, cmd := range commands {
		for _, item := range op.Entries {
			if item.UUID != cmd.UUID() || item.Type != "item_move" {
				continue
			}
			items, err := c.ListTasks(ctx, row.RemoteProject)
			if err != nil {
				return false, err
			}
			for _, child := range items {
				if child.ParentID == task.ID {
					return false, nil
				}
			}
		}
	}
	return true, nil
}
