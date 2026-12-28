package config

import (
	"os"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/project"
)

// Settings of the retired fixed workflow have no effect, whatever they say.
// A file that has them loads, and an edit leaves them as they were.
func TestRetiredProjectSettingsLoadAndSurviveEdits(t *testing.T) {
	const retired = `"build_scm":{"repository":{"owner":"EXAMPLE","name":"repo","id":123},"token_env":"HOME","unknown":[1]},"tad_offsets_seconds":[3,2]`
	const other = project.ID("1123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	path := configFixture(t, `{"version":1,"projects":{"`+string(fixtureProject)+`":{"concurrency":7,`+retired+`,"roles":{}}}}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	settings, registered := cfg.Project(fixtureProject)
	assertProject(t, settings, Local, 7, map[string]Route{})
	if !registered {
		t.Fatal("project settings were lost")
	}
	if _, changed, err := ConfigureProject(path, fixtureProject, ProjectChange{Roles: map[string]Route{"qa": {Harness: Codex}}}); err != nil || !changed {
		t.Fatalf("edit = %v %v", changed, err)
	}
	if _, changed, err := ConfigureProject(path, other, ProjectChange{}); err != nil || !changed {
		t.Fatalf("new project = %v %v", changed, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), retired) != 1 || strings.Count(string(data), "build_scm") != 1 || strings.Count(string(data), "tad_offsets_seconds") != 1 {
		t.Fatalf("edit changed the retired settings: %s", data)
	}
	if _, err := parseConfig([]byte(`{"version":1,"projects":{"` + string(fixtureProject) + `":{"build_scm":null}}}`)); err == nil {
		t.Fatal("accepted a null setting")
	}
}
