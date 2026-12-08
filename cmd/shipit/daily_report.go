package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

const dailyUsage = "Usage: shipit [global options] report daily "
const dailyScheduleUsage = dailyUsage + "schedule <show|set|enable|disable> " + scopeHelp + "\n"

func reportCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		return helpText(dailyUsage + scopeHelp + " [--date YYYY-MM-DD] [--timezone IANA]\n" + dailyScheduleUsage +
			dailyUsage + "published " + scopeHelp + " --inbox-id ID\n"), nil
	}
	if args[0] != "daily" {
		return nil, argumentError
	}

	var scope trackingOptions
	var query tracking.DailyReportQuery
	var change tracking.DailyScheduleChange
	var id string
	action := "query"
	syntax := dailyUsage + scopeHelp + " [--date YYYY-MM-DD] [--timezone IANA]\n"
	f := newFlags()
	args = args[1:]
	if len(args) != 0 {
		switch args[0] {
		case "schedule":
			args = args[1:]
			if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
				return helpText(dailyScheduleUsage), nil
			}
			action, args = args[0], args[1:]
			syntax = dailyUsage + "schedule " + action + " " + scopeHelp + "\n"
			switch action {
			case tracking.DailyScheduleSet:
				f.text("at", &change.LocalTime)
				f.text("timezone", &change.Timezone)
				syntax = dailyUsage + "schedule set " + scopeHelp + " --at HH:MM --timezone IANA\n"
			case "show", tracking.DailyScheduleEnable, tracking.DailyScheduleDisable:
			default:
				return nil, argumentError
			}
		case "published":
			action, args = args[0], args[1:]
			syntax = dailyUsage + "published " + scopeHelp + " --inbox-id ID\n"
			f.text("inbox-id", &id)
		}
	}

	if action == "query" {
		f.text("date", &query.Date)
		f.text("timezone", &query.Timezone)
	}
	f.text("project-id", &scope.projectID)
	f.text("repo", &scope.repo)
	err := f.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(syntax), nil
	case err != nil || f.NArg() != 0 || !scope.validScopeOptions(f):
		return nil, argumentError
	case f.emptyValue("date", query.Date), f.emptyValue("timezone", query.Timezone+change.Timezone):
		return nil, argumentError
	case action == "published" && id == "", action == tracking.DailyScheduleSet && (change.LocalTime == "" || change.Timezone == ""):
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
	switch action {
	case "query":
		query.ProjectID = owner
		return client.QueryDailyReport(ctx, query)
	case "published":
		return client.GetPublishedDailyReport(ctx, owner, tracking.InboxID(id))
	case "show":
		return client.GetDailySchedule(ctx, owner)
	default:
		change.ProjectID, change.Action = owner, action
		return client.ChangeDailySchedule(ctx, change)
	}
}

func formatDailySchedule(s tracking.DailySchedule) string {
	if s.Version == 0 {
		return "Daily reports are disabled. Set a local time and timezone to configure delivery.\n"
	}
	state := "disabled"
	if s.Enabled {
		state = "enabled"
	}
	result := fmt.Sprintf("Daily reports %s at %s (%s), schedule version %d effective %s.\n",
		state, s.LocalTime, s.Timezone, s.Version, s.EffectiveAt.Format(time.RFC3339Nano))
	if s.LastPublishedDate != "" {
		result += fmt.Sprintf("Last published reporting date %s.\n", s.LastPublishedDate)
	}
	return result
}
