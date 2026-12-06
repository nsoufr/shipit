package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestArgumentsAndHelp(t *testing.T) {
	f := newCLIFixture(t)
	bad := "secret-marker\x1b[2J"
	if err := os.Mkdir(f.config, 0700); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, f.config, "{\""+bad+"\":true}")
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"daemon", "--help"}, "daemon"},
		{[]string{"health", "-h"}, "health"},
		{[]string{"project"}, "project <create|get|update|list>"},
		{[]string{"task", "help"}, "task <create|get|update|list>"},
		{[]string{"task", "update", "--help"}, "task update [--project-id ID | --repo DIR] --task-id ID --revision N"},
	} {
		got := f.call(t, test.args...)
		if got.code != 0 || got.errOut != "" || !strings.Contains(got.out, test.want) {
			t.Fatalf("%v = %#v", test.args, got)
		}
	}
	if got := successJSON[versionInfo](t, f, "version"); got.Version != version {
		t.Fatalf("version = %#v", got)
	}
	jsonError(t, f.call(t, "--json", "health"), 1, "configuration_error")
	jsonError(t, f.call(t, "--json", "project", "list"), 1, "configuration_error")
	task := strings.Repeat("0", 32)
	owner := strings.Repeat("a", 64)
	for _, args := range [][]string{
		{"--" + bad, "health"},
		{"--version", "health"},
		{"--config-dir=", "health"},
		{"--data-dir", "first", "--data-dir", bad, "health"},
		{"--runtime-dir=", "daemon"},
		{"health", "--name", bad},
		{"project", "delete"},
		{"project", "create", "--project-id", owner, "--repo", ".", "--name", "ambiguous"},
		{"project", "get", "--project-id="},
		{"project", "get", "--repo="},
		{"project", "list", "--project-id", owner},
		{"project", "create", "--repo", "."},
		{"project", "create", "--name", "first", "--name", bad},
		{"project", "update", "--revision", "2"},
		{"project", "update", "--revision", "zero", "--name", bad},
		{"project", "get", "unconsumed"},
		{"task", "create", "--title", "first", "--description", bad},
		{"task", "create"},
		{"task", "get", "--task-id="},
		{"task", "update", "--task-id", task, "--revision", "2"},
		{"task", "update", "--task-id", task, "--revision", "2", "--original-report", bad},
		{"task", "update", "--task-id", task, "--revision", "2", "--label", bad, "--clear-labels"},
	} {
		got := f.call(t, append([]string{"--json"}, args...)...)
		jsonError(t, got, 2, "invalid_arguments")
		if strings.Contains(got.errOut, "secret-marker") {
			t.Fatalf("argument leaked in error: %#v", got)
		}
	}
	jsonError(t, f.call(t, "--json", "project", "list", "--limit", "0"), 4, "invalid_input")
	jsonError(t, f.call(t, "--json", "task", "create", "--title", "Priority", "--priority", "256"), 4, "invalid_input")
	for _, path := range []string{f.data, f.run} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed command created %s: %v", path, err)
		}
	}
}

