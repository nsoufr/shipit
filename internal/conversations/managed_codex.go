package conversations

import (
	"context"
	"path"
	"strings"
	"time"
)

// ManagedSession identifies a completed launch by its original prompt, workspace
// and time window. Codex uses a local calendar date in its rollout paths.
func (c *Codex) ManagedSession(ctx context.Context, dir, prompt string, since, until time.Time) string {
	root, err := c.store.open()
	if err != nil {
		return ""
	}
	defer root.Close()

	var match string
	remaining := maxFiles
	for offset := -1; offset <= 1; offset++ {
		day := path.Join("sessions", since.UTC().AddDate(0, 0, offset).Format("2006/01/02"))
		files, _ := entries(root, day)
		for _, entry := range files {
			name := entry.Name()
			if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			info, err := entry.Info()
			if err != nil || info.ModTime().Before(since) {
				continue
			}
			if remaining == 0 || ctx.Err() != nil {
				return ""
			}
			remaining--
			h := readHead(root, path.Join(day, name), parseCodex)
			if h.id == "" || h.dir != dir || h.first != prompt || h.started.Before(since.Truncate(time.Second)) ||
				h.started.After(until) || !strings.HasSuffix(name, "-"+h.id+".jsonl") {
				continue
			}
			if match != "" {
				return ""
			}
			match = h.id
		}
	}
	return match
}
