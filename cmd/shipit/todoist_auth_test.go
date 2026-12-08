package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTodoistOAuthCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	var mu sync.Mutex
	var redirect, challenge string
	var registrations, exchanges, renewals int
	const clientID = "tdd_shipit_fixture"
	const account = "oauth-fixture-account"
	const access = "synthetic-oauth-access"
	const refresh = "synthetic-oauth-refresh"
	const rotatedAccess = "synthetic-rotated-access"
	const rotatedRefresh = "synthetic-rotated-refresh"
	const code = "synthetic-oauth-code"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth/register":
			var payload struct {
				Name      string   `json:"client_name"`
				Method    string   `json:"token_endpoint_auth_method"`
				Redirects []string `json:"redirect_uris"`
				Grants    []string `json:"grant_types"`
			}
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&payload) != nil ||
				payload.Name != "Shipit" || payload.Method != "none" || len(payload.Redirects) != 1 ||
				strings.Join(payload.Grants, ",") != "authorization_code,refresh_token" {
				t.Error("invalid public-client registration")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			registrations++
			redirect = payload.Redirects[0]
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"client_id": clientID, "redirect_uris": payload.Redirects, "token_endpoint_auth_method": "none"})
		case "/oauth/access_token":
			if r.Method != http.MethodPost || r.ParseForm() != nil {
				t.Error("invalid token request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.Form.Get("grant_type") == "refresh_token" {
				if r.Form.Get("refresh_token") != refresh || r.Form.Get("client_id") != clientID || r.Form.Has("client_secret") {
					t.Error("invalid refresh request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				renewals++
				_ = json.NewEncoder(w).Encode(map[string]any{"token_type": "Bearer", "access_token": rotatedAccess, "refresh_token": rotatedRefresh, "expires_in": 3600, "scope": "data:read"})
				return
			}
			digest := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != code ||
				r.Form.Get("client_id") != clientID || r.Form.Get("redirect_uri") != redirect ||
				r.Form.Has("client_secret") || challenge != base64.RawURLEncoding.EncodeToString(digest[:]) {
				t.Error("invalid PKCE exchange")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			exchanges++
			_ = json.NewEncoder(w).Encode(map[string]any{"token_type": "Bearer", "access_token": access, "refresh_token": refresh, "expires_in": 1, "scope": "data:read"})
		case "/api/v1/sync":
			if token := r.Header.Get("Authorization"); token != "Bearer "+access && token != "Bearer "+rotatedAccess || r.ParseForm() != nil || r.Form.Get("resource_types") != `["user"]` || r.Form.Has("commands") {
				t.Error("expected a credential-bound account proof, without remote mutations")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]string{"id": account}})
		default:
			t.Errorf("unexpected synthetic provider route %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provider.Close()
	start := func() func(syscall.Signal) {
		cmd := f.command(t, "daemon")
		cmd.Env = append(cmd.Env, "SHIPIT_TODOIST_OAUTH_FIXTURE="+provider.URL)
		stop := startCLIDaemon(t, cmd, f.run)
		return func(sig syscall.Signal) {
			result := stop(sig)
			for _, secret := range []string{access, refresh, rotatedAccess, rotatedRefresh, code} {
				if strings.Contains(result.out+result.errOut, secret) {
					t.Fatal("daemon exposed credential material")
				}
			}
		}
	}
	stop := start()
	owner := successJSON[tracking.Project](t, f, "project", "create", "--repo", repo, "--name", "OAuth stays unbound").ID
	type connection struct {
		State    string   `json:"state"`
		Account  string   `json:"account"`
		Writable bool     `json:"writable"`
		Scopes   []string `json:"scopes"`
	}
	status := func() connection {
		return successJSON[connection](t, f, "todoist", "status")
	}
	if got := status(); got.State != "disconnected" {
		t.Fatalf("initial authentication state: %+v", got)
	}

	login := f.command(t, "--json", "todoist", "login", "--no-browser")
	stderr, err := login.StderrPipe()
	sessionOK(t, err)
	stdout, err := login.StdoutPipe()
	sessionOK(t, err)
	sessionOK(t, login.Start())
	t.Cleanup(func() { _ = login.Process.Kill() })
	lines := bufio.NewScanner(stderr)
	authURL := make(chan string, 1)
	go func() {
		for lines.Scan() {
			if line := lines.Text(); strings.HasPrefix(line, provider.URL+"/oauth/authorize?") {
				authURL <- line
			}
		}
		close(authURL)
	}()
	var authorize *url.URL
	select {
	case raw := <-authURL:
		authorize, err = url.Parse(raw)
		if err != nil || authorize.Path != "/oauth/authorize" {
			t.Fatal("login did not provide a usable authorization URL")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("login did not publish the fallback URL")
	}
	query := authorize.Query()
	mu.Lock()
	challenge = query.Get("code_challenge")
	callback, err := url.Parse(redirect)
	mu.Unlock()
	if err != nil || callback.Hostname() != "localhost" ||
		query.Get("client_id") != clientID || query.Get("response_type") != "code" ||
		query.Get("code_challenge_method") != "S256" || len(challenge) != 43 || len(query.Get("state")) != 43 {
		t.Fatal("invalid authorization challenge or callback")
	}
	browser := &http.Client{Timeout: time.Second}
	callbackRequest := func(state string, status int) {
		wanted := *callback
		wanted.RawQuery = url.Values{"state": {state}, "code": {code}}.Encode()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, wanted.String(), nil)
		sessionOK(t, err)
		reply, err := browser.Do(request)
		if err != nil {
			t.Fatal("callback endpoint unavailable")
		}
		defer reply.Body.Close()
		if reply.StatusCode != status {
			t.Fatalf("callback status %d, want %d", reply.StatusCode, status)
		}
	}
	callbackRequest("wrong-state", http.StatusBadRequest)
	callbackRequest(query.Get("state"), http.StatusOK)
	var loggedIn connection
	sessionOK(t, json.NewDecoder(stdout).Decode(&loggedIn))
	sessionOK(t, login.Wait())
	if loggedIn.State != "connected" || loggedIn.Account != account || loggedIn.Writable || strings.Join(loggedIn.Scopes, ",") != "data:read" {
		t.Fatalf("actual grant not reflected: %+v", loggedIn)
	}

	stop(syscall.SIGTERM)
	stop = start()
	defer stop(syscall.SIGTERM)
	if got := status(); got.State != "connected" || got.Account != account || got.Writable {
		t.Fatalf("restart did not preserve account/scope: %+v", got)
	}
	execution := successJSON[tracking.ExecutionControl](t, f, "project", "execution", "get", "--project-id", string(owner))
	if execution.State == tracking.ExecutionEnabled {
		t.Fatal("OAuth authorized local execution")
	}
	disconnected := successJSON[connection](t, f, "todoist", "disconnect")
	if disconnected.State != "disconnected" || disconnected.Account != "" || status().State != "disconnected" {
		t.Fatalf("disconnect retained user authorization: %+v", disconnected)
	}
	mu.Lock()
	defer mu.Unlock()
	if registrations != 1 || exchanges != 1 || renewals != 1 {
		t.Fatalf("registration/exchange/rotation count: %d/%d/%d", registrations, exchanges, renewals)
	}
}

func TestTodoistOAuthCLIInputsAndCancellation(t *testing.T) {
	f := newCLIFixture(t)
	help := f.call(t, "todoist", "--help")
	if help.code != 0 || !strings.Contains(help.out, "--no-browser") || !strings.Contains(help.out, "revoke access") {
		t.Fatalf("auth help did not describe supported commands: %+v", help)
	}
	help = f.call(t, "todoist", "login", "--help")
	if help.code != 0 || !strings.Contains(help.out, "--no-browser") {
		t.Fatalf("login help: %+v", help)
	}
	help = f.call(t, "project", "todoist", "bind", "--help")
	if help.code != 0 || !strings.Contains(help.out, "shipit todoist login") {
		t.Fatalf("binding help: %+v", help)
	}
	for _, args := range [][]string{{"typo"}, {"status", "--no-browser"}, {"login", "unrecognized"}, {"login", "--no-browser", "--no-browser"}} {
		jsonError(t, f.call(t, append([]string{"--json", "todoist"}, args...)...), 2, "invalid_arguments")
	}
	unavailable := f.call(t, "--json", "todoist", "login", "--no-browser")
	jsonError(t, unavailable, 3, "unavailable")
	jsonError(t, f.call(t, "--json", "--runtime-dir", "relative", "todoist", "status"), 1, "unsafe_path")
	var registrations atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth/register" {
			t.Error("canceled login sent a token exchange")
			w.WriteHeader(400)
			return
		}
		var request struct {
			Redirects []string `json:"redirect_uris"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("invalid registration")
			w.WriteHeader(400)
			return
		}
		registrations.Add(1)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "tdd_cancel_fixture", "token_endpoint_auth_method": "none", "redirect_uris": request.Redirects})
	}))
	defer provider.Close()
	daemonCmd := f.command(t, "daemon")
	daemonCmd.Env = append(daemonCmd.Env, "SHIPIT_TODOIST_OAUTH_FIXTURE="+provider.URL)
	stop := startCLIDaemon(t, daemonCmd, f.run)
	defer stop(syscall.SIGTERM)
	before := f.call(t, "todoist", "status")
	if before.code != 0 || before.out != "Todoist authorization disconnected\n" {
		t.Fatalf("plain auth status: %+v", before)
	}
	jsonError(t, f.call(t, "--json", "todoist", "use-personal-token"), 4, "todoist_unavailable")
	client := daemon.Client{RuntimeDir: f.run}
	if _, err := client.CancelTodoistLogin(t.Context(), "wrong"); !errors.Is(err, daemon.ErrInvalidRequest) {
		t.Fatalf("malformed flow accepted: %v", err)
	}
	for _, flags := range [][]string{nil, {"--no-browser"}} {
		login := f.command(t, append([]string{"todoist", "login"}, flags...)...)
		login.Env = append(login.Env, "DISPLAY=", "WAYLAND_DISPLAY=")
		stderr, err := login.StderrPipe()
		sessionOK(t, err)
		sessionOK(t, login.Start())
		t.Cleanup(func() { _ = login.Process.Kill() })
		line := bufio.NewScanner(stderr)
		haveURL := make(chan bool, 1)
		go func() {
			for line.Scan() {
				if strings.HasPrefix(line.Text(), provider.URL+"/oauth/authorize?") {
					haveURL <- true
				}
			}
			close(haveURL)
		}()
		select {
		case ok := <-haveURL:
			if !ok {
				t.Fatal("headless login omitted browser URL")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for browser URL")
		}
		other := f.call(t, "--json", "todoist", "login", "--no-browser")
		jsonError(t, other, 4, "todoist_login_in_progress")
		sessionOK(t, login.Process.Signal(syscall.SIGTERM))
		if exit, ok := login.Wait().(*exec.ExitError); !ok || exit.ExitCode() != 130 {
			t.Fatal("canceled login did not exit 130")
		}
	}
	if registrations.Load() != 1 {
		t.Fatal("canceled login registered another Shipit client")
	}
}

func TestTodoistBrowserCommandAndAuthorizationOutput(t *testing.T) {
	const address = "https://app.todoist.com/oauth/authorize?state=example"
	if !validTodoistBrowserURL(address) || !validTodoistBrowserURL("http://127.0.0.1:1234/oauth/authorize?state=fixture") {
		t.Fatal("safe approval page rejected")
	}
	for _, raw := range []string{"-x", "https://elsewhere.test/oauth/authorize?x=y", "https://app.todoist.com/bad?x=y", "https://a@app.todoist.com/oauth/authorize?x=y", "https://app.todoist.com/oauth/authorize?x=y#other", "https://app.todoist.com/oauth/authorize", "http://app.todoist.com/oauth/authorize?x=y", "://"} {
		if validTodoistBrowserURL(raw) {
			t.Fatalf("unexpected browser target %q", raw)
		}
	}
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "fixture")
	for _, test := range []struct{ platform, path string }{{"darwin", "/usr/bin/open"}, {"linux", "/usr/bin/xdg-open"}, {"unsupported", ""}} {
		var argv []string
		openTodoistBrowser(t.Context(), test.platform, address, func(cmd *exec.Cmd) error {
			argv = cmd.Args
			if cmd.Path != test.path || cmd.Stdout != nil || cmd.Stderr != nil {
				t.Fatalf("unsafe browser process: %+v", cmd)
			}
			return errors.New("synthetic opener unavailable")
		})
		if test.path == "" && len(argv) != 0 || test.path != "" && !slices.Equal(argv, []string{test.path, address}) {
			t.Fatalf("unexpected %s argv: %v", test.platform, argv)
		}
	}
	for _, test := range []struct {
		status daemon.TodoistAuthStatus
		text   string
	}{
		{daemon.TodoistAuthStatus{State: "connected", Account: "actor", Mode: "oauth", Writable: true}, "shipit project todoist bind"},
		{daemon.TodoistAuthStatus{State: "connected", Account: "actor", Mode: "oauth"}, "Read-only grant"},
		{daemon.TodoistAuthStatus{State: "reconnect_required"}, "shipit todoist login"},
	} {
		if output := formatTodoistAuth(test.status); !strings.Contains(output, test.text) {
			t.Fatalf("invalid connection guidance: %s", output)
		}
	}
}

type todoistBrokenProgress struct{}

func (todoistBrokenProgress) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestTodoistLoginRejectsPeerAndOutputFaults(t *testing.T) {
	f := newCLIFixture(t)
	const validURL = "https://app.todoist.com/oauth/authorize?state=synthetic"
	const validCallback = "localhost:48732"
	flow := strings.Repeat("v", 43)
	send := func(method, state, auth, callback string) func(*net.UnixConn, requestFrame) error {
		return func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "todoist.auth."+method {
				return fmt.Errorf("unexpected auth protocol method %q", req.Method)
			}
			value := daemon.TodoistAuthStatus{State: state, Authorize: auth, Callback: callback}
			if method == "begin" {
				value.Flow = flow
			} else if req.Params["flow"] != flow {
				return errors.New("authorization request lost its flow identity")
			}
			return json.NewEncoder(conn).Encode(map[string]any{"version": 1, "result": value})
		}
	}
	for _, test := range []struct {
		name, auth, callback  string
		want                  error
		broken, cancelContext bool
	}{
		{"wrong-provider", "https://untrusted.test/oauth/authorize?state=synthetic", validCallback, daemon.ErrProtocol, false, false},
		{"wrong-callback", validURL, "localhost:broken", daemon.ErrProtocol, false, false},
		{"broken-progress", validURL, validCallback, outputError, true, false},
		{"canceled-context", validURL, validCallback, context.Canceled, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			local, listen := f.withPeer(t, test.name)
			begin := send("begin", "waiting", test.auth, test.callback)
			steps := []func(*net.UnixConn, requestFrame) error{begin}
			steps = append(steps, send("cancel", "login_inactive", "", ""))
			await := servePeer(t, listen, steps...)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var output io.Writer = io.Discard
			if test.broken {
				output = todoistBrokenProgress{}
			}
			if test.cancelContext {
				output = todoistCancelProgress{cancel}
			}
			login := todoistLogin{client: daemon.Client{RuntimeDir: local.run}, noBrowser: true}
			_, err := login.run(ctx, output)
			if !errors.Is(err, test.want) {
				t.Fatalf("wanted %v, got %v", test.want, err)
			}
			await()
		})
	}
}

type todoistCancelProgress struct{ cancel context.CancelFunc }

func (w todoistCancelProgress) Write(p []byte) (int, error) { w.cancel(); return len(p), nil }

func TestTodoistLoginCanceledAfterAuthorizationURL(t *testing.T) {
	f := newCLIFixture(t)
	local, listener := f.withPeer(t, "cancel-after-url")
	flow := strings.Repeat("y", 43)
	send := func(method string, respond bool) func(*net.UnixConn, requestFrame) error {
		return func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "todoist.auth."+method {
				return fmt.Errorf("auth method %q instead of %s", req.Method, method)
			}
			if method != "begin" && req.Params["flow"] != flow {
				return errors.New("flow identity changed")
			}
			if !respond {
				return nil
			}
			s := daemon.TodoistAuthStatus{State: "login_inactive"}
			if method == "begin" {
				s = daemon.TodoistAuthStatus{State: "waiting", Flow: flow, Authorize: "https://app.todoist.com/oauth/authorize?state=fixture", Callback: "localhost:48732"}
			}
			return json.NewEncoder(conn).Encode(map[string]any{"version": 1, "result": s})
		}
	}
	await := servePeer(t, listener, send("begin", true), send("flow", false), send("cancel", true))
	login := todoistLogin{client: daemon.Client{RuntimeDir: local.run}, noBrowser: true}
	if _, err := login.run(t.Context(), io.Discard); err == nil {
		t.Fatal("login incorrectly succeeded after shutdown of poll connection")
	}
	await()
}
