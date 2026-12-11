package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking/todoist"
)

const (
	oauthTestID      = "tdd_test_client"
	oauthTestInitial = "first-access"
	oauthTestRefresh = "first-refresh"
	oauthTestAccount = "user-17"
)

type oauthTestScript struct {
	respond func(string, http.ResponseWriter, *http.Request)
}

func oauthManager(t *testing.T, script oauthTestScript) (*todoistAuth, *httptest.Server) {
	t.Helper()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		script.respond(r.URL.Path, w, r)
	}))
	t.Cleanup(provider.Close)
	ctx, cancel := context.WithCancel(t.Context())
	dir := t.TempDir()
	auth := newTodoistAuth(ctx, Config{DataDir: dir, ConfigFile: filepath.Join(dir, "config.json")}, provider.URL)
	t.Cleanup(func() { cancel(); auth.workers.Wait() })
	return auth, provider
}

func oauthTestCredential(at time.Time, scope string) oauthCredential {
	return oauthCredential{
		Mode: "oauth", ClientID: oauthTestID, RedirectPort: 48732, Account: oauthTestAccount,
		Expires: at, Token: oauthToken{Access: oauthTestInitial, Refresh: oauthTestRefresh, Type: "Bearer", Seconds: 3600, Scope: scope},
	}
}

func writeTestToken(w http.ResponseWriter, scope, refresh string) {
	_ = json.NewEncoder(w).Encode(oauthToken{Access: "rotated-access", Refresh: refresh, Type: "Bearer", Seconds: 3600, Scope: scope})
}

func writeTestAccount(w http.ResponseWriter, account string) {
	_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]string{"id": account}})
}

