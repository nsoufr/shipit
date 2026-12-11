package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/config"
)

const launchProject = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// launchCLI runs shipit in process with its own configuration directory.
type launchCLI struct {
	t      *testing.T
	config string
	global []string
}

func newLaunchCLI(t *testing.T, document string) launchCLI {
	t.Helper()
	root := shortTempDir(t)
	cli := launchCLI{t: t, config: filepath.Join(root, "config"),
		global: []string{"--config-dir", filepath.Join(root, "config"), "--data-dir", filepath.Join(root, "data"), "--runtime-dir", filepath.Join(root, "run")}}
	if err := os.Mkdir(cli.config, 0700); err != nil {
		t.Fatal(err)
	}
	if document != "" {
		cli.write(document)
	}
	return cli
}

func (c launchCLI) write(document string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.config, "config.json"), []byte(document), 0600); err != nil {
		c.t.Fatal(err)
	}
}

func (c launchCLI) run(args ...string) cliResult {
	c.t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(c.t.Context(), append(append([]string{}, c.global...), args...), &stdout, &stderr)
	return cliResult{code: code, out: stdout.String(), errOut: stderr.String()}
}

func (c launchCLI) json(args ...string) launchResult {
	c.t.Helper()
	got := c.run(append([]string{"--json", "project", "launch"}, args...)...)
	var result launchResult
	if got.code != 0 || got.errOut != "" || json.Unmarshal([]byte(got.out), &result) != nil {
		c.t.Fatalf("launch %v: %#v", args, got)
	}
	return result
}

func (c launchCLI) refused(code int, errorCode string, args ...string) {
	c.t.Helper()
	jsonError(c.t, c.run(append([]string{"--json", "project", "launch"}, args...)...), code, errorCode)
}

