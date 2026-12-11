package config

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/project"
)

const fixtureProject = project.ID("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

func TestLoadDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing directory", "config.json")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	projectSettings, registered := cfg.Project(fixtureProject)
	assertProject(t, projectSettings, Local, 20, map[string]Route{})
	if registered || cfg.GlobalLimit() != 0 {
		t.Fatalf("registered = %v, global limit = %d; want false and unlimited", registered, cfg.GlobalLimit())
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("loading an absent configuration created its parent: %v", err)
	}
}

func TestLoadConfiguration(t *testing.T) {
	const second = project.ID("1123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	path := configFixture(t, `{
		"version": 1,
		"backend": "todoist",
		"project_concurrency": 12,
		"global_concurrency": 32,
		"roles": {
			"build": {"harness": "codex", "model": "fixture-code"},
			"qa": {"harness": "claude-code", "model": "fixture-review"}
		},
		"projects": {
			"`+string(fixtureProject)+`": {
				"backend": "local",
				"concurrency": 7,
				"roles": {
					"build": {"harness": "claude-code"},
					"investigate": {"harness": "codex", "model": "fixture-investigate"}
				}
			},
			"`+string(second)+`": {}
		}
	}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GlobalLimit() != 32 {
		t.Fatalf("global limit = %d, want 32", cfg.GlobalLimit())
	}
	override, registered := cfg.Project(fixtureProject)
	if !registered {
		t.Fatal("configured project was not registered")
	}
	assertProject(t, override, Local, 7, map[string]Route{
		"build":       {Harness: ClaudeCode},
		"qa":          {Harness: ClaudeCode, Model: "fixture-review"},
		"investigate": {Harness: Codex, Model: "fixture-investigate"},
	})
	override.Roles["qa"] = Route{Harness: Codex}
	delete(override.Roles, "build")
	for _, id := range []project.ID{second, ""} {
		effective, registered := cfg.Project(id)
		if registered != (id == second) {
			t.Fatalf("registered = %v for %q", registered, id)
		}
		assertProject(t, effective, Todoist, 12, map[string]Route{
			"build": {Harness: Codex, Model: "fixture-code"},
			"qa":    {Harness: ClaudeCode, Model: "fixture-review"},
		})
	}
	again, _ := cfg.Project(fixtureProject)
	if again.Roles["qa"].Harness != ClaudeCode || again.Roles["build"].Harness != ClaudeCode {
		t.Fatalf("mutating an effective route modified loaded configuration: %+v", again.Roles)
	}
}

func TestQuotaWarningPercent(t *testing.T) {
	for _, tc := range []struct {
		data string
		want int
	}{
		{`{"version":1}`, DefaultQuotaWarningPercent},
		{`{"version":1,"quota_warning_percent":1}`, 1},
		{`{"version":1,"quota_warning_percent":100}`, 100},
	} {
		cfg, err := Load(configFixture(t, tc.data))
		if err != nil || cfg.QuotaWarningPercent() != tc.want {
			t.Fatalf("%s: threshold %d, %v; want %d", tc.data, cfg.QuotaWarningPercent(), err, tc.want)
		}
	}
	if cfg, err := Load(filepath.Join(t.TempDir(), "config.json")); err != nil || cfg.QuotaWarningPercent() != 80 {
		t.Fatalf("default threshold %d, %v", cfg.QuotaWarningPercent(), err)
	}
}

