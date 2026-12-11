package daemon

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/tracking/todoist"
)

// TodoistAuthStatus contains safe connection facts. "connected" is backed by
// an account proof made with the current credential.
type TodoistAuthStatus struct {
	State     string             `json:"state"`
	Mode      string             `json:"mode,omitempty"`
	Account   todoist.ResourceID `json:"account,omitempty"`
	Writable  bool               `json:"writable"`
	Scopes    []string           `json:"scopes,omitempty"`
	Expires   time.Time          `json:"expires,omitzero"`
	Flow      string             `json:"flow,omitempty"`
	Authorize string             `json:"authorization_url,omitempty"`
	Callback  string             `json:"callback_host,omitempty"`
}

type todoistAuth struct {
	ctx                           context.Context
	configFile, dataDir, filename string
	provider                      oauthProvider
	available                     bool
	listen                        string
	now                           func() time.Time

	personalClient    func(string, string) (*todoist.Client, error)
	syncCredentialDir func(*os.File) error

	mu               sync.Mutex
	flow             *oauthFlow
	lease            context.Context
	revoke           context.CancelFunc
	storageUncertain bool
	workers          sync.WaitGroup
}

type oauthFlow struct {
	id, state, verifier, redirect string
	ctx                           context.Context
	cancel                        context.CancelFunc
	listener                      net.Listener
	claimed                       bool
	result                        TodoistAuthStatus
}

func newTodoistAuth(ctx context.Context, cfg Config, fixture string) *todoistAuth {
	provider, available := todoistOAuthProvider(fixture)
	m := &todoistAuth{ctx: ctx, configFile: cfg.ConfigFile, dataDir: cfg.DataDir,
		filename: "todoist-oauth.json", provider: provider, available: available, listen: oauthListen, now: time.Now, personalClient: todoistClient, syncCredentialDir: (*os.File).Sync}
	if provider.apiOrigin != "" {
		m.filename = fixtureOAuthFilename(provider.apiOrigin)
		m.listen = "127.0.0.1:0"
	}
	m.lease, m.revoke = context.WithCancel(ctx)
	return m
}

func (f *oauthFlow) stop() {
	f.cancel()
	_ = f.listener.Close()
}

func authState(state string) TodoistAuthStatus { return TodoistAuthStatus{State: state} }

func (m *todoistAuth) begin(ctx context.Context) TodoistAuthStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil {
		return authState("login_inactive")
	}
	if !m.available {
		return authState("unavailable")
	}
	if m.flow != nil {
		if m.flow.result.State == "waiting" && m.flow.ctx.Err() == nil {
			return authState("login_in_progress")
		}
		m.flow.stop()
	}
	record, err := m.readCredential()
	if err != nil {
		return authState("storage_error")
	}
	address := m.listen
	if m.provider.apiOrigin != "" && record.RedirectPort != 0 {
		address = net.JoinHostPort("127.0.0.1", strconv.Itoa(record.RedirectPort))
	}
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		return authState("callback_unavailable")
	}
	port := listener.Addr().(*net.TCPAddr).Port
	host := net.JoinHostPort("localhost", strconv.Itoa(port))
	redirect := "http://" + host + oauthCallback
	if record.ClientID == "" {
		record.ClientID, err = m.provider.register(ctx, redirect)
		if err != nil || ctx.Err() != nil {
			_ = listener.Close()
			return authState("registration_failed")
		}
		record.RedirectPort = port
		if err := m.writeCredential(record); err != nil {
			_ = listener.Close()
			return authState("storage_error")
		}
	}
	flow := &oauthFlow{id: oauthNonce(), state: oauthNonce(), verifier: oauthNonce(), redirect: redirect, listener: listener}
	if ctx.Err() != nil {
		_ = listener.Close()
		return authState("login_inactive")
	}
	// The published flow outlives the begin request and is canceled by flow ID.
	flow.ctx, flow.cancel = context.WithTimeout(m.ctx, oauthLoginWindow)
	flow.result = authState("waiting")
	m.flow = flow
	m.serveCallback(listener, host, flow, record.ClientID)
	query := url.Values{
		"client_id": {record.ClientID}, "redirect_uri": {redirect}, "response_type": {"code"},
		"scope": {oauthScope}, "state": {flow.state}, "code_challenge": {oauthDigest(flow.verifier)},
		"code_challenge_method": {"S256"},
	}
	return TodoistAuthStatus{State: "waiting", Flow: flow.id, Callback: host,
		Authorize: m.provider.authorization + "?" + query.Encode()}
}