func TestTodoistConcurrentRefreshAndScopeFencing(t *testing.T) {
	var renewals atomic.Int32
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var auth *todoistAuth
	auth, provider := oauthManager(t, oauthTestScript{respond: func(path string, w http.ResponseWriter, r *http.Request) {
		switch path {
		case "/oauth/access_token":
			renewals.Add(1)
			record, err := auth.readCredential()
			if err != nil || record.Mode != "reconnect_required" || record.Token != (oauthToken{}) ||
				r.Form.Get("refresh_token") != oauthTestRefresh || r.Form.Get("client_id") != oauthTestID {
				t.Error("refresh request preceded durable restart fence")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			writeTestToken(w, oauthReadScope, "rotated-refresh")
		case "/api/v1/sync":
			if r.Header.Get("Authorization") != "Bearer rotated-access" {
				t.Error("stale access token used after expiry")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeTestAccount(w, oauthTestAccount)
		default:
			t.Errorf("unexpected route %q", path)
		}
	}})
	auth.now = func() time.Time { return now }
	check(t, auth.writeCredential(oauthTestCredential(now, oauthScope)))
	var callers sync.WaitGroup
	for range 6 {
		callers.Go(func() {
			status := auth.status(t.Context())
			if status.State != "connected" || status.Account != oauthTestAccount || status.Writable || len(status.Scopes) != 1 ||
				status.Scopes[0] != oauthReadScope || !status.Expires.Equal(now.Add(time.Hour)) {
				t.Errorf("rotated reduced grant: %+v", status)
			}
		})
	}
	callers.Wait()
	if renewals.Load() != 1 {
		t.Fatalf("concurrent renewals %d", renewals.Load())
	}
	if c, err := auth.trackingClient(t.Context(), provider.URL); c != nil || !errors.Is(err, todoist.ErrCredential) {
		t.Fatal("read-only grant admitted to the writing worker")
	}
	restarted := newTodoistAuth(t.Context(), Config{DataDir: auth.dataDir}, provider.URL)
	restarted.now = auth.now
	if got := restarted.status(t.Context()); got.State != "connected" || got.Writable || renewals.Load() != 1 {
		t.Fatalf("persisted rotation was not honored: %+v", got)
	}
}

func TestTodoistFailedRefreshPersistsReconnect(t *testing.T) {
	for _, mode := range []string{"response-loss", "grace-without-refresh", "unchanged-refresh", "scope-escalation", "account-mismatch", "account-unavailable"} {
		t.Run(mode, func(t *testing.T) {
			var renewals atomic.Int32
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			auth, provider := oauthManager(t, oauthTestScript{respond: func(path string, w http.ResponseWriter, r *http.Request) {
				if path == "/oauth/access_token" {
					renewals.Add(1)
					switch mode {
					case "response-loss":
						conn, _, err := http.NewResponseController(w).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_ = conn.Close()
					case "grace-without-refresh":
						writeTestToken(w, oauthReadScope, "")
					case "unchanged-refresh":
						writeTestToken(w, oauthReadScope, oauthTestRefresh)
					case "scope-escalation":
						writeTestToken(w, oauthScope, "rotated-refresh")
					default:
						writeTestToken(w, oauthReadScope, "rotated-refresh")
					}
					return
				}
				if mode == "account-unavailable" {
					http.Error(w, "untrusted provider reply", http.StatusBadGateway)
					return
				}
				writeTestAccount(w, "other-account")
			}})
			auth.now = func() time.Time { return now }
			check(t, auth.writeCredential(oauthTestCredential(now, oauthReadScope)))
			verify := func(a *todoistAuth) {
				t.Helper()
				got := a.status(t.Context())
				if got.State != "reconnect_required" || got.Account != oauthTestAccount || got.Writable {
					t.Fatalf("uncertain rotation misreported: %+v", got)
				}
			}
			verify(auth)
			verify(newTodoistAuth(t.Context(), Config{DataDir: auth.dataDir}, provider.URL))
			if renewals.Load() != 1 {
				t.Fatalf("possibly consumed credential replayed %d times", renewals.Load())
			}
			raw, err := os.ReadFile(filepath.Join(auth.dataDir, auth.filename))
			check(t, err)
			if strings.Contains(string(raw), "first-") || strings.Contains(string(raw), "rotated-") {
				t.Fatal("failed refresh retained credential bytes")
			}
		})
	}
}

func TestTodoistCredentialLeaseAndProviderStatus(t *testing.T) {
	var reply atomic.Int32
	var actual atomic.Int32
	auth, provider := oauthManager(t, oauthTestScript{respond: func(path string, w http.ResponseWriter, r *http.Request) {
		actual.Add(1)
		if status := reply.Load(); status != 0 {
			http.Error(w, "untrusted provider reply", int(status))
			return
		}
		writeTestAccount(w, oauthTestAccount)
	}})
	now := time.Now()
	auth.now = func() time.Time { return now }
	record := oauthTestCredential(now.Add(time.Hour), oauthScope)
	check(t, auth.writeCredential(record))
	c, err := auth.trackingClient(t.Context(), provider.URL)
	check(t, err)
	if account, err := c.Account(t.Context()); err != nil || account != oauthTestAccount {
		t.Fatalf("credential-bound account proof %s %v", account, err)
	}
	for _, test := range []struct {
		code  int
		state string
	}{{http.StatusUnauthorized, "reconnect_required"}, {http.StatusBadGateway, "account_unverified"}} {
		reply.Store(int32(test.code))
		if got := auth.status(t.Context()); got.State != test.state || got.Writable {
			t.Fatalf("status %d became %+v", test.code, got)
		}
		stored, err := auth.readCredential()
		check(t, err)
		if !stored.Expires.Equal(record.Expires) || stored.Token != record.Token {
			t.Fatal("status destroyed credentials after a failed read")
		}
	}
	reply.Store(0)
	if got := auth.status(t.Context()); got.State != "connected" || !got.Writable {
		t.Fatalf("credential did not recover: %+v", got)
	}
	now = now.Add(time.Hour)
	if _, err = c.Account(t.Context()); !errors.Is(err, todoist.ErrCredential) {
		t.Fatalf("expired lease accepted: %v", err)
	}
	now = now.Add(-time.Hour)
	if got := auth.disconnect(); got.State != "disconnected" {
		t.Fatalf("disconnect: %+v", got)
	}
	before := actual.Load()
	if _, err = c.Account(t.Context()); !errors.Is(err, todoist.ErrCredential) || actual.Load() != before {
		t.Fatalf("retained lease survived disconnection: %v", err)
	}
	if _, err = auth.trackingClient(t.Context(), ""); !errors.Is(err, todoist.ErrCredential) {
		t.Fatalf("fixture authorization leaked to live: %v", err)
	}
}

func TestTodoistPublicProviderBoundaries(t *testing.T) {
	for _, endpoint := range []string{"https://example.org", "http://127.0.0.1", "http://127.0.0.1:3/?unsafe", "http://127.0.0.1:wrong", "http://localhost:3", "http://127.0.0.1:3#fragment"} {
		if _, ok := todoistOAuthProvider(endpoint); ok {
			t.Fatalf("unsafe fixture endpoint accepted: %q", endpoint)
		}
	}
	for _, mode := range []string{"redirect", "oversized", "malformed", "wrong-registration", "empty-grant"} {
		t.Run(mode, func(t *testing.T) {
			var onward atomic.Int32
			loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { onward.Add(1) }))
			defer loop.Close()
			a, _ := oauthManager(t, oauthTestScript{respond: func(_ string, w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "redirect":
					http.Redirect(w, r, loop.URL, http.StatusFound)
				case "oversized":
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(strings.Repeat("x", oauthMaxResponse+1)))
				case "malformed":
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte("{"))
				case "wrong-registration":
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"client_id":"unrelated-client-id","token_endpoint_auth_method":"client_secret_post","redirect_uris":["http://untrusted/"]}`))
				case "empty-grant":
					writeTestToken(w, "", "rotated-refresh")
				}
			}})
			for range 2 {
				if mode == "empty-grant" {
					if _, err := a.provider.token(t.Context(), url.Values{}); !errors.Is(err, errOAuthProvider) {
						t.Fatal("empty scope accepted")
					}
				} else if got := a.begin(t.Context()); got.State != "registration_failed" {
					t.Fatalf("invalid registration accepted: %+v", got)
				}
			}
			if onward.Load() != 0 {
				t.Fatal("credential endpoint followed a redirect")
			}
		})
	}
	var out object
	if oauthPOST(t.Context(), ":", "application/json", "", http.StatusOK, &out) == nil {
		t.Fatal("malformed endpoint accepted")
	}
	if _, err := (oauthProvider{apiOrigin: "invalid"}).prove(t.Context(), oauthToken{Access: "bad access"}); !errors.Is(err, errOAuthProvider) {
		t.Fatal("unusable access was used for proof")
	}
}

type object map[string]any

func TestTodoistOwnedCredentialsAndLoginAvailability(t *testing.T) {
	disabled := newTodoistAuth(t.Context(), Config{}, "https://example.org")
	for _, state := range []TodoistAuthStatus{disabled.begin(t.Context()), disabled.status(t.Context()), disabled.disconnect(), disabled.usePersonalToken(t.Context())} {
		if state.State != "unavailable" {
			t.Fatalf("invalid fixture used: %+v", state)
		}
	}
	auth := newTodoistAuth(t.Context(), Config{DataDir: "relative"}, "")
	for _, state := range []TodoistAuthStatus{auth.begin(t.Context()), auth.status(t.Context()), auth.disconnect(), auth.usePersonalToken(t.Context())} {
		if state.State != "storage_error" {
			t.Fatalf("unsafe credential storage: %+v", state)
		}
	}
	auth.dataDir = t.TempDir()
	busy, err := net.Listen("tcp4", "127.0.0.1:0")
	check(t, err)
	auth.listen = busy.Addr().String()
	defer busy.Close()
	if got := auth.begin(t.Context()); got.State != "callback_unavailable" {
		t.Fatalf("occupied callback: %+v", got)
	}
	target := filepath.Join(auth.dataDir, "private-target")
	check(t, os.WriteFile(target, []byte("unmodified"), 0600))
	cred := filepath.Join(auth.dataDir, auth.filename)
	for _, test := range []struct {
		name string
		make func() error
	}{
		{"symlink", func() error { return os.Symlink(target, cred) }},
		{"hard link", func() error { return os.Link(target, cred) }},
		{"directory", func() error { return os.Mkdir(cred, 0700) }},
		{"wide mode", func() error { return os.WriteFile(cred, []byte("{}"), 0644) }},
		{"malformed", func() error { return os.WriteFile(cred, []byte("{"), 0600) }},
		{"oversized", func() error { return os.WriteFile(cred, make([]byte, oauthRecordLimit+1), 0600) }},
		{"unknown state", func() error { return os.WriteFile(cred, []byte(`{"mode":"unknown"}`), 0600) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			check(t, test.make())
			if got := auth.status(t.Context()); got.State != "storage_error" {
				t.Fatalf("unsafe file accepted: %+v", got)
			}
			if err := auth.writeCredential(oauthCredential{}); !errors.Is(err, todoist.ErrCredential) {
				t.Fatalf("unsafe record overwritten: %v", err)
			}
			check(t, os.Remove(cred))
		})
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "unmodified" {
		t.Fatal("credential validation wrote through an alias")
	}
	staged := filepath.Join(auth.dataDir, "."+auth.filename+".next")
	check(t, os.Mkdir(staged, 0700))
	if err := auth.writeCredential(oauthCredential{}); !errors.Is(err, todoist.ErrCredential) {
		t.Fatalf("unsafe stage replaced: %v", err)
	}
	check(t, os.Remove(staged))
	check(t, os.WriteFile(staged, []byte("interrupted stage"), 0600))
	check(t, auth.writeCredential(oauthCredential{}))
	if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("interrupted stage retained")
	}
	if info, err := os.Stat(cred); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credential record is not private")
	}
}

func TestTodoistOAuthCallbackLifecycle(t *testing.T) {
	var registrations, exchanges atomic.Int32
	var elapsed atomic.Int64
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var scenario atomic.Value
	scenario.Store("connect")
	var auth *todoistAuth
	auth, provider := oauthManager(t, oauthTestScript{respond: func(path string, w http.ResponseWriter, r *http.Request) {
		switch path {
		case "/oauth/register":
			registrations.Add(1)
			var request struct {
				Redirects []string `json:"redirect_uris"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"client_id": oauthTestID, "token_endpoint_auth_method": "none", "redirect_uris": request.Redirects})
		case "/oauth/access_token":
			exchanges.Add(1)
			if scenario.Load() == "exchange_failed" {
				http.Error(w, "provider body must remain private", http.StatusBadRequest)
				return
			}
			if scenario.Load() == "expired_login" {
				check(t, json.NewEncoder(w).Encode(oauthToken{
					Access: "short-access", Refresh: "short-refresh", Type: "Bearer", Seconds: 1, Scope: oauthScope,
				}))
				return
			}
			if scenario.Load() == "recover_login" && r.Form.Get("refresh_token") != "short-refresh" {
				t.Error("refresh did not use the completed login credential")
			}
			writeTestToken(w, oauthScope, "rotated-refresh")
		case "/api/v1/sync":
			switch scenario.Load() {
			case "account_unverified":
				http.Error(w, "untrusted", http.StatusBadGateway)
				return
			case "account_mismatch":
				writeTestAccount(w, "other-account")
				return
			case "expired_login":
				elapsed.Store(1)
			case "storage_error":
				if err := os.Mkdir(filepath.Join(auth.dataDir, "."+auth.filename+".next"), 0700); err != nil {
					t.Error(err)
				}
			}
			writeTestAccount(w, oauthTestAccount)
		default:
			t.Error("unexpected OAuth provider route")
		}
	}})
	auth.now = func() time.Time { return now.Add(time.Duration(elapsed.Load()) * time.Second) }
	if got := auth.flowStatus(oauthNonce(), false); got.State != "login_inactive" {
		t.Fatalf("unknown login: %+v", got)
	}
	browser := &http.Client{Timeout: 2 * time.Second}
	start := func() (TodoistAuthStatus, *url.URL) {
		t.Helper()
		flow := auth.begin(t.Context())
		if flow.State != "waiting" || !strings.HasPrefix(flow.Authorize, provider.URL+"/oauth/authorize?") {
			t.Fatalf("login did not begin: %+v", flow)
		}
		page, err := url.Parse(flow.Authorize)
		check(t, err)
		callback, err := url.Parse(page.Query().Get("redirect_uri"))
		check(t, err)
		callback.RawQuery = url.Values{"state": {page.Query().Get("state")}, "code": {"synthetic-code"}}.Encode()
		return flow, callback
	}
	send := func(u *url.URL, host, method string, status int) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, u.String(), nil)
		check(t, err)
		if host != "" {
			req.Host = host
		}
		reply, err := browser.Do(req)
		if err != nil {
			t.Fatal("could not reach synthetic callback")
		}
		defer reply.Body.Close()
		if reply.StatusCode != status || reply.Header.Get("Cache-Control") != "no-store" || reply.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("unexpected callback response status=%d", reply.StatusCode)
		}
	}
	flow, callback := start()
	if another := auth.begin(t.Context()); another.State != "login_in_progress" {
		t.Fatalf("overlapping login replaced state: %+v", another)
	}
	send(callback, "other.local", http.MethodGet, http.StatusBadRequest)
	send(callback, "", http.MethodPost, http.StatusBadRequest)
	wrongPath := *callback
	wrongPath.Path = "/wrong"
	send(&wrongPath, "", http.MethodGet, http.StatusBadRequest)
	invalid := *callback
	invalid.RawQuery = "code=synthetic-code"
	send(&invalid, "", http.MethodGet, http.StatusBadRequest)
	invalid.RawQuery = callback.RawQuery + "&state=duplicate"
	send(&invalid, "", http.MethodGet, http.StatusBadRequest)
	invalid.RawQuery = callback.RawQuery + "&error=denied"
	send(&invalid, "", http.MethodGet, http.StatusBadRequest)
	send(callback, "", http.MethodGet, http.StatusOK)
	send(callback, "", http.MethodGet, http.StatusConflict)
	if got := auth.flowStatus(flow.Flow, false); got.State != "connected" || !got.Writable {
		t.Fatalf("login failed: %+v", got)
	}
	preserved, err := auth.readCredential()
	check(t, err)
	for _, failure := range []string{"denied", "exchange_failed", "account_unverified", "account_mismatch", "canceled", "storage_error"} {
		scenario.Store(failure)
		flow, callback = start()
		want := failure
		switch failure {
		case "denied":
			denial := callback.Query()
			denial.Del("code")
			denial.Set("error", "access_denied")
			callback.RawQuery = denial.Encode()
			send(callback, "", http.MethodGet, http.StatusOK)
		case "canceled":
			want = "login_inactive"
			if got := auth.flowStatus(flow.Flow, true); got.State != want {
				t.Fatalf("cancel did not close flow: %+v", got)
			}
		default:
			send(callback, "", http.MethodGet, http.StatusOK)
		}
		if got := auth.flowStatus(flow.Flow, false); got.State != want {
			t.Fatalf("failure %s: %+v", failure, got)
		}
		stored, err := auth.readCredential()
		check(t, err)
		if !stored.Expires.Equal(preserved.Expires) || stored.Account != preserved.Account || stored.Token != preserved.Token {
			t.Fatalf("failed %s flow replaced saved credential", failure)
		}
		if failure == "storage_error" {
			_ = os.Remove(filepath.Join(auth.dataDir, "."+auth.filename+".next"))
			scenario.Store("connect")
			if got := auth.status(t.Context()); got.State != "connected" {
				t.Fatalf("pre-rename failure disrupted existing credentials: %+v", got)
			}
		}
	}
	if got := auth.disconnect(); got.State != "disconnected" {
		t.Fatalf("disconnect after canceled flow: %+v", got)
	}
	if registrations.Load() != 1 || exchanges.Load() != 5 {
		t.Fatalf("unexpected registration/exchange counts: %d %d", registrations.Load(), exchanges.Load())
	}
	scenario.Store("expired_login")
	flow, callback = start()
	send(callback, "", http.MethodGet, http.StatusOK)
	if got := auth.flowStatus(flow.Flow, false); got.State != "account_unverified" || got.Writable ||
		got.Account != oauthTestAccount || !got.Expires.Equal(now.Add(time.Second)) {
		t.Fatalf("expired callback proof reported state=%s writable=%t", got.State, got.Writable)
	}
	scenario.Store("recover_login")
	if got := auth.status(t.Context()); got.State != "connected" || !got.Writable ||
		got.Account != oauthTestAccount || exchanges.Load() != 7 {
		t.Fatalf("completed login could not refresh: state=%s writable=%t", got.State, got.Writable)
	}
}

