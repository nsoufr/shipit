// Package github implements Shipit SCM primitives using GitHub REST.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/scm"
)

const (
	apiVersion      = "2026-03-10"
	requestTimeout  = 10 * time.Second
	observeTimeout  = 30 * time.Second
	maxResponseSize = 4 << 20
	maxReadSize     = 32 << 20
	maxRetryDelay   = 7 * 24 * time.Hour
)

var (
	repoComponent = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,100}$`)
	commitSHA     = regexp.MustCompile(`^[a-f0-9]{40}$`)
	bearerToken   = regexp.MustCompile(`^[a-zA-Z0-9._~+/-]+=*$`)
)

type Client struct {
	endpoint   url.URL
	credential func() string
	transport  *http.Transport
}

// New configures an explicitly trusted GitHub API endpoint. An HTTP endpoint
// requires a literal loopback address for local synthetic servers. The optional
// credential callback supplies an in-memory token and should return promptly.
func New(endpoint string, credential func() string) (*Client, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || u.RawPath != "" || strings.Contains(endpoint, "#") {
		return nil, failure(scm.InvalidInput, "endpoint")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return nil, failure(scm.InvalidInput, "endpoint")
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	if u.Path != "" && path.Clean(u.Path) != u.Path {
		return nil, failure(scm.InvalidInput, "endpoint")
	}
	return &Client{
		endpoint: *u, credential: credential,
		transport: &http.Transport{
			IdleConnTimeout:        observeTimeout,
			MaxIdleConns:           2,
			MaxResponseHeaderBytes: 64 << 10,
			ForceAttemptHTTP2:      true,
		},
	}, nil
}

func failure(kind scm.ErrorKind, operation string) *scm.Error {
	return &scm.Error{Kind: kind, Operation: operation}
}

type read struct {
	client    *Client
	ctx       context.Context
	token     string
	remaining int64
}

func (r *read) get(op, apiPath string, query url.Values, target any) (http.Header, error) {
	return r.request(op, http.MethodGet, apiPath, query, nil, http.StatusOK, target)
}

func (r *read) request(op, method, apiPath string, query url.Values, payload []byte, success int, target any) (http.Header, error) {
	u := r.client.endpoint
	u.Path = apiPath
	return r.requestURL(op, method, u, query, payload, success, target)
}

func (r *read) requestURL(op, method string, u url.URL, query url.Values, payload []byte, success int, target any) (http.Header, error) {
	u.RawQuery = query.Encode()
	ctx, cancel := context.WithTimeout(r.ctx, requestTimeout)
	defer cancel()
	req := (&http.Request{Method: method, URL: &u, Header: make(http.Header)}).WithContext(ctx)
	if payload != nil {
		// Leave GetBody unset and omit any retry/idempotency headers.
		req.Body = io.NopCloser(bytes.NewReader(payload))
		req.ContentLength = int64(len(payload))
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	}
	res, err := r.client.transport.RoundTrip(req)
	if err != nil {
		return nil, r.readFailure(op)
	}
	defer res.Body.Close()
	if res.StatusCode != success {
		rateMessage := false
		if res.StatusCode == http.StatusForbidden && res.Header.Get("X-RateLimit-Remaining") != "0" &&
			res.Header.Get("Retry-After") == "" {
			rateMessage, err = secondaryRateLimit(res.Body)
			if err != nil {
				return nil, r.readFailure(op)
			}
		}
		return nil, responseFailure(op, res.StatusCode, res.Header, time.Now(), rateMessage)
	}
	limit := min(int64(maxResponseSize), r.remaining)
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, r.readFailure(op)
	}
	size := int64(len(body))
	if size > limit {
		return nil, failure(scm.Limit, op)
	}
	r.remaining -= size
	if bytes.Equal(bytes.TrimSpace(body), []byte("null")) || json.Unmarshal(body, target) != nil {
		return nil, failure(scm.Protocol, op)
	}
	return res.Header, nil
}

func (r *read) readFailure(op string) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	return failure(scm.Transport, op)
}

func secondaryRateLimit(body io.Reader) (bool, error) {
	payload, err := io.ReadAll(io.LimitReader(body, 4096))
	var message struct {
		Text string `json:"message"`
	}
	return json.Unmarshal(payload, &message) == nil &&
		strings.Contains(strings.ToLower(message.Text), "secondary rate limit"), err
}

func responseFailure(op string, status int, headers http.Header, now time.Time, rateMessage bool) *scm.Error {
	result := &scm.Error{Kind: scm.Protocol, Operation: op, HTTPStatus: status}
	switch {
	case status == http.StatusUnauthorized:
		result.Kind = scm.Authentication
	case status == http.StatusTooManyRequests ||
		(status == http.StatusForbidden && (headers.Get("X-RateLimit-Remaining") == "0" || headers.Get("Retry-After") != "" || rateMessage)):
		result.Kind = scm.RateLimited
		result.RetryAt = retryAt(headers, now)
	case status == http.StatusForbidden:
		result.Kind = scm.Permission
	case status == http.StatusNotFound || status == http.StatusGone:
		result.Kind = scm.Unavailable
	case status >= 500:
		result.Kind = scm.Transport
	}
	return result
}

func retryAt(headers http.Header, now time.Time) *time.Time {
	value := headers.Get("Retry-After")
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 && seconds <= int64(maxRetryDelay/time.Second) {
		at := now.Add(time.Duration(seconds) * time.Second).UTC()
		return &at
	}
	at, err := http.ParseTime(value)
	if err != nil {
		reset, parseErr := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64)
		if parseErr != nil || headers.Get("X-RateLimit-Remaining") != "0" {
			return nil
		}
		at = time.Unix(reset, 0).UTC()
	}
	if at.Before(now) || at.After(now.Add(maxRetryDelay)) {
		return nil
	}
	return &at
}