func TestCLIAmbiguousOptionValues(t *testing.T) {
	f := newCLIFixture(t)
	if err := os.Mkdir(f.config, 0700); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, f.config, `{"secret-config-marker":true}`)
	for _, args := range [][]string{
		{"--config-dir", "--secret-option-marker", "health"},
		{"--data-dir", "--help", "health"},
		{"--runtime-dir", "--", "health"},
		{"project", "create", "--name", "-h"},
		{"project", "get", "--repo", "-"},
		{"project", "get", "--project-id", "--help"},
		{"project", "list", "--limit", "-1"},
		{"project", "list", "--cursor", "--secret-option-marker"},
		{"task", "create", "--title", "valid", "--original-report", "--secret-option-marker"},
		{"task", "create", "--title", "valid", "--priority", "--help"},
		{"task", "get", "--task-id", "--help"},
		{"task", "update", "--task-id", strings.Repeat("a", 32), "--revision", "--help"},
	} {
		t.Run(strings.Join(args, "/"), func(t *testing.T) {
			got := f.call(t, append([]string{"--json"}, args...)...)
			jsonError(t, got, 2, "invalid_arguments")
			if strings.Contains(got.errOut, "secret-") {
				t.Fatalf("raw parser or configuration content leaked: %#v", got)
			}
		})
	}
	jsonError(t, f.call(t, "--json", "project", "list", "--limit=-1"), 4, "invalid_input")

	writeConfig(t, f.config, `{"version":1}`)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	owner := strings.Repeat("a", 64)
	scope := []string{"--project-id", owner}
	successJSON[tracking.Project](t, f, append([]string{"project", "create", "--name", "Project"}, scope...)...)
	created := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Original", "--label=--keep", "--label", "normal"}, scope...)...)
	if !reflect.DeepEqual(created.Labels, []string{"--keep", "normal"}) {
		t.Fatalf("attached and repeated labels: %#v", created.Labels)
	}
	get := append([]string{"task", "get", "--task-id", string(created.ID)}, scope...)
	update := append([]string{"task", "update", "--task-id", string(created.ID), "--revision", "1"}, scope...)
	t.Run("update", func(t *testing.T) {
		for _, pair := range [][]string{{"--description", "--clear-labels"}, {"--label", "--clear-labels"}} {
			args := append(append([]string{"--json"}, update...), pair...)
			jsonError(t, f.call(t, args...), 2, "invalid_arguments")
		}
		if got := successJSON[tracking.Task](t, f, get...); !reflect.DeepEqual(got, created) {
			t.Fatalf("invalid update changed task: %#v", got)
		}
	})
	t.Run("create", func(t *testing.T) {
		jsonError(t, f.call(t, append([]string{"--json", "task", "create", "--title", "--help"}, scope...)...), 2, "invalid_arguments")
	})
	t.Run("backend", func(t *testing.T) {
		writeConfig(t, f.config, `{"version":1,"backend":"todoist"}`)
		t.Cleanup(func() { writeConfig(t, f.config, `{"version":1}`) })
		create := append([]string{"task", "create", "--title", "Backend bypass"}, scope...)
		jsonError(t, f.call(t, append([]string{"--json"}, create...)...), 1, "unsupported_backend")
		got := f.call(t, append([]string{"--config-dir", "--json"}, create...)...)
		if got.code != 2 || got.out != "" || !strings.Contains(got.errOut, "Invalid arguments.") {
			t.Fatalf("missing config directory: %#v", got)
		}
		if err := os.Mkdir(filepath.Join(f.root, "--literal-config"), 0700); err != nil {
			t.Fatal(err)
		}
		writeConfig(t, filepath.Join(f.root, "--literal-config"), `{"version":1}`)
		if got := successJSON[tracking.Task](t, f, append([]string{"--config-dir=--literal-config"}, get...)...); !reflect.DeepEqual(got, created) {
			t.Fatalf("attached config directory: %#v", got)
		}
	})
	page := successJSON[tracking.Page[tracking.Task]](t, f, append([]string{"task", "list"}, scope...)...)
	if len(page.Items) != 1 || !reflect.DeepEqual(page.Items[0], created) {
		t.Fatalf("invalid arguments changed persistent records: %#v", page)
	}
	updated := successJSON[tracking.Task](t, f, append(update, "--description=--clear-labels", "--clear-labels")...)
	if updated.Revision != 2 || updated.Description != "--clear-labels" || len(updated.Labels) != 0 {
		t.Fatalf("attached literal and label clearing: %#v", updated)
	}
}