func TestTodoistExplicitPersonalCompatibility(t *testing.T) {
	var account atomic.Value
	account.Store(oauthTestAccount)
	var fail atomic.Bool
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if fail.Load() {
			http.Error(w, "untrusted", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture-personal" {
			t.Error("wrong compatibility credential")
		}
		writeTestAccount(w, account.Load().(string))
	}))
	defer provider.Close()
	dir := t.TempDir()
	auth := newTodoistAuth(t.Context(), Config{DataDir: dir, ConfigFile: filepath.Join(dir, "config.json")}, "")
	tokenFile := filepath.Join(dir, "todoist.token")
	check(t, os.WriteFile(tokenFile, []byte("fixture-personal"), 0600))
	if _, err := auth.trackingClient(t.Context(), ""); !errors.Is(err, todoist.ErrCredential) {
		t.Fatal("personal token file implicitly selected")
	}
	if got := auth.status(t.Context()); got.State != "disconnected" {
		t.Fatalf("implicit compatibility: %+v", got)
	}
	auth.personalClient = func(path, origin string) (*todoist.Client, error) {
		if _, err := todoistClient(path, origin); err != nil {
			return nil, err
		}
		return todoist.NewClient("fixture-personal", provider.URL)
	}
	check(t, os.Chmod(tokenFile, 0644))
	if got := auth.usePersonalToken(t.Context()); got.State != "personal_token_unavailable" {
		t.Fatalf("unsafe compatibility path: %+v", got)
	}
	check(t, os.Chmod(tokenFile, 0600))
	fail.Store(true)
	if got := auth.usePersonalToken(t.Context()); got.State != "account_unverified" {
		t.Fatalf("unproven compatibility: %+v", got)
	}
	fail.Store(false)
	stage := filepath.Join(dir, "."+auth.filename+".next")
	check(t, os.Mkdir(stage, 0700))
	if got := auth.usePersonalToken(t.Context()); got.State != "storage_error" {
		t.Fatalf("unsafe stored compatibility: %+v", got)
	}
	check(t, os.Remove(stage))
	if got := auth.usePersonalToken(t.Context()); got.State != "connected" || got.Mode != "personal_token" || !got.Writable {
		t.Fatalf("compatibility failed: %+v", got)
	}
	account.Store("different-account")
	if got := auth.usePersonalToken(t.Context()); got.State != "account_mismatch" {
		t.Fatalf("personal credential retargeted: %+v", got)
	}
	if got := auth.status(t.Context()); got.State != "account_mismatch" {
		t.Fatalf("stored account concealed mismatch: %+v", got)
	}
	client, err := auth.trackingClient(t.Context(), "")
	check(t, err)
	if _, err = client.Account(t.Context()); err == nil {
		t.Fatal("different account passed fenced client proof")
	}
	if got := auth.disconnect(); got.State != "disconnected" {
		t.Fatalf("personal disconnect: %+v", got)
	}
	before := requests.Load()
	if got := auth.status(t.Context()); got.State != "disconnected" || requests.Load() != before {
		t.Fatalf("disconnect silently re-selected personal token: %+v", got)
	}
	check(t, auth.writeCredential(oauthTestCredential(time.Now().Add(time.Hour), oauthScope)))
	if got := auth.usePersonalToken(t.Context()); got.State != "disconnect_first" {
		t.Fatalf("compatibility silently replaced OAuth: %+v", got)
	}
	check(t, os.WriteFile(filepath.Join(dir, "todoist-fixture.token"), []byte("fixture-only"), 0600))
	if _, err := auth.trackingClient(t.Context(), provider.URL); err != nil {
		t.Fatalf("legacy fixture token compatibility: %v", err)
	}
}

