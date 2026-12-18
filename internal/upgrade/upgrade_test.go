package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const repo = "example-owner/shipit"

const installer = "#!/bin/sh\necho fixture installer\n"

func token(string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return "fixture-token", nil }
}

// fakeGitHub serves release metadata from documents and redirects the asset
// download to a separate storage server.
func fakeGitHub(t *testing.T, documents map[string]any) Source {
	t.Helper()
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("storage received credentials")
		}
		_, _ = w.Write([]byte(installer))
	}))
	t.Cleanup(storage.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" || r.Header.Get("X-GitHub-Api-Version") == "" {
			t.Errorf("request headers = %v", r.Header)
		}
		if r.URL.Path == "/repos/"+repo+"/releases/assets/12" {
			http.Redirect(w, r, storage.URL+"/object", http.StatusFound)
			return
		}
		doc, ok := documents[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if raw, ok := doc.(string); ok {
			_, _ = w.Write([]byte(raw))
			return
		}
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(api.Close)
	source, err := NewSource(repo, func(name string) string {
		return map[string]string{APIOverrideEnv: api.URL}[name]
	})
	if err != nil {
		t.Fatal(err)
	}
	source.Token = token("")
	return source
}

func release(tag string, assets ...any) map[string]any {
	return map[string]any{"tag_name": tag, "assets": assets}
}

func asset(id int, name string) map[string]any { return map[string]any{"id": id, "name": name} }

func TestValidationAndCompare(t *testing.T) {
	if !ValidTag("v1.2.3") || ValidTag("1.2.3") || ValidTag("v1.2") || ValidTag("v01.2.3") || ValidTag("v1.2.3-rc1") {
		t.Error("ValidTag")
	}
	if !ValidRepo("owner/name") || ValidRepo("owner") || ValidRepo("a/b/c") || ValidRepo("own er/name") {
		t.Error("ValidRepo")
	}
	for _, tt := range []struct {
		a, b  string
		order int
		ok    bool
	}{
		{"1.2.3", "v1.2.3", 0, true},
		{"1.2.3", "v1.10.0", -1, true},
		{"v2.0.0", "1.99.99", 1, true},
		{"1.2.4", "1.2.3", 1, true},
		{"0.1.0-dev", "v1.2.3", 0, false},
		{"1.2.3", "latest", 0, false},
		{"99999999999999999999999.0.0", "1.0.0", 0, false},
	} {
		order, ok := Compare(tt.a, tt.b)
		if order != tt.order || ok != tt.ok {
			t.Errorf("Compare(%q, %q) = %d, %v", tt.a, tt.b, order, ok)
		}
	}
	if (Release{Tag: "v1.2.3"}).Version() != "1.2.3" {
		t.Error("Version")
	}
}

func TestNewSource(t *testing.T) {
	source, err := NewSource(repo, func(string) string { return "" })
	if err != nil || source.API != DefaultAPI || source.Repo != repo || source.HTTP == nil || source.Token == nil {
		t.Fatalf("default source = %#v, %v", source, err)
	}
	for _, override := range []string{"https://example.com", "http://localhost:1", "http://127.0.0.1:1/path", "http://127.0.0.1"} {
		if _, err := NewSource(repo, func(string) string { return override }); !errors.Is(err, ErrAPIOverride) {
			t.Errorf("override %q = %v", override, err)
		}
	}
	// No gh on PATH: the environment's token is used.
	t.Setenv("PATH", t.TempDir())
	source, err = NewSource(repo, func(name string) string {
		return map[string]string{"GH_TOKEN": "env-token", APIOverrideEnv: "http://127.0.0.1:9"}[name]
	})
	if err != nil || source.API != "http://127.0.0.1:9" {
		t.Fatalf("override source = %#v, %v", source, err)
	}
	if got, err := source.Token(t.Context()); got != "env-token" || err != nil {
		t.Errorf("token = %q, %v", got, err)
	}
}

func TestDropCredentials(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	req.Header.Set("Authorization", "Bearer secret")
	if err := dropCredentials(req, make([]*http.Request, 1)); err != nil || req.Header.Get("Authorization") != "" {
		t.Errorf("redirect kept credentials: %v", err)
	}
	if err := dropCredentials(req, make([]*http.Request, 5)); err == nil {
		t.Error("unbounded redirects")
	}
}

