package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
)

const todoistAuthHelp = `Usage: shipit [global options] todoist <login [--no-browser]|status|disconnect|use-personal-token>

Login opens Todoist consent in the browser. Check status for the granted permissions.
For SSH, use --no-browser and forward the loopback callback port shown by Shipit.
Disconnect clears Shipit's local authorization. To revoke access at Todoist, use Todoist's integration settings.
`

type todoistLogin struct {
	client    daemon.Client
	platform  string
	noBrowser bool
}

func todoistAuthCommand(ctx context.Context, opts globalOptions, platform string, args []string) (any, error) {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		return helpText(todoistAuthHelp), nil
	}
	action := args[0]
	var noBrowser bool
	f := newFlags()
	if action == "login" {
		f.boolean("no-browser", &noBrowser)
	}
	if err := f.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		return helpText(todoistAuthHelp), nil
	} else if err != nil || f.NArg() != 0 {
		return nil, argumentError
	}
	_, runtime, err := opts.directories()
	if err != nil {
		return nil, err
	}
	client := daemon.Client{RuntimeDir: runtime}
	switch action {
	case "login":
		return todoistLogin{client, platform, noBrowser}, nil
	case "status":
		return client.TodoistAuthStatus(ctx)
	case "disconnect":
		return authCommandResult(client.DisconnectTodoist(ctx))
	case "use-personal-token":
		return authCommandResult(client.UsePersonalTodoistToken(ctx))
	default:
		return nil, argumentError
	}
}

var todoistAuthGuidance = map[string]string{
	"storage_error":              "Shipit could not safely read or save the Todoist credential. Check ownership and permissions in the Shipit data directory.",
	"unavailable":                "Todoist authorization is unavailable under the daemon's current configuration.",
	"callback_unavailable":       "The local Todoist callback port is in use or unavailable. Free port 48732 and retry.",
	"login_in_progress":          "A Todoist login is already waiting. Complete it or cancel it from the original terminal.",
	"login_inactive":             "The Todoist login was canceled or expired. Run shipit todoist login to start again.",
	"registration_failed":        "Todoist did not register the Shipit OAuth client. Check provider availability and loopback callback support, then retry.",
	"exchange_failed":            "Todoist could not complete the authorization exchange. Run shipit todoist login to start again.",
	"account_unverified":         "Shipit could not verify the connected Todoist account. Check provider availability and connection status.",
	"account_mismatch":           "This credential belongs to a different Todoist account. Sign in with the existing account or explicitly disconnect first.",
	"denied":                     "Todoist authorization was denied. Run shipit todoist login when ready to grant access.",
	"disconnect_first":           "Disconnect the current OAuth authorization before selecting personal-token compatibility mode.",
	"personal_token_unavailable": "Shipit could not read the personal token. Check the owned mode-0600 todoist.token file in the config directory.",
	"reconnect_required":         "Run shipit todoist login to reconnect.",
}

func authCommandResult(status daemon.TodoistAuthStatus, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	if message, known := todoistAuthGuidance[status.State]; known {
		return nil, problem{"todoist_" + status.State, message, 4}
	}
	return status, nil
}

func (s todoistLogin) run(ctx context.Context, progress io.Writer) (any, error) {
	begin, err := s.client.BeginTodoistLogin(ctx)
	if err != nil || begin.State != "waiting" {
		return authCommandResult(begin, err)
	}
	abandon := true
	defer func() {
		if abandon {
			cancelTodoistLogin(s.client, begin.Flow)
		}
	}()
	if !validTodoistBrowserURL(begin.Authorize) {
		return nil, daemon.ErrProtocol
	}
	host, port, err := net.SplitHostPort(begin.Callback)
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || host != "localhost" || portErr != nil || portNumber == 0 {
		return nil, daemon.ErrProtocol
	}
	if err := writeOutput(ctx, 0, func() error {
		_, err := fmt.Fprintf(progress, "Open this Todoist authorization URL if your browser does not open it.\n%s\nFor SSH, forward localhost port %s to remote 127.0.0.1 port %s.\n", begin.Authorize, port, port)
		return err
	}); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.Join(outputError, err)
	}
	if !s.noBrowser {
		openTodoistBrowser(ctx, s.platform, begin.Authorize, (*exec.Cmd).Run)
	}
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			state, err := s.client.TodoistLoginResult(ctx, begin.Flow)
			if err != nil {
				return nil, err
			}
			if state.State != "waiting" {
				abandon = false
				return authCommandResult(state, nil)
			}
		}
	}
}

func cancelTodoistLogin(client daemon.Client, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _ = client.CancelTodoistLogin(ctx, id)
}

func validTodoistBrowserURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Fragment != "" || u.EscapedPath() != "/oauth/authorize" || u.RawQuery == "" {
		return false
	}
	return u.Scheme == "https" && u.Host == "app.todoist.com" ||
		u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()
}

func openTodoistBrowser(ctx context.Context, platform, authorization string, run func(*exec.Cmd) error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var browser *exec.Cmd
	switch platform {
	case "darwin":
		browser = exec.CommandContext(ctx, "/usr/bin/open")
	case "linux":
		if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
			browser = exec.CommandContext(ctx, "/usr/bin/xdg-open")
		}
	}
	if browser != nil {
		browser.Args = append(browser.Args, authorization)
		_ = run(browser)
	}
}

func formatTodoistAuth(result daemon.TodoistAuthStatus) string {
	out := fmt.Sprintf("Todoist authorization %s\n", result.State)
	if result.Account != "" {
		out += fmt.Sprintf("Account %q via %s\n", string(result.Account), result.Mode)
	}
	if result.State == "connected" {
		if result.Writable {
			out += "Write access available. Use shipit project todoist bind to verify a project mapping.\n"
		} else {
			out += "Read-only grant. Run shipit todoist login and grant Full access for synchronization.\n"
		}
	}
	if message := todoistAuthGuidance[result.State]; message != "" {
		out += message + "\n"
	}
	return out
}
