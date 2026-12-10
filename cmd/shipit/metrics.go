package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

const metricsHelp = "Usage: shipit [global options] metrics " + scopeHelp + " --from RFC3339 --to RFC3339\n"

func metricsCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	var scope trackingOptions
	var from, to string
	f := newFlags()
	f.text("project-id", &scope.projectID)
	f.text("repo", &scope.repo)
	f.text("from", &from)
	f.text("to", &to)
	err := f.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return helpText(metricsHelp), nil
	}
	if err != nil || f.NArg() != 0 || !scope.validScopeOptions(f) {
		return nil, argumentError
	}
	start, err := time.Parse(time.RFC3339Nano, from)
	if err != nil {
		return nil, argumentError
	}
	end, err := time.Parse(time.RFC3339Nano, to)
	if err != nil {
		return nil, argumentError
	}
	_, runtime, err := global.directories()
	if err != nil {
		return nil, err
	}
	owner, err := scope.project(ctx)
	if err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: runtime}
	report, err := client.QueryMetrics(ctx, tracking.MetricsQuery{ProjectID: owner, From: start, To: end})
	if err != nil {
		return nil, err
	}
	tokens, err := newUsageReader(client, os.Getenv).report(ctx, owner, start, end, time.Now())
	if err != nil {
		return nil, err
	}
	return metricsResult{MetricsReport: report, Tokens: tokens.Tokens, Quota: tokens.Quota}, nil
}