func (m *todoistAuth) serveCallback(listener net.Listener, host string, f *oauthFlow, clientID string) {
	server := &http.Server{
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 3 * time.Second, WriteTimeout: 2*oauthTimeout + time.Second,
		IdleTimeout: time.Second, MaxHeaderBytes: 8192,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m.callback(w, r, host, f, clientID)
		}),
	}
	// OAuth callbacks are one-shot. An accepted HTTP socket from an old
	// flow can outlive its listener while the next flow binds the same port.
	server.SetKeepAlivesEnabled(false)
	m.workers.Go(func() {
		stop := context.AfterFunc(f.ctx, func() { _ = listener.Close() })
		defer stop()
		_ = server.Serve(listener)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if server.Shutdown(ctx) != nil {
			_ = server.Close()
		}
	})
}

func (m *todoistAuth) callback(w http.ResponseWriter, r *http.Request, host string, f *oauthFlow, clientID string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	query, err := url.ParseQuery(r.URL.RawQuery)
	code, rejected := query["code"], query["error"]
	state := query["state"]
	if r.Method != http.MethodGet || r.Host != host || r.URL.EscapedPath() != oauthCallback ||
		err != nil || len(r.URL.RawQuery) > 8192 || len(state) != 1 || subtle.ConstantTimeCompare([]byte(state[0]), []byte(f.state)) != 1 ||
		!(len(code) == 1 && len(rejected) == 0 && validOAuthSecret(code[0]) ||
			len(code) == 0 && len(rejected) == 1 && validOAuthSecret(rejected[0])) {
		http.Error(w, "Invalid Shipit authorization callback.", http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	if m.flow != f || f.claimed || f.ctx.Err() != nil {
		m.mu.Unlock()
		http.Error(w, "This Shipit authorization is no longer available.", http.StatusConflict)
		return
	}
	f.claimed = true
	m.mu.Unlock()

	result := authState("denied")
	var token oauthToken
	var account todoist.ResourceID
	started := m.now().UTC()
	if len(code) == 1 {
		result, token, account = m.exchangeCode(f, clientID, code[0])
	}
	m.mu.Lock()
	if m.flow == f && f.ctx.Err() == nil {
		if account != "" {
			result = m.finishLogin(clientID, token, account, started.Add(time.Duration(token.Seconds)*time.Second))
		}
		f.result = result
	}
	m.mu.Unlock()
	_, _ = io.WriteString(w, "Return to Shipit to check the authorization result.\n")
}

func (m *todoistAuth) exchangeCode(f *oauthFlow, clientID, code string) (TodoistAuthStatus, oauthToken, todoist.ResourceID) {
	ctx, cancel := context.WithTimeout(f.ctx, 2*oauthTimeout)
	defer cancel()
	form := url.Values{"client_id": {clientID}, "grant_type": {"authorization_code"}, "code": {code},
		"code_verifier": {f.verifier}, "redirect_uri": {f.redirect}}
	token, err := m.provider.token(ctx, form)
	if err != nil {
		return authState("exchange_failed"), oauthToken{}, ""
	}
	account, err := m.provider.prove(ctx, token)
	if err != nil {
		return authState("account_unverified"), oauthToken{}, ""
	}
	return TodoistAuthStatus{}, token, account
}

func (m *todoistAuth) finishLogin(clientID string, token oauthToken, account todoist.ResourceID, expires time.Time) TodoistAuthStatus {
	record, err := m.readCredential()
	if err != nil || record.ClientID != clientID {
		return authState("storage_error")
	}
	if record.Account != "" && record.Account != account {
		return authState("account_mismatch")
	}
	record.Account, record.Mode, record.Token = account, "oauth", token
	record.Expires = expires
	if m.replaceCredential(record) != nil {
		return authState("storage_error")
	}
	return m.provenStatus(record)
}

func (m *todoistAuth) flowStatus(id string, cancel bool) TodoistAuthStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.flow == nil || m.flow.id != id {
		return authState("login_inactive")
	}
	if m.flow.result.State == "waiting" && (cancel || m.flow.ctx.Err() != nil) {
		m.flow.stop()
		m.flow.result = authState("login_inactive")
	}
	return m.flow.result
}

func (m *todoistAuth) disconnect() TodoistAuthStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.available {
		return authState("unavailable")
	}
	record, err := m.readCredential()
	if err != nil || m.replaceCredential(oauthCredential{ClientID: record.ClientID, RedirectPort: record.RedirectPort}) != nil {
		return authState("storage_error")
	}
	if m.flow != nil {
		m.flow.stop()
		m.flow = nil
	}
	return authState("disconnected")
}

func (m *todoistAuth) replaceCredential(record oauthCredential) error {
	err := m.writeCredential(record)
	if err == nil || errors.Is(err, errOAuthDurability) {
		m.revoke()
		m.lease, m.revoke = context.WithCancel(m.ctx)
		m.storageUncertain = err != nil
	}
	return err
}

func (c oauthCredential) status(state string) TodoistAuthStatus {
	scopes := c.Token.scopes()
	return TodoistAuthStatus{State: state, Mode: c.Mode, Account: c.Account, Scopes: scopes, Expires: c.Expires,
		Writable: state == "connected" && (c.Mode == "personal_token" || slices.Contains(scopes, oauthScope))}
}

