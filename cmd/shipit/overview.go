package main

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/term"
)

var overviewTerminal = problem{"overview_terminal", "Open overview in a foreground terminal with terminal input and output.", 4}

type overviewSession struct {
	owner        project.ID
	watchCurrent bool
	client       daemon.Client
}

// overviewCommand opens the overview for bare shipit. Its scope is automatic:
// the registered project for the current Git worktree, else the project picker.
func overviewCommand(ctx context.Context, opts globalOptions) (any, error) {
	if opts.json {
		return nil, argumentError
	}
	_, runtime, err := opts.directories()
	if err != nil {
		return nil, err
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// Without a registered worktree the overview opens the project picker. A
	// canceled context ends the session as soon as it starts.
	owner, _ := trackingOptions{}.project(resolveCtx)
	return overviewSession{owner: owner, watchCurrent: true, client: daemon.Client{RuntimeDir: runtime}}, nil
}

func (session overviewSession) run(ctx context.Context, stdout io.Writer) error {
	output, tty := stdout.(*os.File)
	if !tty || !term.IsTerminal(int(output.Fd())) {
		return overviewTerminal
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	model := overview.New(ctx, session.client, session.owner, session.watchCurrent)
	for {
		size, err := foregroundSize(int(os.Stdin.Fd()))
		if err != nil {
			return overviewTerminal
		}
		program := tea.NewProgram(model, tea.WithContext(ctx), tea.WithInput(os.Stdin), tea.WithOutput(output),
			tea.WithWindowSize(int(size.Col), int(size.Row)), tea.WithoutSignalHandler())
		_, err = program.Run()
		request := model.Handoff()
		if err != nil || ctx.Err() != nil || request.RunID == "" {
			return errors.Join(ctx.Err(), err)
		}
		review := tracking.NativeOpenReview{TaskRevision: request.Revision, LastAttempt: request.Last}
		_, err = runNativeTerminal(ctx, session.client, request.ProjectID, request.TaskID, request.RunID, &review)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var known problem
		_ = errors.As(err, &known)
		model.ReturnFromNative(err, known.Message)
	}
}
