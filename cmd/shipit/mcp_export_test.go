package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// An export that ends with its deadline says that the read timed out. Only
// a server that is stopping says that it is stopping.
func TestMCPArtifactReadSaysWhenItTimedOut(t *testing.T) {
	s := mcpSession{client: daemon.Client{RuntimeDir: t.TempDir()}, owner: project.ID(strings.Repeat("a", 64)), task: tracking.TaskID(strings.Repeat("1", 32)), actor: "fixture"}
	id := tracking.ArtifactID(strings.Repeat("0", 32))
	expired, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	var failure observedFailure
	got := s.readArtifact(expired, id, 1)
	if !got.IsError || json.Unmarshal([]byte(got.Text), &failure) != nil || failure.Error != "artifact_read_timed_out" ||
		!strings.Contains(failure.Message, "timed out") || strings.Contains(got.Text, "stopping") || !strings.Contains(failure.Next, "once more") {
		t.Fatalf("an export past its deadline = %+v", got)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	got = s.readArtifact(stopped, id, 1)
	if failure = (observedFailure{}); !got.IsError || json.Unmarshal([]byte(got.Text), &failure) != nil || failure.Error != "canceled" ||
		!strings.Contains(failure.Next, "The server is stopping.") {
		t.Fatalf("an export of a server that is stopping = %+v", got)
	}
}