func TestCLIPathPrecedenceAndBackend(t *testing.T) {
	f := newCLIFixture(t)
	if err := os.Mkdir(f.config, 0700); err != nil {
		t.Fatal(err)
	}
	owner := strings.Repeat("a", 64)
	local := strings.Repeat("b", 64)
	writeConfig(t, f.config, "{\"version\":1,\"backend\":\"todoist\",\"projects\":{\""+local+"\":{\"backend\":\"local\"}}}")
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)

	jsonError(t, f.call(t, "--json", "daemon"), 1, "daemon_in_use")
	jsonError(t, f.call(t, "--json", "--runtime-dir", filepath.Join(f.root, "other-run"), "daemon"), 1, "daemon_in_use")
	p := successJSON[tracking.Project](t, f, "project", "create", "--project-id", local, "--name", "Local override")
	if string(p.ID) != local {
		t.Fatalf("local project = %#v", p)
	}
	jsonError(t, f.call(t, "--json", "project", "create", "--project-id", owner, "--name", "Todoist"), 1, "unsupported_backend")
	jsonError(t, f.call(t, "--json", "task", "list", "--project-id", owner), 1, "unsupported_backend")
	list := successJSON[tracking.Page[tracking.Project]](t, f, "project", "list")
	if len(list.Items) != 1 || list.Items[0].ID != p.ID {
		t.Fatalf("local registry = %#v", list)
	}
	jsonError(t, f.call(t, "--json", "project", "get", "--project-id", "INVALID"), 4, "invalid_input")
	jsonError(t, f.call(t, "--json", "project", "get"), 1, "project_discovery")
	jsonError(t, f.call(t, "--json", "project", "update", "--project-id", local, "--name", " ", "--revision", "1"), 4, "invalid_input")
	jsonError(t, f.call(t, "--json", "task", "update", "--project-id", local, "--task-id", strings.Repeat("0", 32),
		"--revision", "1", "--description", "Missing task"), 5, "not_found")
	jsonError(t, f.call(t, "--json", "task", "create", "--project-id", local, "--title", "Bad labels", "--label", "secret-marker", "--label", "secret-marker"), 4, "invalid_input")

	overrideConfig := filepath.Join(f.root, "explicit-config")
	overrideData := filepath.Join(f.root, "explicit-data")
	overrideRuntime := filepath.Join(f.root, "explicit-run")
	if err := os.Mkdir(overrideConfig, 0700); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, overrideConfig, `{"version":1,"backend":"local"}`)
	cmd := f.command(t, "--config-dir", "explicit-config", "--data-dir", "explicit-data", "--runtime-dir", overrideRuntime, "daemon")
	stopOverride := startCLIDaemon(t, cmd, overrideRuntime)
	defer stopOverride(os.Interrupt)
	if _, err := os.Stat(filepath.Join(overrideData, "shipit.db")); err != nil {
		t.Fatalf("explicit data directory did not win: %v", err)
	}
	explicit := []string{"--config-dir", "explicit-config", "--runtime-dir", overrideRuntime}
	explicitProject := successJSON[tracking.Project](t, f, append(explicit, "project", "create", "--project-id", owner, "--name", "Explicit local config")...)
	if string(explicitProject.ID) != owner {
		t.Fatalf("explicit project = %#v", explicitProject)
	}
	missing := append([]string{"--json"}, explicit...)
	missing = append(missing, "project", "update", "--project-id", local, "--name", "Missing project", "--revision", "1")
	jsonError(t, f.call(t, missing...), 5, "not_found")
	jsonError(t, f.call(t, "--json", "--runtime-dir", "relative", "health"), 1, "unsafe_path")
	cmd = f.command(t, "--json", "health")
	cmd.Env = append(cmd.Env, "SHIPIT_RUNTIME_DIR=relative")
	jsonError(t, runCommand(t, cmd), 1, "unsafe_path")

	xdgConfig := filepath.Join(f.root, "xdg-config")
	xdgData := filepath.Join(f.root, "xdg-data")
	xdgRuntime := filepath.Join(f.root, "xdg-run")
	if err := os.MkdirAll(filepath.Join(xdgConfig, "shipit"), 0700); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(xdgConfig, "shipit"), `{"version":1,"backend":"local"}`)
	cmd = f.command(t, "daemon")
	cmd.Env = xdgEnvironment(cmd.Env, xdgConfig, xdgData, xdgRuntime)
	stopXDG := startCLIDaemon(t, cmd, filepath.Join(xdgRuntime, "shipit"))
	defer stopXDG(syscall.SIGTERM)
	cmd = f.command(t, "--json", "project", "create", "--project-id", owner, "--name", "XDG local")
	cmd.Env = xdgEnvironment(cmd.Env, xdgConfig, xdgData, xdgRuntime)
	got := runCommand(t, cmd)
	if got.code != 0 || !strings.Contains(got.out, "XDG local") || got.errOut != "" {
		t.Fatalf("XDG paths = %#v", got)
	}
	if _, err := os.Stat(filepath.Join(xdgData, "shipit", "shipit.db")); err != nil {
		t.Fatalf("XDG database: %v", err)
	}
}

func xdgEnvironment(env []string, config, data, runtime string) []string {
	return append(env, "SHIPIT_CONFIG_DIR=", "SHIPIT_DATA_DIR=", "SHIPIT_RUNTIME_DIR=",
		"XDG_CONFIG_HOME="+config, "XDG_DATA_HOME="+data, "XDG_RUNTIME_DIR="+runtime)
}

func writeConfig(t *testing.T, dir, data string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRelativeConfigFromDeletedWorkingDirectory(t *testing.T) {
	cwd := t.TempDir()
	data := t.TempDir()
	t.Chdir(cwd)
	if err := os.Remove(cwd); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"--json", "--config-dir", "relative", "--data-dir", data, "health"}, &stdout, &stderr)
	jsonError(t, cliResult{code: code, out: stdout.String(), errOut: stderr.String()}, 1, "configuration_error")
}

func TestRuntimeFallbackUsesCanonicalPrivatePath(t *testing.T) {
	t.Setenv("SHIPIT_RUNTIME_DIR", "")
	t.Setenv("XDG_RUNTIME_DIR", "relative")
	root := shortTempDir(t)
	link := filepath.Join(root, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	result, err := runtimeDirectory("", link)
	if err != nil || filepath.Dir(result) != root || !strings.HasPrefix(filepath.Base(result), "shipit-") {
		t.Fatalf("fallback = %q, %v", result, err)
	}
	if _, err := os.Stat(result); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path resolver created %q: %v", result, err)
	}
	if _, err := runtimeDirectory("", filepath.Join(root, "missing")); !errors.Is(err, daemon.ErrUnsafePath) {
		t.Fatalf("missing fallback = %v", err)
	}
}

func TestOutputFailure(t *testing.T) {
	broken := brokenOutput{}
	var stderr bytes.Buffer
	code := run(t.Context(), []string{"--json", "version"}, broken, &stderr)
	jsonError(t, cliResult{code: code, errOut: stderr.String()}, 1, "output_error")

	var stdout bytes.Buffer
	if err := writeJSON(&stdout, make(chan int)); err == nil || stdout.Len() != 0 {
		t.Fatalf("unrepresentable output: %v, %q", err, stdout.String())
	}
}

type brokenOutput struct{}

func (brokenOutput) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}
