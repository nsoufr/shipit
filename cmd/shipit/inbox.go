package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const inboxEntryHelp = scopeHelp + " --entry-id ID"
const inboxMutationHelp = inboxEntryHelp + " --revision N --actor LABEL"

var inboxUsage = map[string]string{
	"create":  scopeHelp + " --kind KIND --message TEXT [--task-id ID] [--action-hint TEXT]" + provenanceHelp + " [--artifact ID:VERSION ...]",
	"get":     inboxEntryHelp,
	"list":    scopeHelp + " [--unread] [--unresolved]" + pageHelp,
	"read":    inboxMutationHelp,
	"resolve": inboxMutationHelp + " --disposition acknowledged|dismissed [--note TEXT]",
}

type inboxOptions struct {
	trackingOptions
	entry       string
	kind        string
	source      string
	draft       tracking.InboxDraft
	filter      tracking.InboxFilter
	disposition string
	resolution  tracking.InboxResolutionInput
}

func inboxCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		return helpText("Usage: shipit [global options] inbox <create|get|list|read|resolve>\n"), nil
	}
	action := args[0]
	syntax, found := inboxUsage[action]
	if !found {
		return nil, argumentError
	}
	var opts inboxOptions
	f := opts.flags(action)
	err := f.Parse(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(fmt.Sprintf("Usage: shipit [global options] inbox %s %s\n", action, syntax)), nil
	case err != nil || f.NArg() != 0:
		return nil, argumentError
	}
	revision, err := opts.validate(action, f)
	if err != nil {
		return nil, err
	}
	_, settings, err := global.settings()
	if err != nil {
		return nil, err
	}
	owner, err := opts.project(ctx)
	if err != nil {
		return nil, err
	}
	return opts.call(ctx, daemon.Client{RuntimeDir: settings.RuntimeDir}, action, owner, revision)
}

func (opts *inboxOptions) flags(action string) flags {
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	switch action {
	case "create":
		f.text("kind", &opts.kind)
		f.text("message", &opts.draft.Message)
		f.text("task-id", &opts.taskID)
		f.text("action-hint", &opts.draft.ActionHint)
		f.text("source", &opts.source)
		f.text("author", &opts.draft.Provenance.Author)
		f.text("reference", &opts.draft.Provenance.Reference)
		f.Func("artifact", "", opts.addArtifact)
	case "list":
		f.boolean("unread", &opts.filter.Unread)
		f.boolean("unresolved", &opts.filter.Unresolved)
		f.text("limit", &opts.limit)
		f.text("cursor", &opts.page.Cursor)
	default: // get, read and resolve
		f.text("entry-id", &opts.entry)
	}
	if action == "read" || action == "resolve" {
		f.text("revision", &opts.revision)
		f.text("actor", &opts.resolution.Actor)
	}
	if action == "resolve" {
		f.text("disposition", &opts.disposition)
		f.text("note", &opts.resolution.Note)
	}
	return f
}

func (opts *inboxOptions) addArtifact(value string) error {
	id, versionText, _ := strings.Cut(value, ":")
	version, err := strconv.ParseUint(versionText, 10, 64)
	if err != nil || version == 0 || len(opts.draft.Artifacts) == tracking.MaxInboxArtifactRefs {
		return argumentError
	}
	opts.draft.Artifacts = append(opts.draft.Artifacts, tracking.InboxArtifactRef{ID: tracking.ArtifactID(id), Version: version})
	return nil
}

func (opts *inboxOptions) validate(action string, f flags) (uint64, error) {
	if !opts.validScopeOptions(f) || (f.Lookup("entry-id") != nil && opts.entry == "") {
		return 0, argumentError
	}
	switch action {
	case "create":
		if !f.seen["kind"] || !f.seen["message"] || f.emptyValue("task-id", opts.taskID) {
			return 0, argumentError
		}
		opts.draft.Kind = tracking.InboxKind(opts.kind)
		opts.draft.TaskID = tracking.TaskID(opts.taskID)
		opts.draft.Provenance.Source = tracking.ProvenanceSource(opts.source)
	case "list":
		return 0, opts.readPageLimit(f)
	case "read", "resolve":
		revision, err := strconv.ParseUint(opts.revision, 10, 64)
		if err != nil || revision == 0 || !f.seen["actor"] || (action == "resolve" && !f.seen["disposition"]) {
			return 0, argumentError
		}
		opts.resolution.Disposition = tracking.InboxDisposition(opts.disposition)
		return revision, nil
	}
	return 0, nil
}

func (opts inboxOptions) call(ctx context.Context, client daemon.Client, action string, owner project.ID, revision uint64) (any, error) {
	id := tracking.InboxID(opts.entry)
	switch action {
	case "create":
		return client.CreateInboxEntry(ctx, owner, opts.draft)
	case "get":
		return client.GetInboxEntry(ctx, owner, id)
	case "list":
		return client.ListInboxEntries(ctx, owner, opts.filter, opts.page)
	case "read":
		return client.AcknowledgeInboxEntry(ctx, owner, id, revision, opts.resolution.Actor)
	default: // resolve
		return client.ResolveInboxEntry(ctx, owner, id, revision, opts.resolution)
	}
}