func (m *todoistAuth) usePersonalToken(ctx context.Context) TodoistAuthStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.available || m.provider.apiOrigin != "" {
		return authState("unavailable")
	}
	record, err := m.readCredential()
	if err != nil {
		return authState("storage_error")
	}
	if record.Mode != "" && record.Mode != "personal_token" {
		return authState("disconnect_first")
	}
	client, err := m.personalClient(m.configFile, "")
	if err != nil {
		return authState("personal_token_unavailable")
	}
	account, err := client.Account(ctx)
	if err != nil {
		return authState("account_unverified")
	}
	if record.Account != "" && account != record.Account {
		return authState("account_mismatch")
	}
	record.Mode, record.Account = "personal_token", account
	if m.replaceCredential(record) != nil {
		return authState("storage_error")
	}
	return record.status("connected")
}

func (m *todoistAuth) status(ctx context.Context) TodoistAuthStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.available {
		return authState("unavailable")
	}
	record, err := m.readCredential()
	if err != nil {
		return authState("storage_error")
	}
	if m.storageUncertain {
		return authState("storage_error")
	}
	if record.Mode == "" {
		return authState("disconnected")
	}
	record, client, err := m.credentialClient(ctx, record)
	if err != nil {
		return record.status("reconnect_required")
	}
	account, err := client.Account(ctx)
	var status *todoist.HTTPError
	switch {
	case errors.As(err, &status) && status.Status == http.StatusUnauthorized:
		return record.status("reconnect_required")
	case err != nil:
		return record.status("account_unverified")
	case account != record.Account:
		return record.status("account_mismatch")
	default:
		return m.provenStatus(record)
	}
}

func (m *todoistAuth) provenStatus(record oauthCredential) TodoistAuthStatus {
	if record.Mode == "oauth" && !m.now().Before(record.Expires) {
		return record.status("account_unverified")
	}
	return record.status("connected")
}

func (m *todoistAuth) credentialClient(ctx context.Context, record oauthCredential) (oauthCredential, *todoist.Client, error) {
	switch record.Mode {
	case "oauth":
		if !m.now().Before(record.Expires.Add(-10 * time.Second)) {
			var err error
			record, err = m.refresh(ctx, record)
			if err != nil {
				return record, nil, err
			}
		}
		client, err := todoist.NewClient(record.Token.Access, m.provider.apiOrigin)
		return record, client, err
	case "personal_token":
		client, err := m.personalClient(m.configFile, "")
		return record, client, err
	default:
		return record, nil, todoist.ErrCredential
	}
}

func (m *todoistAuth) refresh(ctx context.Context, current oauthCredential) (oauthCredential, error) {
	if err := ctx.Err(); err != nil {
		return current, err
	}
	reconnect := oauthCredential{ClientID: current.ClientID, RedirectPort: current.RedirectPort, Account: current.Account, Mode: "reconnect_required"}
	if m.replaceCredential(reconnect) != nil {
		return current, todoist.ErrCredential
	}
	started := m.now().UTC()
	form := url.Values{"client_id": {current.ClientID}, "grant_type": {"refresh_token"}, "refresh_token": {current.Token.Refresh}}
	token, err := m.provider.token(ctx, form)
	if err != nil || token.Refresh == current.Token.Refresh {
		return reconnect, todoist.ErrCredential
	}
	for _, scope := range token.scopes() {
		if !slices.Contains(current.Token.scopes(), scope) && !(scope == oauthReadScope && slices.Contains(current.Token.scopes(), oauthScope)) {
			return reconnect, todoist.ErrCredential
		}
	}
	account, err := m.provider.prove(ctx, token)
	if err != nil || account != current.Account {
		return reconnect, todoist.ErrCredential
	}
	current.Token, current.Expires = token, started.Add(time.Duration(token.Seconds)*time.Second)
	if m.replaceCredential(current) != nil {
		return reconnect, todoist.ErrCredential
	}
	return current, nil
}

func (m *todoistAuth) trackingClient(ctx context.Context, origin string) (*todoist.Client, error) {
	if origin != "" && origin != m.provider.apiOrigin {
		return todoistClient(m.configFile, origin)
	}
	if !m.available || origin != m.provider.apiOrigin {
		return nil, todoist.ErrCredential
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, err := m.readCredential()
	if err != nil || m.storageUncertain {
		return nil, todoist.ErrCredential
	}
	record, client, err := m.credentialClient(ctx, record)
	if err != nil {
		return nil, err
	}
	if record.Mode == "oauth" && !slices.Contains(record.Token.scopes(), oauthScope) {
		return nil, todoist.ErrCredential
	}
	return client.Fenced(m.lease, record.Account, record.Expires, m.now), nil
}

func validOAuthFlowID(id string) bool {
	return len(id) == 43 && !strings.ContainsAny(id, " /=+\\\r\n")
}
