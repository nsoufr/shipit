// Package upgrade finds a Shipit GitHub release and downloads its installer.
//
// The release's own install.sh performs the upgrade: it verifies the
// executable against SHA256SUMS and RELEASE.txt, snapshots the installation,
// replaces the executable atomically and stops a running daemon first. This
// package only reads release metadata and fetches that installer, with the
// user's own GitHub access: an authenticated gh, else GITHUB_TOKEN or GH_TOKEN.
package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultRepo is the repository whose releases Shipit installs from.
	DefaultRepo = "nsoufr/shipit"
	// DefaultAPI is the GitHub REST API.
	DefaultAPI = "https://api.github.com"
	// APIOverrideEnv names a loopback fake of the GitHub API for tests only.
	// The release installer reads the same variable.
	APIOverrideEnv = "SHIPIT_INSTALL_API_URL"
	// InstallerAsset is the release asset that performs the upgrade.
	InstallerAsset = "install.sh"

	maxMetadata  = 1 << 20
	maxInstaller = 1 << 20
	maxToken     = 4 << 10
)

var (
	// ErrNoCredentials means neither gh nor a token can read the repository.
	ErrNoCredentials = errors.New("upgrade: no GitHub credentials")
	// ErrUnauthorized means GitHub refused the credentials for the repository.
	ErrUnauthorized = errors.New("upgrade: GitHub refused the credentials")
	// ErrNoRelease means the requested or latest published release does not exist.
	ErrNoRelease = errors.New("upgrade: release not found")
	// ErrInvalidRelease means the release metadata or its installer is unusable.
	ErrInvalidRelease = errors.New("upgrade: invalid release")
	// ErrUnavailable means GitHub could not be reached or answered unexpectedly.
	ErrUnavailable = errors.New("upgrade: GitHub unavailable")
	// ErrAPIOverride means the test override names something other than loopback.
	ErrAPIOverride = errors.New("upgrade: " + APIOverrideEnv + " may only name a loopback test server")

	tagPattern      = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	repoPattern     = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	loopbackPattern = regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]+$`)
)

// ValidTag reports whether tag has the release form vX.Y.Z.
func ValidTag(tag string) bool { return tagPattern.MatchString(tag) }

// ValidRepo reports whether repo has the form OWNER/NAME.
func ValidRepo(repo string) bool { return repoPattern.MatchString(repo) }

// Compare orders two release versions written X.Y.Z or vX.Y.Z. It returns
// ok=false when either is not a release version, such as a development build.
func Compare(a, b string) (order int, ok bool) {
	pa, okA := parse(a)
	pb, okB := parse(b)
	if !okA || !okB {
		return 0, false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

func parse(version string) ([3]uint64, bool) {
	var parts [3]uint64
	if !strings.HasPrefix(version, "v") {
		version = "v" + version
	}
	match := tagPattern.FindStringSubmatch(version)
	if match == nil {
		return parts, false
	}
	for i := range parts {
		n, err := strconv.ParseUint(match[i+1], 10, 64)
		if err != nil {
			return parts, false
		}
		parts[i] = n
	}
	return parts, true
}

// Source reads releases of one repository.
type Source struct {
	Repo string
	// API is the GitHub REST API root, such as DefaultAPI.
	API  string
	HTTP *http.Client
	// Token returns the credential: gh's token, else GITHUB_TOKEN or GH_TOKEN.
	Token func(context.Context) (string, error)
}

// NewSource returns a Source for repo using the environment's credentials and
// the loopback API override when it is set.
func NewSource(repo string, getenv func(string) string) (Source, error) {
	api := DefaultAPI
	if override := getenv(APIOverrideEnv); override != "" {
		if !loopbackPattern.MatchString(override) {
			return Source{}, ErrAPIOverride
		}
		api = override
	}
	return Source{
		Repo: repo,
		API:  api,
		HTTP: &http.Client{Timeout: time.Minute, CheckRedirect: dropCredentials},
		Token: func(ctx context.Context) (string, error) {
			return EnvironmentToken(ctx, getenv, GHToken)
		},
	}, nil
}

// dropCredentials keeps the token on the API host: GitHub redirects asset
// downloads to signed storage URLs that need no credentials.
func dropCredentials(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	req.Header.Del("Authorization")
	return nil
}

// EnvironmentToken prefers an authenticated gh, as the installer does, then
// GITHUB_TOKEN and GH_TOKEN.
func EnvironmentToken(ctx context.Context, getenv func(string) string, gh func(context.Context) (string, error)) (string, error) {
	if token, err := gh(ctx); err == nil && token != "" {
		return token, nil
	}
	for _, name := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if token := strings.TrimSpace(getenv(name)); token != "" {
			return token, nil
		}
	}
	return "", ErrNoCredentials
}

// GHToken asks an installed, authenticated gh for its github.com token.
func GHToken(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gh", "auth", "token", "--hostname", "github.com").Output()
	if err != nil {
		return "", err
	}
	if len(out) > maxToken {
		return "", ErrNoCredentials
	}
	return strings.TrimSpace(string(out)), nil
}

// Release is a published release and its installer asset.
type Release struct {
	Tag       string
	installer int64
}

// Version returns the release version without the leading v.
func (r Release) Version() string { return strings.TrimPrefix(r.Tag, "v") }

type releaseDocument struct {
	TagName string `json:"tag_name"`
	Draft   bool   `json:"draft"`
	Assets  []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	} `json:"assets"`
}

// Find reads the latest published release, or the release tagged tag.
func (s Source) Find(ctx context.Context, tag string) (Release, error) {
	if !ValidRepo(s.Repo) || tag != "" && !ValidTag(tag) {
		return Release{}, ErrInvalidRelease
	}
	path := "/repos/" + s.Repo + "/releases/latest"
	if tag != "" {
		path = "/repos/" + s.Repo + "/releases/tags/" + url.PathEscape(tag)
	}
	body, err := s.get(ctx, path, "application/vnd.github+json", maxMetadata)
	if err != nil {
		return Release{}, err
	}
	var doc releaseDocument
	if err := json.Unmarshal(body, &doc); err != nil || !ValidTag(doc.TagName) || tag != "" && doc.TagName != tag {
		return Release{}, ErrInvalidRelease
	}
	if doc.Draft {
		return Release{}, ErrNoRelease
	}
	release := Release{Tag: doc.TagName}
	for _, asset := range doc.Assets {
		if asset.Name != InstallerAsset {
			continue
		}
		if release.installer != 0 || asset.ID <= 0 {
			return Release{}, ErrInvalidRelease
		}
		release.installer = asset.ID
	}
	if release.installer == 0 {
		return Release{}, ErrInvalidRelease
	}
	return release, nil
}

// DownloadInstaller writes the release's install.sh into dir and returns its path.
func (s Source) DownloadInstaller(ctx context.Context, release Release, dir string) (string, error) {
	if release.installer <= 0 {
		return "", ErrInvalidRelease
	}
	body, err := s.get(ctx, fmt.Sprintf("/repos/%s/releases/assets/%d", s.Repo, release.installer), "application/octet-stream", maxInstaller)
	if err != nil {
		return "", err
	}
	if len(body) == 0 || !strings.HasPrefix(string(body), "#!/bin/sh\n") {
		return "", ErrInvalidRelease
	}
	path := filepath.Join(dir, InstallerAsset)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func (s Source) get(ctx context.Context, path, accept string, limit int64) ([]byte, error) {
	token, err := s.Token(ctx)
	if err != nil {
		return nil, ErrNoCredentials
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.API+path, nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := s.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, ErrNoRelease
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, ErrUnauthorized
	case resp.StatusCode != http.StatusOK:
		return nil, ErrUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, ErrUnavailable
	}
	if int64(len(body)) > limit {
		return nil, ErrInvalidRelease
	}
	return body, nil
}
