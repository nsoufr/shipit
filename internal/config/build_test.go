package config

import (
	"fmt"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/project"
)

func TestProjectBuildBinding(t *testing.T) {
	owner := strings.Repeat("a", 64)
	template := `{"version":1,"projects":{%q:{"build_scm":{"repository":{"owner":%q,"name":"repo","id":123},"base_branch":%q,"author_id":%d,"token_env":%q}}}}`
	for _, scenario := range []struct {
		repo, branch, env string
		author            int
		valid             bool
	}{
		{"example", "main", "SHIPIT_BUILD_TOKEN_PROJECT", 4, true},
		{"EXAMPLE", "main", "SHIPIT_BUILD_TOKEN_PROJECT", 4, false},
		{"example", "main..new", "SHIPIT_BUILD_TOKEN_PROJECT", 4, false},
		{"example", "main", "HOME", 4, false},
		{"example", "main", "SHIPIT_BUILD_TOKEN_PROJECT", 0, false},
	} {
		data := []byte(fmt.Sprintf(template, owner, scenario.repo, scenario.branch, scenario.author, scenario.env))
		cfg, err := parseConfig(data)
		if (err == nil) != scenario.valid {
			t.Fatalf("binding %s: %v", data, err)
		}
		if err == nil {
			binding, ok := cfg.BuildBinding(project.ID(owner))
			if !ok || binding.TokenEnv != scenario.env || binding.Repository.ID != 123 {
				t.Fatalf("lost Build binding: %+v", binding)
			}
			if _, ok := cfg.BuildBinding(project.ID(strings.Repeat("b", 64))); ok {
				t.Fatal("Build binding unexpectedly inherited across projects")
			}
		}
	}
}
