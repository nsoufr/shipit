package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"flag"
	"io"
	"os"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/mcp"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const mcpHelp = `Usage: shipit [global options] mcp --scope run|session --project-id ID --task-id ID --actor NAME

Serves Shipit's card tools to one harness session as a Model Context Protocol
server on standard input and output. Shipit registers it on the command line
of a launch whose profile sets shipit_mcp; it is not meant to be typed.

  --scope run       The server of an autopilot run. It needs the run's
                    credential in SHIPIT_FLOW_CREDENTIAL and sends it with
                    every request.
  --scope session   The server of a session a person started. It sends no
                    credential and acts with the user's authority.

The project, the task and the actor are fixed for the life of the server.
See docs/mcp.md for the tools.
`

var mcpCredential = problem{"mcp_credential", "shipit mcp --scope run needs the run's credential in SHIPIT_FLOW_CREDENTIAL, " +
	"which the daemon gives the harness of an autopilot run. The server did not start.", 4}

// mcpInput is where the server reads its requests.
var mcpInput io.Reader = os.Stdin

// mcpSession is the server of one harness session: a client of the
// daemon's socket for one card, with the actor its writes are recorded
// under and the configuration file the shipit commands of that session
// read.
type mcpSession struct {
	client     daemon.Client
	configFile string
	owner      project.ID
	task       tracking.TaskID
	actor      string
}

func mcpCommand(global globalOptions, args []string) (any, error) {
	var scope, owner, task, actor string
	f := newFlags()
	f.text("scope", &scope)
	f.text("project-id", &owner)
	f.text("task-id", &task)
	f.text("actor", &actor)
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return helpText(mcpHelp), nil
	} else if err != nil || f.NArg() != 0 || scope != "run" && scope != "session" ||
		!project.ID(owner).Valid() || !tracking.TaskID(task).Valid() || !tracking.ValidInboxActor(actor) {
		return nil, argumentError
	}
	paths, runtime, err := global.directories()
	if err != nil {
		return nil, err
	}
	// The daemon's client reads the credential from the environment.
	if scope == "session" {
		_ = os.Unsetenv(daemon.FlowLeaseEnv)
	} else if os.Getenv(daemon.FlowLeaseEnv) == "" {
		return nil, mcpCredential
	}
	return mcpSession{daemon.Client{RuntimeDir: runtime}, paths.ConfigFile, project.ID(owner), tracking.TaskID(task), actor}, nil
}

// guard is the backend guard of the shipit commands, asked again before
// each tool's request as each command asks it: the configuration is read
// as it is now.
func (s mcpSession) guard(ctx context.Context) error {
	cfg, err := config.Load(s.configFile)
	if err != nil {
		return err
	}
	return requireTrackedProject(ctx, cfg, s.client, s.owner)
}

// serve answers requests until standard input ends or ctx does.
func (s mcpSession) serve(ctx context.Context, stdout io.Writer) error {
	return mcp.Server{Name: mcp.ServerName, Version: version, Tools: s.tools()}.Serve(ctx, mcpInput, stdout)
}

// mcpFailure is the text of a tool call that failed: the CLI's error code
// and message, and what to do next.
type mcpFailure struct {
	Error    string          `json:"error"`
	Message  string          `json:"message"`
	Next     string          `json:"next"`
	Revision uint64          `json:"revision,omitempty"`
	Phase    tracking.Phase  `json:"phase,omitempty"`
	Status   tracking.Status `json:"status,omitempty"`
	Task     *tracking.Task  `json:"task,omitempty"`
}

const (
	mcpNextDefault   = "Do not repeat the call unchanged. Say in your report what you could not do."
	mcpNextReread    = "The card could not be read again. Call task_get before anything else, and do not repeat this call unless the card shows that it was not applied."
	mcpNextUncertain = "The write may have been applied. The card as it is now is in task: compare it with what you sent, and do not send the call again unless the card shows that it was not applied."
	mcpNextCreated   = "The item may exist. Do not send this call again."
	mcpNextLinked    = "Do not retry, and do not link another pull request. Changing or removing a card's link is the user's action: if it must change, say so in your report, or tell the user with inbox_create."
)

// mcpNext says what a model should do after a refusal with that code.
func mcpNext(code string) string {
	switch code {
	case "conflict":
		return "The card changed. Decide again from its current revision, phase and status, and send the call again only if it still applies."
	case "uncertain_write":
		return mcpNextReread
	case "flow_credential_denied":
		return "This run's credential does not allow the call. Do not retry it. Say in your report what you could not do."
	case "unavailable":
		return "The Shipit daemon is not answering. Try once more later; if it still fails, stop and say so."
	case "canceled":
		return "The server is stopping. Do not retry."
	case "invalid_input":
		return "Correct the arguments and call the tool again. A status must be one the card's phase declares."
	case "not_found":
		return "Check the identifier with the list tools. The record may not belong to this card."
	case "response_too_large":
		return "Ask for a smaller page with limit."
	case "unsupported_backend":
		return "Do not retry. No card tool works until the user has verified the project's Todoist binding. Stop and say so."
	case "configuration_error":
		return "Do not retry. No card tool works until the user has corrected Shipit's config.json. Stop and say so."
	}
	return mcpNextDefault
}

func mcpDescribe(err error) mcpFailure {
	problem := diagnose(err)
	return mcpFailure{Error: problem.Code, Message: problem.Message, Next: mcpNext(problem.Code)}
}

func mcpRefusal(failure mcpFailure) mcp.Result {
	data, _ := json.Marshal(failure)
	return mcp.Result{Text: string(data), IsError: true}
}

// mcpAnswer is the result of a call: the daemon's reply as the CLI writes
// it with --json, or the failure.
func mcpAnswer(value any, err error) mcp.Result {
	if err == nil {
		var data []byte
		if data, err = json.Marshal(value); err == nil {
			return mcp.Result{Text: string(data)}
		}
	}
	return mcpRefusal(mcpDescribe(err))
}

// cardWrite is the result of a report, a move or a link. After a conflict
// it adds where the card is now. After a write whose outcome is unknown it
// returns the card as it is now; it never sends the write again.
func (s mcpSession) cardWrite(ctx context.Context, value any, err error) mcp.Result {
	if err == nil {
		return mcpAnswer(value, nil)
	}
	failure := mcpDescribe(err)
	if failure.Error != "conflict" && failure.Error != "uncertain_write" {
		return mcpRefusal(failure)
	}
	current, readErr := s.client.GetTask(ctx, s.owner, s.task)
	switch {
	case readErr != nil:
		failure.Next = mcpNextReread
	case failure.Error == "conflict":
		failure.Revision, failure.Phase, failure.Status = current.Revision, current.Phase, current.Status
	default:
		failure.Task, failure.Next = &current, mcpNextUncertain
	}
	return mcpRefusal(failure)
}

// created is the result of a create. An item whose creation is uncertain
// cannot be looked up, so the model is told not to send it again.
func created(value any, err error) mcp.Result {
	if errors.Is(err, daemon.ErrUncertainWrite) {
		failure := mcpDescribe(err)
		failure.Next = mcpNextCreated
		return mcpRefusal(failure)
	}
	return mcpAnswer(value, err)
}

// maxToolArtifact is the largest artifact body artifact_read returns.
const maxToolArtifact = 256 << 10

var errToolArtifact = errors.New("artifact body exceeds the tool limit")

// toolArtifact buffers an exported body up to the limit. Nothing leaves it
// before the export verified the whole body.
type toolArtifact struct{ body bytes.Buffer }

func (a *toolArtifact) Write(p []byte) (int, error) {
	if len(p) > maxToolArtifact-a.body.Len() {
		return 0, errToolArtifact
	}
	return a.body.Write(p)
}

var errMCPArguments = errors.New("a whole number is larger than the server can hold")

// cardTool is one card tool. The server has checked the arguments against
// schema before call, so all that the decoding still refuses is a whole
// number too large for its member. The backend guard comes after it and
// before call, which makes the tool's daemon request.
func cardTool[A any](s mcpSession, name, description, schema string, readOnly bool, call func(context.Context, A) mcp.Result) mcp.Tool {
	return mcp.Tool{Name: name, Description: description, InputSchema: jsontext.Value(schema), ReadOnly: readOnly,
		Call: func(ctx context.Context, raw jsontext.Value) (mcp.Result, error) {
			var arguments A
			if jsonv2.Unmarshal(raw, &arguments, jsonv2.RejectUnknownMembers(true)) != nil {
				return mcp.Result{}, errMCPArguments
			}
			if err := s.guard(ctx); err != nil {
				return mcpAnswer(nil, err), nil
			}
			return call(ctx, arguments), nil
		}}
}

type pageArguments struct {
	Cursor string `json:"cursor"`
	Limit  int    `json:"limit"`
}

func (p pageArguments) request() tracking.PageRequest {
	return tracking.PageRequest{Cursor: p.Cursor, Limit: p.Limit}
}

// The schemas state every constraint the server enforces before a daemon
// request, and nothing else: see mcp.Tool. What only the daemon knows, such
// as the phases and statuses of the flow, is not in them.
const (
	schemaNone     = `{"type":"object","properties":{},"additionalProperties":false}`
	schemaRevision = `"revision":{"type":"integer","minimum":1,"description":"The card's current revision, from task_get or the last result."}`
	schemaPaging   = `"cursor":{"type":"string","description":"next_cursor of the previous page."},"limit":{"type":"integer","minimum":1,"maximum":100,"description":"Page size, 50 by default."}`
	schemaPage     = `{"type":"object","properties":{` + schemaPaging + `},"additionalProperties":false}`
)

// tools are the card tools, in the order of mcp.CardTools. None takes a
// project, a task, an actor, a run or a file path: they are fixed.
func (s mcpSession) tools() []mcp.Tool {
	return []mcp.Tool{
		cardTool(s, "task_get", "Read this session's Shipit card: its title, description, phase, status, labels, pull request and revision.",
			schemaNone, true, func(ctx context.Context, _ struct{}) mcp.Result {
				return mcpAnswer(s.client.GetTask(ctx, s.owner, s.task))
			}),
		cardTool(s, "task_report", "Report the outcome or the progress of your work on the card: a status the card's phase declares and a summary. "+
			"Name to_phase when the work should leave the phase, and to_status for a status there other than the reported one.",
			`{"type":"object","properties":{`+schemaRevision+`,"status":{"type":"string","minLength":1,"description":"The status to report, such as running, complete, failed or waiting_for_user."},`+
				`"summary":{"type":"string","minLength":1,"description":"What was done and what is left."},"to_phase":{"type":"string","description":"The phase the card should move to."},`+
				`"to_status":{"type":"string","description":"The card's status in to_phase."}},"required":["revision","status","summary"],"additionalProperties":false}`,
			false, func(ctx context.Context, a struct {
				Revision uint64 `json:"revision"`
				Status   string `json:"status"`
				Summary  string `json:"summary"`
				ToPhase  string `json:"to_phase"`
				ToStatus string `json:"to_status"`
			}) mcp.Result {
				receipt, err := s.client.ReportCard(ctx, s.owner, s.task, a.Revision, tracking.CardUpdate{Phase: tracking.Phase(a.ToPhase),
					Status: tracking.Status(a.Status), DestinationStatus: tracking.Status(a.ToStatus), Actor: s.actor, Summary: a.Summary})
				return s.cardWrite(ctx, receipt, err)
			}),
		cardTool(s, "task_move", "Move the card to a phase and a status that phase declares, without reporting on your work.",
			`{"type":"object","properties":{`+schemaRevision+`,"phase":{"type":"string","minLength":1,"description":"The destination phase."},`+
				`"status":{"type":"string","minLength":1,"description":"The card's status in that phase."},"summary":{"type":"string","description":"Why the card moves."}},`+
				`"required":["revision","phase","status"],"additionalProperties":false}`,
			false, func(ctx context.Context, a struct {
				Revision uint64 `json:"revision"`
				Phase    string `json:"phase"`
				Status   string `json:"status"`
				Summary  string `json:"summary"`
			}) mcp.Result {
				receipt, err := s.client.MoveCard(ctx, s.owner, s.task, a.Revision, tracking.CardUpdate{Phase: tracking.Phase(a.Phase),
					Status: tracking.Status(a.Status), Actor: s.actor, Summary: a.Summary})
				return s.cardWrite(ctx, receipt, err)
			}),
		cardTool(s, "task_link_pr", "Link the pull request you opened for the card, when the card has none. Nothing else of the card changes. "+
			"A card that already links another pull request keeps it: changing a link is the user's action.",
			`{"type":"object","properties":{`+schemaRevision+`,"pr_url":{"type":"string","minLength":1,"description":"The pull request's HTTPS URL."}},`+
				`"required":["revision","pr_url"],"additionalProperties":false}`,
			false, func(ctx context.Context, a struct {
				Revision uint64 `json:"revision"`
				PRURL    string `json:"pr_url"`
			}) mcp.Result {
				return s.linkPR(ctx, a.Revision, a.PRURL)
			}),
		cardTool(s, "task_create", "Create another card in this project, for work that is not this card's.",
			`{"type":"object","properties":{"title":{"type":"string","minLength":1},"original_report":{"type":"string","description":"The report as it was received."},`+
				`"phase":{"type":"string","description":"The phase to create it in; the flow's first phase by default."},`+
				`"priority":{"type":"integer","minimum":1,"maximum":4,"description":"1 is the highest."},"labels":{"type":"array","items":{"type":"string"}},`+
				`"pr_url":{"type":"string","description":"The HTTPS URL of a pull request the card is about."}},"required":["title"],"additionalProperties":false}`,
			false, func(ctx context.Context, a struct {
				Title          string            `json:"title"`
				OriginalReport string            `json:"original_report"`
				Phase          string            `json:"phase"`
				Priority       tracking.Priority `json:"priority"`
				Labels         []string          `json:"labels"`
				PRURL          string            `json:"pr_url"`
			}) mcp.Result {
				return created(s.client.CreateTask(ctx, s.owner, tracking.NewTask{Phase: tracking.Phase(a.Phase), PRURL: a.PRURL, Title: a.Title,
					OriginalReport: a.OriginalReport, Priority: a.Priority, Labels: a.Labels}))
			}),
		cardTool(s, "inbox_create", "Put an entry about the card in the user's Shipit inbox, for a decision, a finding or a notice that needs a person.",
			`{"type":"object","properties":{"kind":{"type":"string","enum":["decision","shaping_handoff","findings","interrupted_run","integration_failure","missed_tad","defect","notification"]},`+
				`"message":{"type":"string","minLength":1},"action_hint":{"type":"string","description":"What the person can do about it."},`+
				`"artifacts":{"type":"array","maxItems":16,"description":"Versions of the card's artifacts to show with the entry.","items":{"type":"object","properties":{"id":{"type":"string","minLength":1},`+
				`"version":{"type":"integer","minimum":1}},"required":["id","version"],"additionalProperties":false}}},"required":["kind","message"],"additionalProperties":false}`,
			false, func(ctx context.Context, a struct {
				Kind       string                      `json:"kind"`
				Message    string                      `json:"message"`
				ActionHint string                      `json:"action_hint"`
				Artifacts  []tracking.InboxArtifactRef `json:"artifacts"`
			}) mcp.Result {
				return created(s.client.CreateInboxEntry(ctx, s.owner, tracking.InboxDraft{Kind: tracking.InboxKind(a.Kind), Message: a.Message,
					Provenance: tracking.Provenance{Source: tracking.SourceHarness, Author: s.actor}, TaskID: s.task,
					ActionHint: a.ActionHint, Artifacts: a.Artifacts}))
			}),
		cardTool(s, "artifact_list", "List the card's artifacts, each at its latest version.", schemaPage, true,
			func(ctx context.Context, a pageArguments) mcp.Result {
				return mcpAnswer(s.client.ListArtifacts(ctx, s.owner, s.task, a.request()))
			}),
		cardTool(s, "artifact_versions", "List the versions of one of the card's artifacts.",
			`{"type":"object","properties":{"artifact_id":{"type":"string","minLength":1},`+schemaPaging+`},"required":["artifact_id"],"additionalProperties":false}`,
			true, func(ctx context.Context, a struct {
				ArtifactID string `json:"artifact_id"`
				pageArguments
			}) mcp.Result {
				return mcpAnswer(s.client.ListArtifactVersions(ctx, s.owner, s.task, tracking.ArtifactID(a.ArtifactID), a.request()))
			}),
		cardTool(s, "artifact_read", "Read one version of one of the card's artifacts: its metadata and its body as text. A body over 256 KiB or one that is not UTF-8 text is refused.",
			`{"type":"object","properties":{"artifact_id":{"type":"string","minLength":1},"version":{"type":"integer","minimum":1}},"required":["artifact_id","version"],"additionalProperties":false}`,
			true, func(ctx context.Context, a struct {
				ArtifactID string `json:"artifact_id"`
				Version    uint64 `json:"version"`
			}) mcp.Result {
				return s.readArtifact(ctx, tracking.ArtifactID(a.ArtifactID), a.Version)
			}),
		cardTool(s, "decision_list", "List the decisions people recorded on the card.", schemaPage, true,
			func(ctx context.Context, a pageArguments) mcp.Result {
				return mcpAnswer(s.client.ListTaskDecisions(ctx, s.owner, s.task, a.request()))
			}),
		cardTool(s, "comment_list", "List the card's comments.", schemaPage, true,
			func(ctx context.Context, a pageArguments) mcp.Result {
				return mcpAnswer(s.client.ListComments(ctx, s.owner, s.task, a.request()))
			}),
	}
}

// linkPR reads the card again and sends its title, description, priority
// and labels back unchanged with the link, so the link is all that changes.
// It links a card that has no pull request, or the one it has again, and
// never another: that is the rule the daemon keeps for a run's credential,
// kept here for both scopes, because without a credential the daemon would
// accept a full edit and with one it gives no reason.
func (s mcpSession) linkPR(ctx context.Context, revision uint64, url string) mcp.Result {
	current, err := s.client.GetTask(ctx, s.owner, s.task)
	if err != nil {
		return mcpAnswer(nil, err)
	}
	if current.Revision != revision {
		failure := mcpDescribe(tracking.ErrConflict)
		failure.Revision, failure.Phase, failure.Status = current.Revision, current.Phase, current.Status
		return mcpRefusal(failure)
	}
	if current.PRURL != "" && current.PRURL != url {
		return mcpRefusal(mcpFailure{Error: "pull_request_already_linked",
			Message: "The card already links another pull request, " + current.PRURL + ". This tool adds a link to a card that has none and never replaces one.",
			Next:    mcpNextLinked})
	}
	linked, err := s.client.UpdateTask(ctx, s.owner, s.task, revision, tracking.TaskDraft{PRURL: &url, Title: current.Title,
		Description: current.Description, Priority: current.Priority, Labels: current.Labels})
	return s.cardWrite(ctx, linked, err)
}

func (s mcpSession) readArtifact(ctx context.Context, id tracking.ArtifactID, version uint64) mcp.Result {
	var content toolArtifact
	artifact, err := s.client.ExportArtifact(ctx, s.owner, s.task, id, version, &content)
	switch {
	case errors.Is(err, errToolArtifact):
		return mcpRefusal(mcpFailure{Error: "artifact_too_large_to_read", Message: "The artifact's body is larger than 256 KiB, the most this tool returns.",
			Next: "Do not retry. Read its metadata with artifact_versions, or ask the user for the part you need."})
	case errors.Is(err, context.DeadlineExceeded):
		// The export's own time limit: a server that is stopping is
		// canceled instead.
		return mcpRefusal(mcpFailure{Error: "artifact_read_timed_out", Message: "Reading the artifact timed out before its whole body arrived, so this tool returns none of it.",
			Next: "Try once more. If it times out again, stop and say so in your report."})
	case err != nil:
		return mcpAnswer(nil, err)
	case !utf8.Valid(content.body.Bytes()):
		return mcpRefusal(mcpFailure{Error: "artifact_not_text", Message: "The artifact's body is not valid UTF-8 text, so this tool does not return it.",
			Next: "Do not retry. Read its metadata with artifact_versions."})
	}
	return mcpAnswer(struct {
		Artifact tracking.ArtifactVersion `json:"artifact"`
		Body     string                   `json:"body"`
	}{artifact, content.body.String()}, nil)
}