func TestEnvironmentToken(t *testing.T) {
	ghOK := func(context.Context) (string, error) { return "gh-token", nil }
	ghEmpty := func(context.Context) (string, error) { return "", nil }
	ghMissing := func(context.Context) (string, error) { return "", errors.New("missing") }
	env := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	for _, tt := range []struct {
		gh   func(context.Context) (string, error)
		env  map[string]string
		want string
	}{
		{ghOK, map[string]string{"GITHUB_TOKEN": "github"}, "gh-token"},
		{ghEmpty, map[string]string{"GITHUB_TOKEN": " github \n", "GH_TOKEN": "gh"}, "github"},
		{ghMissing, map[string]string{"GITHUB_TOKEN": " ", "GH_TOKEN": "gh"}, "gh"},
	} {
		if got, err := EnvironmentToken(t.Context(), env(tt.env), tt.gh); got != tt.want || err != nil {
			t.Errorf("token = %q, %v, want %q", got, err, tt.want)
		}
	}
	if _, err := EnvironmentToken(t.Context(), env(nil), ghMissing); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("no credentials = %v", err)
	}
}

func TestGHToken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	gh := filepath.Join(dir, "gh")
	write := func(script string) {
		t.Helper()
		if err := os.WriteFile(gh, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write(`[ "$*" = "auth token --hostname github.com" ] || exit 9; printf 'gh-secret\n'`)
	if got, err := GHToken(t.Context()); got != "gh-secret" || err != nil {
		t.Errorf("gh token = %q, %v", got, err)
	}
	write("exit 1\n")
	if _, err := GHToken(t.Context()); err == nil {
		t.Error("unauthenticated gh returned a token")
	}
	write("head -c 5000 /dev/zero | tr '\\0' a\n")
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	if _, err := GHToken(t.Context()); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("oversized gh token = %v", err)
	}
}

