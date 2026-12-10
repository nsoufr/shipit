package tracking

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// maxHarnessStdoutScan bounds the attempt records one listing decodes.
const maxHarnessStdoutScan = 20000

// HarnessStdout is a managed run's recorded stdout artifact.
type HarnessStdout struct {
	TaskID     TaskID
	RunID      RunID
	Adapter    string
	FinishedAt time.Time
	Artifact   ArtifactVersion
}

// HarnessStdouts lists the recorded stdout of the project's managed runs
// that finished in [from, to), newest first. It reports whether a bound or
// the context stopped the listing early. It reads only.
func (l *Local) HarnessStdouts(ctx context.Context, owner project.ID, from, to time.Time) ([]HarnessStdout, bool, error) {
	if !owner.Valid() || !from.Before(to) {
		return nil, false, ErrInvalid
	}
	var found []HarnessStdout
	truncated := false
	err := l.db.ReadRecords(func(view store.RecordView) error {
		const pageSize = 64
		scanned, after := 0, ""
		for {
			// A valid owner always names a valid namespace.
			rows, _ := view.Scan(harnessNamespace(owner), after, pageSize)
			for _, record := range rows {
				if scanned == maxHarnessStdoutScan || ctx.Err() != nil {
					truncated = true
					return nil
				}
				scanned++
				row, err := decodeHarnessRow(harnessNamespace(owner), record.Key, record.Value)
				if err != nil {
					return err
				}
				if c := row.Completion; c != nil && c.Stdout.Artifact != nil && !row.FinishedAt.Before(from) && row.FinishedAt.Before(to) {
					found = append(found, HarnessStdout{TaskID: row.TaskID, RunID: row.RunID, Adapter: row.Adapter,
						FinishedAt: row.FinishedAt, Artifact: *c.Stdout.Artifact})
				}
			}
			if len(rows) < pageSize {
				return nil
			}
			after = rows[len(rows)-1].Key
		}
	})
	slices.SortFunc(found, func(a, b HarnessStdout) int {
		return cmp.Or(b.FinishedAt.Compare(a.FinishedAt), cmp.Compare(a.RunID, b.RunID))
	})
	return found, truncated, err
}
