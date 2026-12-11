package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	commentAdd       = "comment add"
	commentGet       = "comment get"
	commentList      = "comment list"
	artifactCreate   = "artifact create"
	artifactAppend   = "artifact append"
	artifactGet      = "artifact get"
	artifactList     = "artifact list"
	artifactVersions = "artifact versions"
	artifactExport   = "artifact export"

	evidenceScopeHelp = scopeHelp + " --task-id ID"
	provenanceHelp    = " [--source SOURCE] [--author AUTHOR] [--reference REFERENCE]"
	pageHelp          = " [--limit N] [--cursor CURSOR]"
	artifactIDHelp    = " --artifact-id ID"
	exactArtifactHelp = evidenceScopeHelp + artifactIDHelp + " --version N"
)

var evidenceUsage = map[string]string{
	commentAdd:       evidenceScopeHelp + " --body TEXT" + provenanceHelp,
	commentGet:       evidenceScopeHelp + " --comment-id ID",
	commentList:      evidenceScopeHelp + pageHelp,
	artifactCreate:   evidenceScopeHelp + " --title TITLE --input FILE" + provenanceHelp,
	artifactAppend:   evidenceScopeHelp + artifactIDHelp + " --title TITLE --input FILE" + provenanceHelp,
	artifactGet:      exactArtifactHelp,
	artifactList:     evidenceScopeHelp + pageHelp,
	artifactVersions: evidenceScopeHelp + artifactIDHelp + pageHelp,
	artifactExport:   exactArtifactHelp + " (--output FILE | --stdout)",
}

type evidenceOptions struct {
	trackingOptions
	commentID  string
	artifactID string
	version    string
	body       string
	input      string
	output     string
	stdout     bool
	source     string
	provenance tracking.Provenance
}

func evidenceCommand(ctx context.Context, global globalOptions, group string, args []string) (any, error) {
	if len(args) == 0 || len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		actions := "add|get|list"
		if group == "artifact" {
			actions = "create|append|get|list|versions|export"
		}
		return helpText(fmt.Sprintf("Usage: shipit [global options] task %s <%s>\n", group, actions)), nil
	}
	action := group + " " + args[0]
	syntax, found := evidenceUsage[action]
	if !found {
		return nil, argumentError
	}
	var opts evidenceOptions
	f := opts.evidenceFlags(action)
	err := f.Parse(args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
		return helpText(fmt.Sprintf("Usage: shipit [global options] task %s %s\n", action, syntax)), nil
	case err != nil || f.NArg() != 0:
		return nil, argumentError
	}
	version, err := opts.validateEvidence(action, f)
	if err != nil {
		return nil, err
	}
	cfg, settings, err := global.settings()
	if err != nil {
		return nil, err
	}
	owner, err := opts.localProject(ctx, cfg, daemon.Client{RuntimeDir: settings.RuntimeDir})
	if err != nil {
		return nil, err
	}
	return opts.callEvidence(ctx, daemon.Client{RuntimeDir: settings.RuntimeDir}, owner, action, version)
}

func (opts *evidenceOptions) evidenceFlags(action string) flags {
	f := newFlags()
	f.text("project-id", &opts.projectID)
	f.text("repo", &opts.repo)
	f.text("task-id", &opts.taskID)
	switch action {
	case commentAdd, artifactCreate, artifactAppend:
		f.text("source", &opts.source)
		f.text("author", &opts.provenance.Author)
		f.text("reference", &opts.provenance.Reference)
	}
	switch action {
	case commentAdd:
		f.text("body", &opts.body)
	case commentGet:
		f.text("comment-id", &opts.commentID)
	case artifactCreate, artifactAppend:
		f.text("title", &opts.title)
		f.text("input", &opts.input)
	case artifactExport:
		f.text("output", &opts.output)
		f.boolean("stdout", &opts.stdout)
	}
	switch action {
	case artifactAppend, artifactGet, artifactVersions, artifactExport:
		f.text("artifact-id", &opts.artifactID)
	}
	switch action {
	case artifactGet, artifactExport:
		f.text("version", &opts.version)
	case commentList, artifactList, artifactVersions:
		f.text("limit", &opts.limit)
		f.text("cursor", &opts.page.Cursor)
	}
	return f
}

func (opts *evidenceOptions) validateEvidence(action string, f flags) (uint64, error) {
	if !opts.validScopeOptions(f) || opts.taskID == "" ||
		f.Lookup("artifact-id") != nil && opts.artifactID == "" ||
		action == commentGet && opts.commentID == "" ||
		action == commentAdd && !f.seen["body"] ||
		f.Lookup("input") != nil && (!f.seen["title"] || opts.input == "" || opts.input == "-") ||
		action == artifactExport && (f.seen["stdout"] && f.seen["output"] ||
			!opts.stdout && (opts.output == "" || opts.output == "-")) {
		return 0, argumentError
	}
	opts.provenance.Source = tracking.ProvenanceSource(opts.source)
	var version uint64
	if f.Lookup("version") != nil {
		var err error
		version, err = strconv.ParseUint(opts.version, 10, 64)
		if err != nil || version == 0 {
			return 0, argumentError
		}
	}
	return version, opts.readPageLimit(f)
}

func (opts evidenceOptions) callEvidence(ctx context.Context, client daemon.Client, owner project.ID, action string, version uint64) (any, error) {
	task := tracking.TaskID(opts.taskID)
	id := tracking.ArtifactID(opts.artifactID)
	switch action {
	case commentAdd:
		return client.AddComment(ctx, owner, task, tracking.CommentDraft{Body: opts.body, Provenance: opts.provenance})
	case commentGet:
		return client.GetComment(ctx, owner, task, tracking.CommentID(opts.commentID))
	case commentList:
		return client.ListComments(ctx, owner, task, opts.page)
	case artifactCreate, artifactAppend:
		return uploadFile(ctx, opts.input, func(content daemon.ArtifactContent, source io.Reader) (tracking.ArtifactVersion, error) {
			draft := tracking.ArtifactDraft{Title: opts.title, Provenance: opts.provenance}
			if action == artifactCreate {
				return client.CreateArtifact(ctx, owner, task, draft, content, source)
			}
			return client.AppendArtifact(ctx, owner, task, id, draft, content, source)
		})
	case artifactGet:
		return client.GetArtifactVersion(ctx, owner, task, id, version)
	case artifactList:
		return client.ListArtifacts(ctx, owner, task, opts.page)
	case artifactVersions:
		return client.ListArtifactVersions(ctx, owner, task, id, opts.page)
	default: // artifactExport
		transfer := func(destination io.Writer) (tracking.ArtifactVersion, error) {
			return client.ExportArtifact(ctx, owner, task, id, version, destination)
		}
		if opts.stdout {
			return artifactStdout(func(stdout io.Writer) error {
				_, err := transfer(stdout)
				return err
			}), nil
		}
		return exportFile(ctx, opts.output, transfer)
	}
}

// artifactStdout writes only the artifact bytes. The exit status reports
// whether the complete stream passed verification.
type artifactStdout func(io.Writer) error
