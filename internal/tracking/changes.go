package tracking

import (
	json "encoding/json/v2"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// changeScanLimit bounds the events one change check reads. A longer
// backlog is reported as a change rather than read.
const changeScanLimit = 4096

// ChangeWait asks the daemon to hold a request until a committed event after
// After may concern the project. Without After the daemon replies at once
// with its current watermark.
type ChangeWait struct {
	ProjectID project.ID `json:"project_id"`
	After     *uint64    `json:"after,omitempty"`
}

func (w ChangeWait) Valid() bool { return w.ProjectID.Valid() }

// ChangeMark is the committed event watermark: the latest event ID, ignoring
// derived metric checkpoints, the same source watermark metrics report.
// Changed says an event after the client's watermark may concern its project.
type ChangeMark struct {
	Watermark uint64 `json:"watermark"`
	Changed   bool   `json:"changed"`
}

// Committed returns a channel closed by the next successful store commit.
// Take it before reading so that no commit is missed.
func (l *Local) Committed() <-chan struct{} { return l.db.Committed() }

// EventWatermark reads the current committed event watermark.
func (l *Local) EventWatermark() (uint64, error) {
	var head uint64
	err := l.db.ReadRecords(func(view store.RecordView) error {
		head = view.EventHead(metricCheckpoint)
		return nil
	})
	return head, err
}

// ProjectChanges reads the events after from, up to the watermark, and
// reports whether any may concern owner. An event names its project in
// project_id, or Project for Todoist sync events; an event without either
// concerns every project. It only reads.
func (l *Local) ProjectChanges(owner project.ID, from uint64) (ChangeMark, error) {
	var mark ChangeMark
	err := l.db.ReadRecords(func(view store.RecordView) error {
		head := view.EventHead(metricCheckpoint)
		mark.Watermark = head
		switch {
		case from > head:
			// The log is shorter than the client saw: another store.
			mark.Changed = true
		case head-from > changeScanLimit:
			mark.Changed = true
		default:
			for _, event := range view.Events(from, changeScanLimit) {
				if event.ID > head {
					// Only derived checkpoints follow the watermark.
					break
				}
				if event.Namespace != metricCheckpoint && concerns(event.Data, owner) {
					mark.Changed = true
					break
				}
			}
		}
		return nil
	})
	return mark, err
}

func concerns(data []byte, owner project.ID) bool {
	var subject struct {
		ProjectID *string `json:"project_id"`
		Project   *string `json:"Project"`
	}
	switch {
	case json.Unmarshal(data, &subject) != nil:
		return true
	case subject.ProjectID != nil:
		return *subject.ProjectID == string(owner)
	case subject.Project != nil:
		return *subject.Project == string(owner)
	}
	return true
}