func TestMinimalConfigurationRetainsDefaults(t *testing.T) {
	cfg, err := Load(configFixture(t, `{"version":1,"projects":{"`+string(fixtureProject)+`":{"backend":"todoist"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	effective, configured := cfg.Project(fixtureProject)
	if !configured || cfg.GlobalLimit() != 0 {
		t.Fatalf("project registered = %v, global limit = %d", configured, cfg.GlobalLimit())
	}
	assertProject(t, effective, Todoist, 20, map[string]Route{})
}

func TestRejectInvalidConfigurationWithoutEchoingInput(t *testing.T) {
	const secret = "fixture-value-do-not-echo"
	for _, tc := range []struct {
		name, data, diagnostic string
	}{
		{name: "empty document", diagnostic: "JSON"},
		{name: "incorrect type", data: `"` + secret + `"`, diagnostic: "JSON"},
		{name: "syntax error", data: `{"version":1,"` + secret, diagnostic: "JSON"},
		{name: "trailing document", data: `{"version":1} "` + secret + `"`, diagnostic: "JSON"},
		{name: "unknown key and value", data: `{"version":1,"` + secret + `":"` + secret + `"}`, diagnostic: "JSON"},
		{name: "case-altered field", data: `{"version":1,"Backend":"local"}`, diagnostic: "JSON"},
		{name: "duplicate key", data: `{"version":1,"backend":"` + secret + `","backend":"local"}`, diagnostic: "JSON"},
		{name: "invalid UTF-8", data: "{\"version\":1,\"roles\":{\"\xff\":{}}}", diagnostic: "JSON"},
		{name: "top-level null", data: `null`, diagnostic: "JSON"},
		{name: "null numeric field", data: `{"version":1,"global_concurrency":null}`, diagnostic: "JSON"},
		{name: "null project", data: `{"version":1,"projects":{"` + string(fixtureProject) + `":null}}`, diagnostic: "JSON"},
		{name: "null harness", data: `{"version":1,"roles":{"qa":{"harness":null}}}`, diagnostic: "JSON"},
		{name: "missing schema version", data: `{"backend":"local"}`, diagnostic: "version"},
		{name: "unsupported schema version", data: `{"version":42}`, diagnostic: "version"},
		{name: "unsupported backend", data: `{"version":1,"backend":"` + secret + `"}`, diagnostic: "backend"},
		{name: "zero default project limit", data: `{"version":1,"project_concurrency":0}`, diagnostic: "project_concurrency"},
		{name: "negative global limit", data: `{"version":1,"global_concurrency":-1}`, diagnostic: "global_concurrency"},
		{name: "zero quota warning", data: `{"version":1,"quota_warning_percent":0}`, diagnostic: "quota_warning_percent"},
		{name: "quota warning over 100", data: `{"version":1,"quota_warning_percent":101}`, diagnostic: "quota_warning_percent"},
		{name: "decimal quota warning", data: `{"version":1,"quota_warning_percent":79.9}`, diagnostic: "JSON"},
		{name: "decimal global limit", data: `{"version":1,"global_concurrency":1.5}`, diagnostic: "JSON"},
		{name: "blank role", data: `{"version":1,"roles":{" ":{"harness":"codex","model":"` + secret + `"}}}`, diagnostic: "role"},
		{name: "unknown harness in dynamic role", data: `{"version":1,"roles":{"` + secret + `":{"harness":"` + secret + `"}}}`, diagnostic: "harness"},
		{name: "missing harness", data: `{"version":1,"roles":{"qa":{"model":"` + secret + `"}}}`, diagnostic: "harness"},
		{name: "model with control bytes", data: `{"version":1,"roles":{"qa":{"harness":"codex","model":"` + secret + `\nvalue"}}}`, diagnostic: "model"},
		{name: "unknown route field", data: `{"version":1,"roles":{"qa":{"harness":"codex","api_key":"` + secret + `"}}}`, diagnostic: "JSON"},
		{name: "invalid project key", data: `{"version":1,"projects":{"` + secret + `":{}}}`, diagnostic: "identity"},
		{name: "invalid project backend", data: `{"version":1,"projects":{"` + string(fixtureProject) + `":{"backend":"` + secret + `"}}}`, diagnostic: "backend"},
		{name: "invalid project concurrency", data: `{"version":1,"projects":{"` + string(fixtureProject) + `":{"concurrency":0}}}`, diagnostic: "concurrency"},
		{name: "invalid project role override", data: `{"version":1,"projects":{"` + string(fixtureProject) + `":{"roles":{"qa":{"harness":"` + secret + `"}}}}}`, diagnostic: "harness"},
		{name: "unknown nested project field", data: `{"version":1,"projects":{"` + string(fixtureProject) + `":{"` + secret + `":{}}}}`, diagnostic: "JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(configFixture(t, tc.data))
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.diagnostic) || strings.Contains(err.Error(), secret) {
				t.Fatalf("invalid configuration: %v; want safe %q diagnostic", err, tc.diagnostic)
			}
		})
	}
}

func TestLoadSymlink(t *testing.T) {
	target := configFixture(t, `{"version":1,"backend":"todoist","global_concurrency":4}`)
	link := filepath.Join(t.TempDir(), "config link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(link)
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := cfg.Project(fixtureProject)
	assertProject(t, settings, Todoist, 20, map[string]Route{})
	if cfg.GlobalLimit() != 4 {
		t.Fatalf("global limit from symlink = %d, want 4", cfg.GlobalLimit())
	}
}

func TestLoadMissingFileThroughWorkingDirectorySymlink(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "linked config directory")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(link, "missing child", "config.json")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := cfg.Project("")
	assertProject(t, settings, Local, 20, map[string]Route{})
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("loading an absent configuration wrote to the linked directory: %v, %v", entries, err)
	}
}

func TestLoadRejectsDanglingAncestor(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	const marker = "fixture-secret"
	dangling := "dangling-" + marker
	if err := os.Symlink("missing-"+marker, dangling); err != nil {
		t.Fatal(err)
	}
	chain := "chain-" + marker
	if err := os.Symlink(dangling, chain); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		filepath.Join(base, dangling, "shipit", "config.json"),
		filepath.Join(chain, "missing", "shipit", "config.json"),
		dangling + "/../config.json",
	} {
		if _, err := Load(path); !errors.Is(err, ErrRead) || strings.Contains(err.Error(), marker) {
			t.Errorf("loading via a broken ancestor returned %v, want safe %v", err, ErrRead)
		}
	}
}

func TestLoadFileFailures(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "dangling-fixture-secret")
	if err := os.Symlink(filepath.Join(dir, "missing-fixture-secret"), link); err != nil {
		t.Fatal(err)
	}
	loop := filepath.Join(dir, "loop-fixture-secret")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "pipe-fixture-secret")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	socket, err := net.Listen("unix", "socket-fixture-secret")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := socket.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, path := range []string{dir, link, loop, fifo, socket.Addr().String(), configFixture(t, strings.Repeat(" ", 1<<20+1))} {
		_, err := Load(path)
		if !errors.Is(err, ErrRead) || strings.Contains(err.Error(), "fixture-secret") {
			t.Errorf("read error = %v, want safe %v", err, ErrRead)
		}
	}
}

func configFixture(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertProject(t *testing.T, got Project, backend Backend, limit int, routes map[string]Route) {
	t.Helper()
	want := Project{Backend: backend, Concurrency: limit, Roles: routes}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("effective project = %+v, want %+v", got, want)
	}
}

func TestNamedFlowValidation(t *testing.T) {
	for _, raw := range []string{
		`{"version":1,"flows":{"default":{"phases":[{"name":"done"}],"done":"done"}}}`,
		`{"version":1,"flows":{"custom":{"phases":[{"name":"done"}],"done":"missing"}}}`,
		`{"version":1,"projects":{"` + string(fixtureProject) + `":{"flow":"missing"}}}`,
		`{"version":1,"flows":{"custom":{"phases":[{"name":"done","workTree":"main"}],"done":"done"}}}`,
	} {
		if _, err := Load(configFixture(t, raw)); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: %v", raw, err)
		}
	}
}