func TestTodoistCredentialDurabilityFailures(t *testing.T) {
	var mode atomic.Value
	mode.Store("success")
	now := time.Now().UTC()
	var auth *todoistAuth
	var proofCalls atomic.Int32
	auth, provider := oauthManager(t, oauthTestScript{respond: func(path string, w http.ResponseWriter, r *http.Request) {
		switch path {
		case "/oauth/register":
			var req struct {
				Redirects []string `json:"redirect_uris"`
			}
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				t.Error("invalid registration")
				w.WriteHeader(400)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"client_id": oauthTestID, "token_endpoint_auth_method": "none", "redirect_uris": req.Redirects})
		case "/oauth/access_token":
			writeTestToken(w, oauthScope, "rotated-refresh")
		case "/api/v1/sync":
			proofCalls.Add(1)
			if mode.Load() == "invalid_after_exchange" {
				path := filepath.Join(auth.dataDir, auth.filename)
				if err := os.WriteFile(path, []byte("corrupted while proving account"), 0600); err != nil {
					t.Error(err)
				}
			}
			writeTestAccount(w, oauthTestAccount)
		default:
			t.Error("unexpected credential durability request")
		}
	}})
	// Registration must not start an authorization flow when its client
	// identity could not be persisted.
	staged := filepath.Join(auth.dataDir, "."+auth.filename+".next")
	check(t, os.Mkdir(staged, 0700))
	if got := auth.begin(t.Context()); got.State != "storage_error" {
		t.Fatalf("unsaved registration used: %+v", got)
	}
	check(t, os.Remove(staged))
	flow := auth.begin(t.Context())
	if flow.State != "waiting" {
		t.Fatalf("registration not recovered: %+v", flow)
	}
	page, err := url.Parse(flow.Authorize)
	check(t, err)
	callback, err := url.Parse(page.Query().Get("redirect_uri"))
	check(t, err)
	callback.RawQuery = url.Values{"state": {page.Query().Get("state")}, "code": {"synthetic-durability-code"}}.Encode()
	mode.Store("invalid_after_exchange")
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, callback.String(), nil)
	check(t, err)
	client := http.Client{Timeout: 2 * time.Second}
	reply, err := client.Do(request)
	check(t, err)
	check(t, reply.Body.Close())
	if got := auth.flowStatus(flow.Flow, false); got.State != "storage_error" {
		t.Fatalf("unsafe current record overwritten: %+v", got)
	}
	cred := filepath.Join(auth.dataDir, auth.filename)
	check(t, os.Remove(cred))
	mode.Store("success")
	original := oauthTestCredential(now, oauthScope)
	auth.now = func() time.Time { return now }
	check(t, auth.writeCredential(original))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := auth.refresh(canceled, original); !errors.Is(err, context.Canceled) || got.Token != original.Token {
		t.Fatalf("pre-canceled renewal altered credentials: %v", err)
	}
	check(t, os.Mkdir(staged, 0700))
	before := proofCalls.Load()
	if got := auth.status(t.Context()); got.State != "reconnect_required" || proofCalls.Load() != before {
		t.Fatalf("unpersisted refresh attempt left the daemon: %+v", got)
	}
	check(t, os.Remove(staged))
	var writes int
	auth.syncCredentialDir = func(dir *os.File) error {
		writes++
		if writes == 2 {
			return errors.New("synthetic directory sync failure after rename")
		}
		return dir.Sync()
	}
	if got := auth.status(t.Context()); got.State != "reconnect_required" || writes != 2 {
		t.Fatalf("uncertain replacement reused: %+v", got)
	}
	if got := auth.status(t.Context()); got.State != "storage_error" {
		t.Fatalf("uncertain file treated as durable: %+v", got)
	}
	if _, err = auth.trackingClient(t.Context(), provider.URL); !errors.Is(err, todoist.ErrCredential) {
		t.Fatalf("unconfirmed replacement reached worker: %v", err)
	}
	auth.syncCredentialDir = (*os.File).Sync
	if got := auth.disconnect(); got.State != "disconnected" {
		t.Fatalf("cannot recover disconnect: %+v", got)
	}
}

