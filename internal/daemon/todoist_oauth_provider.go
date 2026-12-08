package daemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/tracking/todoist"
)

const (
	oauthScope       = "data:read_write"
	oauthReadScope   = "data:read"
	oauthCallback    = "/shipit/todoist/callback"
	oauthListen      = "127.0.0.1:48732"
	oauthTimeout     = 6 * time.Second
	oauthLoginWindow = 3 * time.Minute
	oauthMaxResponse = 16 << 10
)

var errOAuthProvider = errors.New("Todoist authorization provider failed")

type oauthProvider struct {
	authorization, registration, exchange string
	apiOrigin                             string
}

func todoistOAuthProvider(fixture string) (oauthProvider, bool) {
	if fixture == "" {
		return oauthProvider{
			authorization: "https://app.todoist.com/oauth/authorize",
			registration:  "https://api.todoist.com/oauth/register",
			exchange:      "https://api.todoist.com/oauth/access_token",
		}, true
	}
	// Keep test endpoint selection outside configuration and accept literal
	// loopback only. A fixture never receives production credentials.
	u, err := url.Parse(fixture)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || !net.ParseIP(u.Hostname()).IsLoopback() || u.Port() == "" || u.String() != fixture {
		return oauthProvider{}, false
	}
	return oauthProvider{
		authorization: fixture + "/oauth/authorize",
		registration:  fixture + "/oauth/register",
		exchange:      fixture + "/oauth/access_token",
		apiOrigin:     fixture,
	}, true
}

func oauthNonce() string {
	entropy := make([]byte, 32)
	_, _ = rand.Read(entropy)
	return base64.RawURLEncoding.EncodeToString(entropy)
}

func oauthDigest(raw string) string {
	digest := sha256.Sum256([]byte(raw))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

func oauthPOST(ctx context.Context, endpoint, mediaType, payload string, wantStatus int, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(payload))
	if err != nil {
		return errOAuthProvider
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", mediaType)
	req.Header.Set("Accept", "application/json")
	client := http.Client{
		Timeout: oauthTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	reply, err := client.Do(req)
	if err != nil {
		return errOAuthProvider
	}
	defer reply.Body.Close()
	if reply.StatusCode != wantStatus {
		return errOAuthProvider
	}
	raw, err := io.ReadAll(io.LimitReader(reply.Body, oauthMaxResponse+1))
	if err != nil || len(raw) > oauthMaxResponse || json.Unmarshal(raw, result) != nil {
		return errOAuthProvider
	}
	return nil
}

func (p oauthProvider) register(ctx context.Context, redirect string) (string, error) {
	payload, _ := json.Marshal(struct {
		Name      string   `json:"client_name"`
		Method    string   `json:"token_endpoint_auth_method"`
		Redirects []string `json:"redirect_uris"`
		Grants    []string `json:"grant_types"`
		Responses []string `json:"response_types"`
		Scope     string   `json:"scope"`
	}{"Shipit", "none", []string{redirect}, []string{"authorization_code", "refresh_token"}, []string{"code"}, oauthScope})
	var result struct {
		ClientID  string   `json:"client_id"`
		Method    string   `json:"token_endpoint_auth_method"`
		Redirects []string `json:"redirect_uris"`
		Secret    string   `json:"client_secret"`
	}
	err := oauthPOST(ctx, p.registration, "application/json", string(payload), http.StatusCreated, &result)
	if err != nil || !validOAuthClientID(result.ClientID) || result.Method != "none" ||
		result.Secret != "" || !slices.Equal(result.Redirects, []string{redirect}) {
		return "", errOAuthProvider
	}
	return result.ClientID, nil
}

type oauthToken struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Type    string `json:"token_type"`
	Seconds int64  `json:"expires_in"`
	Scope   string `json:"scope"`
}

func (t oauthToken) valid() bool {
	if !validOAuthSecret(t.Access) || !validOAuthSecret(t.Refresh) || t.Access == t.Refresh ||
		!strings.EqualFold(t.Type, "Bearer") || t.Seconds <= 0 || t.Seconds > int64((24*time.Hour)/time.Second) {
		return false
	}
	scopes := t.scopes()
	return len(scopes) == 1 && (scopes[0] == oauthScope || scopes[0] == oauthReadScope) ||
		len(scopes) == 2 && slices.Contains(scopes, oauthReadScope) && slices.Contains(scopes, oauthScope)
}

func validOAuthSecret(value string) bool {
	return value != "" && len(value) <= 4096 && !strings.ContainsFunc(value, func(r rune) bool { return r <= ' ' || r >= 127 })
}

func (t oauthToken) scopes() []string {
	return strings.Fields(t.Scope)
}

func (p oauthProvider) token(ctx context.Context, form url.Values) (oauthToken, error) {
	var token oauthToken
	if oauthPOST(ctx, p.exchange, "application/x-www-form-urlencoded", form.Encode(), http.StatusOK, &token) != nil || !token.valid() {
		return oauthToken{}, errOAuthProvider
	}
	return token, nil
}

func (p oauthProvider) prove(ctx context.Context, token oauthToken) (todoist.ResourceID, error) {
	client, err := todoist.NewClient(token.Access, p.apiOrigin)
	if err != nil {
		return "", errOAuthProvider
	}
	return client.Account(ctx)
}