func TestFindAndDownload(t *testing.T) {
	source := fakeGitHub(t, map[string]any{
		"/repos/" + repo + "/releases/latest":      release("v1.2.3", asset(11, "shipit-linux-amd64"), asset(12, InstallerAsset)),
		"/repos/" + repo + "/releases/tags/v1.1.0": release("v1.1.0", asset(12, InstallerAsset)),
	})
	latest, err := source.Find(t.Context(), "")
	if err != nil || latest.Tag != "v1.2.3" || latest.installer != 12 {
		t.Fatalf("latest = %#v, %v", latest, err)
	}
	pinned, err := source.Find(t.Context(), "v1.1.0")
	if err != nil || pinned.Tag != "v1.1.0" {
		t.Fatalf("pinned = %#v, %v", pinned, err)
	}
	dir := t.TempDir()
	path, err := source.DownloadInstaller(t.Context(), latest, dir)
	if err != nil || path != filepath.Join(dir, InstallerAsset) {
		t.Fatalf("download = %q, %v", path, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("installer mode = %v, %v", info, err)
	}
	if data, _ := os.ReadFile(path); string(data) != installer {
		t.Fatalf("installer = %q", data)
	}
	if _, err := source.DownloadInstaller(t.Context(), latest, filepath.Join(dir, "missing")); err == nil {
		t.Error("download into a missing directory succeeded")
	}
	if _, err := source.DownloadInstaller(t.Context(), Release{Tag: "v1.2.3"}, dir); !errors.Is(err, ErrInvalidRelease) {
		t.Errorf("download without asset = %v", err)
	}
}

func TestFindRefusesInvalidReleases(t *testing.T) {
	latest := "/repos/" + repo + "/releases/latest"
	for name, tt := range map[string]struct {
		doc  any
		tag  string
		want error
	}{
		"missing":           {want: ErrNoRelease},
		"bad JSON":          {doc: "{", want: ErrInvalidRelease},
		"bad tag":           {doc: release("v1.2", asset(12, InstallerAsset)), want: ErrInvalidRelease},
		"draft":             {doc: map[string]any{"tag_name": "v1.2.3", "draft": true, "assets": []any{asset(12, InstallerAsset)}}, want: ErrNoRelease},
		"no installer":      {doc: release("v1.2.3", asset(11, "shipit-linux-amd64")), want: ErrInvalidRelease},
		"two installers":    {doc: release("v1.2.3", asset(12, InstallerAsset), asset(13, InstallerAsset)), want: ErrInvalidRelease},
		"invalid asset ID":  {doc: release("v1.2.3", asset(0, InstallerAsset)), want: ErrInvalidRelease},
		"oversized":         {doc: strings.Repeat(" ", maxMetadata+1), want: ErrInvalidRelease},
		"invalid requested": {tag: "1.2.3", want: ErrInvalidRelease},
	} {
		t.Run(name, func(t *testing.T) {
			documents := map[string]any{}
			if tt.doc != nil {
				documents[latest] = tt.doc
			}
			if _, err := fakeGitHub(t, documents).Find(t.Context(), tt.tag); !errors.Is(err, tt.want) {
				t.Errorf("Find = %v, want %v", err, tt.want)
			}
		})
	}
	mismatch := fakeGitHub(t, map[string]any{"/repos/" + repo + "/releases/tags/v1.1.0": release("v1.2.3", asset(12, InstallerAsset))})
	if _, err := mismatch.Find(t.Context(), "v1.1.0"); !errors.Is(err, ErrInvalidRelease) {
		t.Errorf("mismatched tag = %v", err)
	}
	invalidRepo := fakeGitHub(t, nil)
	invalidRepo.Repo = "not a repo"
	if _, err := invalidRepo.Find(t.Context(), ""); !errors.Is(err, ErrInvalidRelease) {
		t.Errorf("invalid repository = %v", err)
	}
}

func TestDownloadRefusesUnexpectedInstaller(t *testing.T) {
	for name, body := range map[string]string{"empty": "", "not sh": "#!/bin/bash\n", "oversized": "#!/bin/sh\n" + strings.Repeat("a", maxInstaller)} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
			defer server.Close()
			source := Source{Repo: repo, API: server.URL, HTTP: server.Client(), Token: token("")}
			if _, err := source.DownloadInstaller(t.Context(), Release{Tag: "v1.2.3", installer: 12}, t.TempDir()); !errors.Is(err, ErrInvalidRelease) {
				t.Errorf("download = %v", err)
			}
		})
	}
}

func TestGetFailures(t *testing.T) {
	status := func(code int) Source {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
		t.Cleanup(server.Close)
		return Source{Repo: repo, API: server.URL, HTTP: server.Client(), Token: token("")}
	}
	for code, want := range map[int]error{
		http.StatusUnauthorized:        ErrUnauthorized,
		http.StatusForbidden:           ErrUnauthorized,
		http.StatusNotFound:            ErrNoRelease,
		http.StatusInternalServerError: ErrUnavailable,
	} {
		if _, err := status(code).Find(t.Context(), ""); !errors.Is(err, want) {
			t.Errorf("status %d = %v, want %v", code, err, want)
		}
	}

	noToken := status(http.StatusOK)
	noToken.Token = func(context.Context) (string, error) { return "", errors.New("none") }
	if _, err := noToken.Find(t.Context(), ""); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("no token = %v", err)
	}

	badURL := status(http.StatusOK)
	badURL.API = "http://127.0.0.1:1\x7f"
	if _, err := badURL.Find(t.Context(), ""); !errors.Is(err, ErrUnavailable) {
		t.Errorf("bad URL = %v", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := Source{Repo: repo, API: "http://" + listener.Addr().String(), HTTP: &http.Client{}, Token: token("")}
	_ = listener.Close()
	if _, err := closed.Find(t.Context(), ""); !errors.Is(err, ErrUnavailable) {
		t.Errorf("closed server = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := closed.Find(ctx, ""); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled = %v", err)
	}

	truncated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("{"))
	}))
	defer truncated.Close()
	broken := Source{Repo: repo, API: truncated.URL, HTTP: truncated.Client(), Token: token("")}
	if _, err := broken.Find(t.Context(), ""); !errors.Is(err, ErrUnavailable) {
		t.Errorf("truncated body = %v", err)
	}
}
