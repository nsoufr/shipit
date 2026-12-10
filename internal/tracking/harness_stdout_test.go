package tracking

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

// Usage accounting lists recorded stdout by finish time, across pages of
// attempt records, and reads nothing else.
func TestHarnessStdoutsListsFinishedRunsInTheWindow(t *testing.T) {
	db := openFixture(t, filepath.Join(t.TempDir(), "shipit.db"))
	local := NewLocal(db, func() time.Time { return fixtureTime })
	owner := projectID(1)
	write := func(n int, finished time.Time, stdout bool) {
		t.Helper()
		row := HarnessExecution{ProjectID: owner, RunID: RunID(fmt.Sprintf("run_%032x", n)), TaskID: taskID(n), Adapter: "codex",
			FinishedAt: finished}
		if !finished.IsZero() {
			row.Completion = &HarnessCompletion{Outcome: HarnessSucceeded}
			if stdout {
				row.Completion.Stdout.Artifact = &ArtifactVersion{ID: ArtifactID(fmt.Sprintf("art_%032x", n)), Version: 1}
			}
		}
		raw, err := json.Marshal(row)
		require(t, err)
		damageDeliveryFixture(t, db, harnessNamespace(owner), string(row.RunID), raw)
	}
	from, to := fixtureTime.Add(-time.Hour), fixtureTime
	for n := range 70 {
		write(n, from.Add(time.Duration(n)*time.Second), n%2 == 0)
	}
	write(100, time.Time{}, false)
	write(101, from.Add(-time.Second), true)
	write(102, to, true)

	found, truncated, err := local.HarnessStdouts(t.Context(), owner, from, to)
	require(t, err)
	if truncated || len(found) != 35 || found[0].RunID != RunID(fmt.Sprintf("run_%032x", 68)) ||
		found[34].FinishedAt != from || found[0].Artifact.Version != 1 || found[0].Adapter != "codex" || found[0].TaskID != taskID(68) {
		t.Fatalf("listed %d, truncated %v: %+v", len(found), truncated, found[0])
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	found, truncated, err = local.HarnessStdouts(ctx, owner, from, to)
	if err != nil || !truncated || len(found) != 0 {
		t.Fatalf("canceled listing %d %v %v", len(found), truncated, err)
	}
	_, _, err = local.HarnessStdouts(t.Context(), owner, to, from)
	assertError(t, err, ErrInvalid)
	damageDeliveryFixture(t, db, harnessNamespace(owner), fmt.Sprintf("run_%032x", 0), []byte(`{"unknown":1}`))
	_, _, err = local.HarnessStdouts(t.Context(), owner, from, to)
	assertError(t, err, store.ErrCorrupt)
}
