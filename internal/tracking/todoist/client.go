// Package todoist implements Todoist API v1 operations for Shipit's internal
// tracking. The daemon's local transactions remain the workflow authority.
package todoist

import (
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	apiOrigin      = "https://api.todoist.com"
	apiPath        = "/api/v1/"
	requestTimeout = 15 * time.Second
	listTimeout    = 45 * time.Second
	maxResponse    = 2 << 20
	maxListBytes   = 16 << 20
	maxPages       = 100
	pageSize       = 50
)

var (
	ErrInvalid   = errors.New("invalid Todoist input")
	ErrProtocol  = errors.New("invalid Todoist response")
	ErrTransport = errors.New("Todoist transport failed")
	ErrLimit     = errors.New("Todoist response exceeded a client limit")
)

// ResourceID is the original provider identifier. It is never converted into a
// number or into a Shipit local ID.
type ResourceID string

func (id ResourceID) valid() bool {
	value := string(id)
	return value != "" && value != "." && value != ".." &&
		utf8.ValidString(value) && !strings.HasPrefix(value, "tmp-") &&
		strings.TrimSpace(value) == value && strings.IndexFunc(value, unicode.IsControl) < 0
}

// HTTPError contains only safe, structured parts of a provider HTTP failure.
type HTTPError struct {
	Status     int
	RetryAfter time.Duration
	RetryAt    time.Time
}

func (e *HTTPError) Error() string { return fmt.Sprintf("Todoist HTTP status %d", e.Status) }

// Client is safe for concurrent requests and never follows redirects.
type Client struct {
	origin          url.URL
	http            http.Client
	authorize       func(*http.Request)
	authKey         [sha256.Size]byte
	lease           context.Context
	expectedAccount ResourceID
	expires         time.Time
	now             func() time.Time
}

// NewClient uses Todoist's API origin when origin is empty. An explicit origin
// is trusted to receive the token and must use HTTPS or loopback HTTP.
func NewClient(token, origin string) (*Client, error) {
	if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r >= 127 }) {
		return nil, ErrInvalid
	}
	if origin == "" {
		origin = apiOrigin
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.EscapedPath() != "/") {
		return nil, ErrInvalid
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, ErrInvalid
	}
	return &Client{
		origin: *u,
		http: http.Client{
			Timeout:       requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		authKey:   sha256.Sum256([]byte(token)),
		authorize: func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) },
	}, nil
}

// Fenced limits a verified credential to its daemon-owned authorization lease.
func (c *Client) Fenced(lease context.Context, account ResourceID, expires time.Time, now func() time.Time) *Client {
	copy := *c
	copy.lease, copy.expectedAccount, copy.expires, copy.now = lease, account, expires, now
	return &copy
}

func (c *Client) request(ctx context.Context, method, endpoint string, id ResourceID, query url.Values, body string) ([]byte, error) {
	if c.lease != nil {
		if c.lease.Err() != nil || !c.expires.IsZero() && !c.now().Before(c.expires) {
			return nil, ErrCredential
		}
		current, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(c.lease, cancel)
		defer func() {
			stop()
			cancel()
		}()
		ctx = current
	}
	u := c.origin
	u.Path = apiPath + endpoint
	if id != "" {
		u.RawPath = u.Path + "/" + url.PathEscape(string(id))
		u.Path += "/" + string(id)
	}
	u.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, method, u.String(), strings.NewReader(body))
	if err != nil {
		return nil, ErrInvalid
	}
	c.authorize(req)
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		// Prohibit transparent replay of a submitted mutation.
		req.GetBody = nil
	}

	res, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrTransport
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, responseError(res)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrTransport
	}
	if len(data) > maxResponse {
		return nil, ErrLimit
	}
	return data, nil
}

func responseError(res *http.Response) *HTTPError {
	result := &HTTPError{Status: res.StatusCode}
	value := res.Header.Get("Retry-After")
	if seconds, err := strconv.ParseUint(value, 10, 31); err == nil {
		result.RetryAfter = time.Duration(seconds) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		result.RetryAt = at
	} else {
		// Sync can supply a delay in its JSON error envelope.
		data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
		var response syncError
		if err == nil && len(data) <= maxResponse && json.Unmarshal(data, &response) == nil {
			result.RetryAfter = response.delay()
		}
	}
	return result
}

type resource interface {
	identity() ResourceID
	valid() bool
}

func fetch[T resource](ctx context.Context, c *Client, endpoint string, id ResourceID) (T, error) {
	var zero, result T
	if !id.valid() {
		return zero, ErrInvalid
	}
	data, err := c.request(ctx, http.MethodGet, endpoint, id, nil, "")
	if err != nil {
		return zero, err
	}
	if json.Unmarshal(data, &result) != nil || !result.valid() || result.identity() != id {
		return zero, ErrProtocol
	}
	return result, nil
}

func list[T resource](ctx context.Context, c *Client, endpoint string, query url.Values, scope func(T) bool) ([]T, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	query.Set("limit", strconv.Itoa(pageSize))
	cursors := make(map[string]bool)
	ids := make(map[ResourceID]bool)
	results := []T{}
	total := 0
	for range maxPages {
		data, err := c.request(ctx, http.MethodGet, endpoint, "", query, "")
		if err != nil {
			return nil, err
		}
		total += len(data)
		if total > maxListBytes {
			return nil, ErrLimit
		}
		var page struct {
			Results []T            `json:"results"`
			Cursor  jsontext.Value `json:"next_cursor"`
		}
		if json.Unmarshal(data, &page) != nil || page.Results == nil || len(page.Results) > pageSize {
			return nil, ErrProtocol
		}
		for _, item := range page.Results {
			id := item.identity()
			if !item.valid() || !scope(item) || ids[id] {
				return nil, ErrProtocol
			}
			ids[id] = true
		}
		results = append(results, page.Results...)
		if string(page.Cursor) == "null" {
			return results, nil
		}
		var cursor string
		if json.Unmarshal(page.Cursor, &cursor) != nil || cursor == "" || cursors[cursor] {
			return nil, ErrProtocol
		}
		cursors[cursor] = true
		query.Set("cursor", cursor)
	}
	return nil, ErrLimit
}