func TestProjectLaunchSettingsCLI(t *testing.T) {
	cli := newLaunchCLI(t, `{"version":1,"roles":{"build":{"harness":"codex","model":"role-build"}},"projects":{"`+launchProject+`":{"roles":{}}}}`)
	scope := []string{"--project-id", launchProject}
	extra := t.TempDir()

	for _, args := range [][]string{{"project", "launch"}, {"project", "launch", "help"}, {"project", "launch", "set", "--help"}} {
		if got := cli.run(args...); got.code != 0 || got.out != launchHelp {
			t.Fatalf("%v: %#v", args, got)
		}
	}
	if got := cli.run("project", "--help"); !strings.Contains(got.out, "Run shipit project launch --help") {
		t.Fatalf("project help: %#v", got)
	}

	// get shows the stored settings and each resolved launch.
	initial := cli.json(append([]string{"get"}, scope...)...)
	if initial.Changed || len(initial.Settings) != 0 || initial.Resolved[config.Codex]["build"].Model != "role-build" ||
		initial.Resolved[config.ClaudeCode]["build"].Model != "" || len(initial.Revision) != 24 {
		t.Fatalf("initial: %+v", initial)
	}
	set := cli.json(append([]string{"set", "--harness", "claude", "--model", "opus", "--effort", "high", "--permission", "plan",
		"--add-dir", extra, "--add-dir", extra, "--revision", initial.Revision}, scope...)...)
	if !set.Changed || set.Revision == initial.Revision ||
		!reflect.DeepEqual(set.Settings[config.ClaudeCode].Default, config.LaunchProfile{Model: "opus", Effort: "high", Permission: "plan", AddDirs: []string{extra}}) {
		t.Fatalf("set: %+v", set)
	}
	set = cli.json(append([]string{"set", "--harness", "claude-code", "--phase", "build", "--permission", "acceptEdits"}, scope...)...)
	codex := cli.json(append([]string{"set", "--harness", "codex", "--phase", "qa", "--sandbox", "danger-full-access", "--approval", "never", "--effort", "xhigh"}, scope...)...)
	if got := codex.Resolved[config.ClaudeCode]["build"]; got.Permission != "acceptEdits" || got.Model != "opus" {
		t.Fatalf("phase override: %+v", got)
	}
	persisted := cli.json(append([]string{"get"}, scope...)...)
	if !codex.Changed || persisted.Changed || persisted.Revision != codex.Revision ||
		persisted.Settings[config.Codex].Phases["qa"].Sandbox != "danger-full-access" ||
		persisted.Resolved[config.Codex]["qa"].Sandbox != "danger-full-access" ||
		persisted.Resolved[config.Codex]["ship"].Sandbox != "" {
		t.Fatalf("Codex launch settings roundtrip: %+v", persisted)
	}
	// The human form names each profile and resolved launch.
	human := cli.run(append([]string{"project", "launch", "get"}, scope...)...)
	for _, want := range []string{
		"Launch settings for project " + launchProject + " (revision " + codex.Revision + ", unchanged)\n",
		"Claude\n  Default   opus · effort high · plan mode · dirs " + extra + "\n  build     acceptEdits mode\n",
		"    build     opus · effort high · acceptEdits mode · dirs " + extra + "\n",
		"Codex\n  Default   harness defaults\n  qa        effort xhigh · full access · approval never\n",
		"    build     role-build\n", "    ship      harness defaults\n",
	} {
		if got := human.out; human.code != 0 || !strings.Contains(got, want) {
			t.Fatalf("human output lacks %q:\n%s", want, got)
		}
	}

	// Refusals.
	cli.refused(6, "conflict", append([]string{"set", "--harness", "codex", "--model", "x", "--revision", initial.Revision}, scope...)...)
	cli.refused(4, "launch_setting", append([]string{"set", "--harness", "claude", "--permission", "bypassPermissions"}, scope...)...)
	cli.refused(4, "launch_setting", append([]string{"set", "--harness", "codex", "--sandbox", "full"}, scope...)...)
	cli.refused(4, "launch_setting", append([]string{"set", "--harness", "codex", "--permission", "plan"}, scope...)...)
	cli.refused(4, "launch_setting", append([]string{"set", "--harness", "codex", "--add-dir", "relative/dir"}, scope...)...)
	cli.refused(4, "launch_setting", append([]string{"unset", "--harness", "codex", "--field", "colour"}, scope...)...)
	for _, args := range [][]string{
		{"list"},
		{"get", "--harness", "codex"},
		{"set", "--model", "x"},
		{"set", "--harness", "gemini", "--model", "x"},
		{"set", "--harness", "codex"},
		{"set", "--harness", "codex", "--phase", "review", "--model", "x"},
		{"set", "--harness", "codex", "--phase=", "--model", "x"},
		{"set", "--harness", "codex", "--model="},
		{"set", "--harness", "codex", "--model", "x", "--effort="},
		{"set", "--harness", "codex", "--model", "x", "--revision="},
		{"set", "--harness", "codex", "--add-dir="},
		{"set", "--harness", "codex", "--model", "x", "extra"},
		{"get", "--repo", ".", "--project-id", launchProject},
	} {
		cli.refused(2, "invalid_arguments", args...)
	}

	if got := cli.run(append([]string{"project", "launch", "set", "--harness", "codex", "--model", "gpt-x"}, scope...)...); got.code != 0 ||
		!strings.Contains(got.out, ", changed)\n") || !strings.Contains(got.out, "Codex\n  Default   gpt-x\n") {
		t.Fatalf("human set: %#v", got)
	}
	cli.json(append([]string{"unset", "--harness", "codex", "--field", "model"}, scope...)...)
	// unset clears the named fields, or the whole profile.
	unset := cli.json(append([]string{"unset", "--harness", "codex", "--phase", "qa", "--field", "sandbox", "--field", "approval"}, scope...)...)
	if got := unset.Settings[config.Codex].Phases["qa"]; !reflect.DeepEqual(got, config.LaunchProfile{Effort: "xhigh"}) {
		t.Fatalf("unset fields: %+v", got)
	}
	unset = cli.json(append([]string{"unset", "--harness", "codex", "--phase", "qa"}, scope...)...)
	if _, ok := unset.Settings[config.Codex]; ok {
		t.Fatalf("cleared harness kept: %+v", unset.Settings)
	}
	again := cli.json(append([]string{"unset", "--harness", "codex"}, scope...)...)
	if again.Changed || again.Revision != unset.Revision {
		t.Fatalf("no-op unset: %+v", again)
	}

	// An unregistered project, an unusable configuration or scope, and an
	// unsafe configuration directory are reported.
	other := strings.Repeat("f", 64)
	cli.refused(5, "launch_unregistered", "get", "--project-id", other)
	cli.refused(5, "launch_unregistered", "set", "--harness", "codex", "--model", "x", "--project-id", other)
	cli.refused(1, "project_discovery", "get", "--repo", filepath.Join(extra, "missing"))
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), append([]string{"--json", "--config-dir", cli.config, "--runtime-dir", "relative", "project", "launch", "get"}, scope...), &stdout, &stderr); code != 1 {
		t.Fatalf("relative runtime directory: %d %s", code, stderr.String())
	}
	if err := os.Chmod(cli.config, 0777); err != nil {
		t.Fatal(err)
	}
	cli.refused(1, "configuration_write", append([]string{"set", "--harness", "codex", "--model", "x"}, scope...)...)
	if err := os.Chmod(cli.config, 0700); err != nil {
		t.Fatal(err)
	}
	cli.write(`{"version":2}`)
	cli.refused(1, "configuration_error", append([]string{"get"}, scope...)...)
	cli.refused(1, "configuration_error", append([]string{"set", "--harness", "codex", "--model", "x"}, scope...)...)
}
