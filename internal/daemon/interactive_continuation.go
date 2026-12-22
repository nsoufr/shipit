package daemon

import (
	"context"
	"os"
	"time"

	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/tracking"
)

func interactiveContinuation(ctx context.Context, run tracking.Run, dir, prompt string) harness.Continuation {
	root := conversations.StoreRoot(os.Getenv, "SHIPIT_CODEX_HOME", "CODEX_HOME", ".codex")
	id := conversations.NewCodex(root).ManagedSession(ctx, dir, prompt, run.LaunchIntentAt, time.Now().UTC())
	return harness.Continuation{SessionID: id}
}