func TestTodoistCredentialDirectoryAndStagingFaults(t *testing.T) {
	dir := t.TempDir()
	auth := newTodoistAuth(t.Context(), Config{DataDir: filepath.Join(dir, "missing-parent", "child")}, "")
	if auth.writeCredential(oauthCredential{}) == nil {
		t.Fatal("credential directory was implicitly created")
	}
	auth.dataDir = filepath.Join(dir, "missing-child")
	if _, err := auth.readCredential(); !errors.Is(err, todoist.ErrCredential) {
		t.Fatal("missing terminal directory accepted")
	}
	auth.dataDir = dir
	check(t, os.Chmod(dir, 0777))
	if _, err := auth.readCredential(); !errors.Is(err, todoist.ErrCredential) {
		t.Fatal("writable credential directory accepted")
	}
	check(t, os.Chmod(dir, 0700))
	cred := filepath.Join(dir, auth.filename)
	bad := oauthTestCredential(time.Now().UTC().Add(time.Hour), oauthScope)
	bad.ClientID = "invalid"
	raw, err := json.Marshal(bad)
	check(t, err)
	check(t, os.WriteFile(cred, raw, 0600))
	if got := auth.status(t.Context()); got.State != "storage_error" {
		t.Fatalf("invalid client metadata: %+v", got)
	}
	check(t, os.Remove(cred))
	valid := oauthTestCredential(time.Now().UTC().Add(time.Hour), oauthScope)
	check(t, auth.writeCredential(valid))
	invalidTimestamp := valid
	invalidTimestamp.Expires = time.Date(10001, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := auth.writeCredential(invalidTimestamp); !errors.Is(err, todoist.ErrCredential) {
		t.Fatalf("unencodable replacement committed: %v", err)
	}
	got, err := auth.readCredential()
	check(t, err)
	if !got.Expires.Equal(valid.Expires) || got.Token != valid.Token {
		t.Fatal("failed atomic write damaged existing record")
	}
	check(t, os.Chmod(dir, 0500))
	if err := auth.writeCredential(valid); !errors.Is(err, todoist.ErrCredential) {
		t.Fatal("write through nonwritable credential directory")
	}
	check(t, os.Chmod(dir, 0700))
}

func TestTodoistCanceledCallbackDrainsActiveConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	auth := newTodoistAuth(ctx, Config{DataDir: t.TempDir()}, "")
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	check(t, err)
	f := &oauthFlow{state: oauthNonce(), ctx: ctx, cancel: cancel, listener: listener, result: authState("waiting")}
	auth.flow = f
	auth.serveCallback(listener, listener.Addr().String(), f, oauthTestID)
	conn, err := net.Dial("tcp4", listener.Addr().String())
	check(t, err)
	defer conn.Close()
	// An open request reading headers keeps http.Server.Shutdown from
	// draining within its one-second budget. Cleanup must close the socket.
	_, err = conn.Write([]byte("GET " + oauthCallback + " HTTP/1.1\r\n"))
	check(t, err)
	// Receive the connection at the server before canceling its listener.
	deadline := time.Now().Add(2 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		// The HTTP server's write deadline starts only after parsing. Use a
		// second request to confirm that the listener is accepting.
		probe, probeErr := http.Get("http://" + listener.Addr().String() + "/invalid")
		if probeErr == nil {
			_ = probe.Body.Close()
			ready = true
			break
		}
	}
	if !ready {
		t.Fatal("callback server never accepted connections")
	}
	f.stop()
	auth.workers.Wait()
	check(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	var b [1]byte
	if _, err := conn.Read(b[:]); err == nil {
		t.Fatal("canceled listener retained open HTTP connection")
	}
}

func TestTodoistAuthRejectsUnexpectedFlowArgument(t *testing.T) {
	m := newTodoistAuth(t.Context(), Config{DataDir: t.TempDir()}, "")
	if _, code := dispatchTodoistAuth(t.Context(), m, request{Method: todoistAuthStatus, Params: []byte(`{"flow":"unexpected"}`)}); code != codeInvalidRequest {
		t.Fatalf("status accepted an unrelated flow argument: %q", code)
	}
}

func TestTodoistBeginCancellationDuringRegistration(t *testing.T) {
	var registrations atomic.Int32
	auth, _ := oauthManager(t, oauthTestScript{respond: func(path string, w http.ResponseWriter, r *http.Request) {
		if path != "/oauth/register" {
			t.Error("unexpected provider route")
			return
		}
		registrations.Add(1)
		var request struct {
			Redirects []string `json:"redirect_uris"`
		}
		check(t, json.NewDecoder(r.Body).Decode(&request))
		w.WriteHeader(http.StatusCreated)
		check(t, json.NewEncoder(w).Encode(map[string]any{
			"client_id": oauthTestID, "token_endpoint_auth_method": "none", "redirect_uris": request.Redirects,
		}))
	}})
	request, cancel := context.WithCancel(t.Context())
	defer cancel()
	auth.syncCredentialDir = func(directory *os.File) error {
		cancel()
		return directory.Sync()
	}
	if got := auth.begin(request); got.State != "login_inactive" || auth.flow != nil {
		t.Fatalf("canceled registration published a login: state=%s", got.State)
	}
	registration, err := auth.readCredential()
	check(t, err)
	original := oauthTestCredential(time.Now().Add(time.Hour).UTC(), oauthScope)
	original.RedirectPort = registration.RedirectPort
	check(t, auth.writeCredential(original))
	if got := auth.begin(request); got.State != "login_inactive" || auth.flow != nil {
		t.Fatalf("canceled reconnect with saved registration published a login: state=%s", got.State)
	}
	saved, err := auth.readCredential()
	check(t, err)
	if saved.Token != original.Token || saved.Account != original.Account || !saved.Expires.Equal(original.Expires) {
		t.Fatal("canceled reconnect changed the previously saved authorization")
	}
	retry, finishRequest := context.WithCancel(t.Context())
	defer finishRequest()
	begun := auth.begin(retry)
	finishRequest()
	if begun.State != "waiting" || auth.flowStatus(begun.Flow, false).State != "waiting" || registrations.Load() != 1 {
		t.Fatalf("retry did not keep the saved registration and active listener: state=%s", begun.State)
	}
	transport := &http.Client{Timeout: time.Second}
	reply, err := transport.Get("http://" + begun.Callback + oauthCallback)
	check(t, err)
	defer reply.Body.Close()
	if reply.StatusCode != http.StatusBadRequest {
		t.Fatalf("live callback did not reject missing state: %d", reply.StatusCode)
	}
}

func TestTodoistExpiredRotationCanRefreshAfterRestart(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var elapsed atomic.Int64
	var renewed atomic.Int32
	first := oauthToken{Access: "short-access", Refresh: "short-refresh", Type: "Bearer", Seconds: 1, Scope: oauthScope}
	auth, provider := oauthManager(t, oauthTestScript{respond: func(path string, w http.ResponseWriter, r *http.Request) {
		switch path {
		case "/oauth/access_token":
			if renewed.Add(1) == 1 {
				if r.Form.Get("refresh_token") != oauthTestRefresh {
					t.Error("first renewal did not use the original refresh credential")
				}
				check(t, json.NewEncoder(w).Encode(first))
				return
			}
			if r.Form.Get("refresh_token") != first.Refresh {
				t.Error("second renewal did not use the persisted replacement")
			}
			writeTestToken(w, oauthScope, "final-refresh")
		case "/api/v1/sync":
			if r.Header.Get("Authorization") == "Bearer "+first.Access {
				elapsed.Store(1)
			}
			writeTestAccount(w, oauthTestAccount)
		default:
			t.Error("unexpected provider route")
		}
	}})
	auth.now = func() time.Time { return start.Add(time.Duration(elapsed.Load()) * time.Second) }
	check(t, auth.writeCredential(oauthTestCredential(start, oauthScope)))
	expires := start.Add(time.Second)
	if got := auth.status(t.Context()); got.State != "account_unverified" || got.Writable || !got.Expires.Equal(expires) {
		t.Fatalf("expired renewal reported state=%s writable=%t", got.State, got.Writable)
	}
	restarted := newTodoistAuth(t.Context(), Config{DataDir: auth.dataDir}, provider.URL)
	restarted.now = auth.now
	saved, err := restarted.readCredential()
	check(t, err)
	if saved.Mode != "oauth" || saved.Token != first || saved.Account != oauthTestAccount ||
		saved.ClientID != oauthTestID || !saved.Expires.Equal(expires) {
		t.Fatal("expired proof did not preserve the completed rotation")
	}
	if got := restarted.status(t.Context()); got.State != "connected" || !got.Writable ||
		got.Account != oauthTestAccount || renewed.Load() != 2 || !got.Expires.Equal(expires.Add(time.Hour)) {
		t.Fatalf("saved rotation was not usable for another refresh: state=%s writable=%t", got.State, got.Writable)
	}
}

func TestTodoistStatusUsesExpiryAtProofCompletion(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		proofSeconds int64
		state        string
		writable     bool
	}{
		{name: "valid", proofSeconds: 10, state: "connected", writable: true},
		{name: "expired", proofSeconds: 12, state: "account_unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var elapsed atomic.Int64
			auth, _ := oauthManager(t, oauthTestScript{respond: func(path string, w http.ResponseWriter, r *http.Request) {
				if path != "/api/v1/sync" || r.Header.Get("Authorization") != "Bearer "+oauthTestInitial {
					t.Error("account proof must use the previously valid grant")
				}
				elapsed.Store(tc.proofSeconds)
				writeTestAccount(w, oauthTestAccount)
			}})
			auth.now = func() time.Time { return start.Add(time.Duration(elapsed.Load()) * time.Second) }
			record := oauthTestCredential(start.Add(11*time.Second), oauthScope)
			check(t, auth.writeCredential(record))
			if got := auth.status(t.Context()); got.State != tc.state || got.Writable != tc.writable ||
				got.Account != oauthTestAccount || !got.Expires.Equal(record.Expires) {
				t.Fatalf("proof at %ds reported state=%s writable=%t", tc.proofSeconds, got.State, got.Writable)
			}
			saved, err := auth.readCredential()
			check(t, err)
			if saved.Token != record.Token || !saved.Expires.Equal(record.Expires) {
				t.Fatal("status should preserve the existing credential")
			}
		})
	}
}

func TestCorrectionOAuthCallbackClosesBrowserConnection(t *testing.T) {
	auth, _ := oauthManager(t, oauthTestScript{respond: func(path string, w http.ResponseWriter, r *http.Request) {
		if path != "/oauth/register" {
			http.NotFound(w, r)
			return
		}
		var request struct {
			Redirects []string `json:"redirect_uris"`
		}
		check(t, json.NewDecoder(r.Body).Decode(&request))
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"client_id": oauthTestID, "token_endpoint_auth_method": "none", "redirect_uris": request.Redirects})
	}})
	started := auth.begin(t.Context())
	if started.State != "waiting" {
		t.Fatalf("callback did not start: %s", started.State)
	}
	page, err := url.Parse(started.Authorize)
	check(t, err)
	callback := "http://" + started.Callback + oauthCallback + "?" +
		url.Values{"state": {page.Query().Get("state")}, "error": {"access_denied"}}.Encode()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, callback, nil)
	check(t, err)
	reply, err := http.DefaultClient.Do(request)
	check(t, err)
	defer reply.Body.Close()
	if reply.StatusCode != http.StatusOK || !reply.Close {
		t.Fatalf("callback left its authorization connection reusable: status=%d close=%t", reply.StatusCode, reply.Close)
	}
}
