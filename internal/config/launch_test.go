package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func launchConfig(t *testing.T, launch string) string {
	t.Helper()
	return configFixture(t, `{"version":1,
		"roles":{"build":{"harness":"claude-code","model":"global-build"},"qa":{"harness":"codex","model":"qa-model"}},
		"projects":{"`+string(fixtureProject)+`":{"roles":{"investigate":{"harness":"claude-code","model":"sonnet"}},"launch":`+launch+`}}}`)
}

// Each field resolves from the phase override, else the harness's project
// default, and the model last from the phase role's route for that harness.
func TestLaunchResolutionOrder(t *testing.T) {
	cfg, err := Load(launchConfig(t, `{
		"claude-code":{"default":{"effort":"high","permission":"plan","add_dirs":["/a","/b"]},
			"phases":{"build":{"model":"opus","permission":"acceptEdits"},"qa":{"add_dirs":["/q"]}}},
		"codex":{"default":{"model":"gpt-x","sandbox":"danger-full-access","approval":"on-request"},
			"phases":{"tad":{"effort":"minimal","sandbox":"read-only"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		h     Harness
		phase string
		want  LaunchProfile
	}{
		{ClaudeCode, "build", LaunchProfile{Model: "opus", Effort: "high", Permission: "acceptEdits", AddDirs: []string{"/a", "/b"}}},
		{ClaudeCode, "qa", LaunchProfile{Effort: "high", Permission: "plan", AddDirs: []string{"/q"}}},
		// The project role's model applies to its own harness only.
		{ClaudeCode, "backlog", LaunchProfile{Model: "sonnet", Effort: "high", Permission: "plan", AddDirs: []string{"/a", "/b"}}},
		{ClaudeCode, "ship", LaunchProfile{Effort: "high", Permission: "plan", AddDirs: []string{"/a", "/b"}}},
		{Codex, "backlog", LaunchProfile{Model: "gpt-x", Sandbox: "danger-full-access", Approval: "on-request"}},
		{Codex, "tad", LaunchProfile{Model: "gpt-x", Effort: "minimal", Sandbox: "read-only", Approval: "on-request"}},
	} {
		if got := cfg.Launch(fixtureProject, c.h, c.phase); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s = %+v, want %+v", c.h, c.phase, got, c.want)
		}
	}
	// Without launch settings the role model is all there is.
	plain, err := Load(launchConfig(t, `{}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		h     Harness
		phase string
		want  LaunchProfile
	}{
		{Codex, "qa", LaunchProfile{Model: "qa-model"}},
		{ClaudeCode, "qa", LaunchProfile{}},
		{ClaudeCode, "build", LaunchProfile{Model: "global-build"}},
	} {
		if got := plain.Launch(fixtureProject, c.h, c.phase); !reflect.DeepEqual(got, c.want) {
			t.Errorf("plain %s %s = %+v, want %+v", c.h, c.phase, got, c.want)
		}
	}
	// The stored settings are copied out.
	stored := cfg.LaunchSettings(fixtureProject)
	stored[ClaudeCode].Default.AddDirs[0] = "/changed"
	stored[ClaudeCode].Phases["qa"].AddDirs[0] = "/changed"
	if got := cfg.Launch(fixtureProject, ClaudeCode, "qa").AddDirs; got[0] != "/q" {
		t.Fatalf("copy shared the stored directories: %v", got)
	}
	if got := cfg.LaunchSettings(fixtureProject)[ClaudeCode].Default.AddDirs[0]; got != "/a" {
		t.Fatalf("copy shared the default directories: %v", got)
	}
}

func TestLaunchSettingsAreValidatedStrictly(t *testing.T) {
	for _, c := range []struct{ launch, problem string }{
		{`{"claude":{}}`, "harness must be codex or claude-code"},
		{`{"codex":{"phases":{"review":{}}}}`, "unknown launch phase"},
		{`{"codex":{"phases":{"qa":{"model":"-m"}}}}`, "invalid model name"},
		{`{"codex":{"default":{"model":" opus"}}}`, "invalid model name"},
		{`{"codex":{"default":{"model":"` + strings.Repeat("m", 201) + `"}}}`, "invalid model name"},
		{`{"codex":{"default":{"effort":"max"}}}`, "effort must be one of none, minimal, low, medium, high, xhigh"},
		{`{"claude-code":{"default":{"effort":"minimal"}}}`, "effort must be one of low, medium, high, xhigh, max"},
		{`{"claude-code":{"default":{"permission":"bypassPermissions"}}}`, "Shipit refuses bypassPermissions"},
		{`{"claude-code":{"default":{"sandbox":"danger-full-access"}}}`, "sandbox and approval are Codex settings; use permission for Claude Code"},
		{`{"codex":{"default":{"permission":"plan"}}}`, "permission is a Claude Code setting; use sandbox and approval for Codex"},
		{`{"claude-code":{"default":{"sandbox":"read-only"}}}`, "sandbox and approval are Codex settings; use permission for Claude Code"},
		{`{"claude-code":{"default":{"approval":"never"}}}`, "sandbox and approval are Codex settings; use permission for Claude Code"},
		{`{"claude-code":{"default":{"permission":"default"}}}`, "permission must be one of manual, acceptEdits, auto, dontAsk, plan"},
		{`{"codex":{"default":{"sandbox":"full"}}}`, "sandbox must be one of read-only, workspace-write, danger-full-access"},
		{`{"codex":{"default":{"approval":"on-failure"}}}`, "approval must be one of on-request, never"},
		{`{"codex":{"default":{"add_dirs":["relative/dir"]}}}`, "extra directories must be absolute paths"},
		{`{"codex":{"default":{"add_dirs":["/a/../b"]}}}`, "extra directories must be clean absolute paths"},
		{`{"codex":{"default":{"add_dirs":["/a","/a"]}}}`, "duplicate extra directory"},
		{`{"codex":{"default":{"add_dirs":[` + strings.Repeat(`"/d",`, MaxLaunchDirs) + `"/e"]}}}`, "at most 16 extra directories"},
	} {
		_, err := Load(launchConfig(t, c.launch))
		if !errors.Is(err, ErrInvalid) || err.Error() != ErrInvalid.Error()+": project launch: "+c.problem {
			t.Errorf("%s: %v, want %q", c.launch, err, c.problem)
		}
	}
	if problem := (LaunchProfile{}).Problem("other"); problem != "harness must be codex or claude-code" {
		t.Fatalf("unknown harness: %q", problem)
	}
}

func TestLaunchProfileSummaryAndDirectories(t *testing.T) {
	for _, c := range []struct {
		profile LaunchProfile
		want    string
	}{
		{LaunchProfile{}, ""},
		{LaunchProfile{Sandbox: "danger-full-access"}, "full access"},
		{LaunchProfile{Model: "opus", Effort: "high", Permission: "plan", AddDirs: []string{"/a", "/b"}}, "opus · effort high · plan mode · +2 dirs"},
		{LaunchProfile{Sandbox: "workspace-write", Approval: "never", AddDirs: []string{"/a"}}, "workspace-write · approval never · +1 dir"},
	} {
		if got := c.profile.Summary(); got != c.want {
			t.Errorf("%+v summary %q, want %q", c.profile, got, c.want)
		}
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if missing := (LaunchProfile{AddDirs: []string{dir}}).MissingDir(); missing != "" {
		t.Fatalf("existing directory reported missing: %q", missing)
	}
	for _, bad := range []string{file, filepath.Join(dir, "gone")} {
		if missing := (LaunchProfile{AddDirs: []string{dir, bad}}).MissingDir(); missing != bad {
			t.Fatalf("missing %q, want %q", missing, bad)
		}
	}
}

func TestConfigureLaunchChangesOneProfile(t *testing.T) {
	path := configFixture(t, `{"version":1,"projects":{"`+string(fixtureProject)+`":{"roles":{}}}}`)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	configure := func(change LaunchChange) (Config, string, bool) {
		t.Helper()
		cfg, revision, changed, err := ConfigureLaunch(path, fixtureProject, change)
		if err != nil {
			t.Fatalf("%+v: %v", change, err)
		}
		data, err := os.ReadFile(path)
		if err != nil || revision != Revision(data) {
			t.Fatalf("revision %q does not name the file: %v", revision, err)
		}
		return cfg, revision, changed
	}
	refused := func(change LaunchChange, want error) {
		t.Helper()
		if _, _, _, err := ConfigureLaunch(path, fixtureProject, change); !errors.Is(err, want) {
			t.Fatalf("%+v: %v, want %v", change, err, want)
		}
	}
	// Directories are deduplicated in order.
	cfg, first, changed := configure(LaunchChange{Harness: ClaudeCode, Revision: Revision(before),
		Set: LaunchProfile{Model: "opus", Effort: "high", AddDirs: []string{"/b", "/a", "/b"}}})
	if !changed || !reflect.DeepEqual(cfg.Launch(fixtureProject, ClaudeCode, "build"),
		LaunchProfile{Model: "opus", Effort: "high", AddDirs: []string{"/b", "/a"}}) {
		t.Fatalf("set default: %v %+v", changed, cfg.LaunchSettings(fixtureProject))
	}
	// A change read from an older revision is refused.
	refused(LaunchChange{Harness: ClaudeCode, Revision: Revision(before), Set: LaunchProfile{Model: "sonnet"}}, ErrRevision)
	// The same values change nothing.
	if _, revision, changed := configure(LaunchChange{Harness: ClaudeCode, Revision: first, Set: LaunchProfile{Model: "opus"}}); changed || revision != first {
		t.Fatalf("unchanged: %v %q", changed, revision)
	}
	// A phase override keeps the other fields of the default.
	cfg, _, _ = configure(LaunchChange{Harness: ClaudeCode, Phase: "build", Set: LaunchProfile{Permission: "acceptEdits"}})
	if got := cfg.Launch(fixtureProject, ClaudeCode, "build"); got.Permission != "acceptEdits" || got.Model != "opus" {
		t.Fatalf("phase override: %+v", got)
	}
	// Unsafe, mismatched and relative settings are refused.
	var setting LaunchSettingError
	for _, change := range []LaunchChange{
		{Harness: ClaudeCode, Set: LaunchProfile{Permission: "bypassPermissions"}},
		{Harness: Codex, Phase: "qa", Set: LaunchProfile{Sandbox: "full"}},
		{Harness: Codex, Set: LaunchProfile{Permission: "plan"}},
		{Harness: Codex, Set: LaunchProfile{AddDirs: []string{"relative"}}},
		{Harness: "claude", Set: LaunchProfile{Model: "opus"}},
		{Harness: Codex, Phase: "review", Set: LaunchProfile{Model: "x"}},
		{Harness: Codex, Unset: []string{"color"}},
	} {
		if _, _, _, err := ConfigureLaunch(path, fixtureProject, change); !errors.As(err, &setting) || setting.Error() == "" {
			t.Fatalf("%+v: %v", change, err)
		}
	}
	// Unset clears the named fields; an emptied phase override is removed,
	// and so is a harness with nothing left.
	cfg, _, _ = configure(LaunchChange{Harness: ClaudeCode, Unset: []string{"model", "effort", "add-dirs"}})
	if got := cfg.LaunchSettings(fixtureProject)[ClaudeCode]; !got.Default.Empty() || len(got.Phases) != 1 {
		t.Fatalf("unset default fields: %+v", got)
	}
	cfg, _, _ = configure(LaunchChange{Harness: ClaudeCode, Phase: "build", Unset: []string{"permission"}})
	if got := cfg.LaunchSettings(fixtureProject); len(got) != 0 {
		t.Fatalf("emptied harness kept: %+v", got)
	}
	cfg, _, _ = configure(LaunchChange{Harness: Codex, Phase: "qa",
		Set: LaunchProfile{Model: "m", Effort: "low", Sandbox: "danger-full-access", Approval: "never", AddDirs: []string{"/x"}}})
	cfg, _, _ = configure(LaunchChange{Harness: Codex, Set: LaunchProfile{Model: "d"}})
	cfg, _, _ = configure(LaunchChange{Harness: Codex, Phase: "qa", Unset: []string{"sandbox", "approval"}})
	if got := cfg.Launch(fixtureProject, Codex, "qa"); !reflect.DeepEqual(got, LaunchProfile{Model: "m", Effort: "low", AddDirs: []string{"/x"}}) {
		t.Fatalf("unset phase fields: %+v", got)
	}
	cfg, _, _ = configure(LaunchChange{Harness: Codex, Phase: "qa", Clear: true})
	if got := cfg.LaunchSettings(fixtureProject)[Codex]; got.Default.Model != "d" || len(got.Phases) != 0 {
		t.Fatalf("clear phase: %+v", got)
	}
	cfg, _, _ = configure(LaunchChange{Harness: Codex, Clear: true})
	if got := cfg.LaunchSettings(fixtureProject); len(got) != 0 {
		t.Fatalf("clear default: %+v", got)
	}
	// The project must be registered, and the file safe to write.
	unregistered := configFixture(t, `{"version":1}`)
	if _, _, _, err := ConfigureLaunch(unregistered, fixtureProject, LaunchChange{Harness: Codex}); !errors.Is(err, ErrUnregistered) {
		t.Fatalf("unregistered: %v", err)
	}
	if _, _, _, err := ConfigureLaunch(filepath.Join(t.TempDir(), "other.json"), fixtureProject, LaunchChange{Harness: Codex}); !errors.Is(err, ErrWrite) {
		t.Fatalf("wrong file: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"version":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	refused(LaunchChange{Harness: Codex}, ErrInvalid)
	// A publication that fails is reported.
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	_, _, _, err = configureLaunch(dir, fixtureProject, LaunchChange{Harness: Codex, Set: LaunchProfile{Model: "x"}},
		func(*os.File, fs.FileInfo, []byte, []byte) error { return ErrWrite })
	if !errors.Is(err, ErrWrite) {
		t.Fatalf("failed publication: %v", err)
	}
}

func TestCorrectionClaudeReportingAllowanceIsHarnessSpecific(t *testing.T) {
	profile := LaunchProfile{AllowShipitCLI: true}
	if profile.Problem(Codex) == "" || profile.Problem(ClaudeCode) != "" {
		t.Fatal("Claude reporting allowance applied to the wrong harness")
	}
}

// The card tools are an opt-in of the file for either harness, resolved,
// copied, compared and kept like the other fields of a profile.
func TestTask82ShipitMCPIsAnOptInOfEitherHarness(t *testing.T) {
	path := launchConfig(t, `{
		"claude-code":{"default":{"effort":"high"},"phases":{"build":{"shipit_mcp":true},"qa":{"model":"opus"}}},
		"codex":{"default":{"shipit_mcp":true},"phases":{"tad":{"effort":"minimal"}}}}`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		h     Harness
		phase string
		want  LaunchProfile
	}{
		{ClaudeCode, "build", LaunchProfile{ShipitMCP: true, Model: "global-build", Effort: "high"}},
		{ClaudeCode, "qa", LaunchProfile{Model: "opus", Effort: "high"}},
		{ClaudeCode, "ship", LaunchProfile{Effort: "high"}},
		// A phase inherits the harness default's opt-in.
		{Codex, "tad", LaunchProfile{ShipitMCP: true, Effort: "minimal"}},
		{Codex, "build", LaunchProfile{ShipitMCP: true}},
	} {
		if got := cfg.Launch(fixtureProject, c.h, c.phase); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s = %+v, want %+v", c.h, c.phase, got, c.want)
		}
	}
	for _, h := range []Harness{Codex, ClaudeCode} {
		if problem := (LaunchProfile{ShipitMCP: true}).Problem(h); problem != "" {
			t.Errorf("%s refuses the opt-in: %s", h, problem)
		}
	}
	if (LaunchProfile{ShipitMCP: true}).Empty() || (LaunchProfile{ShipitMCP: true}).equal(LaunchProfile{}) ||
		!(LaunchProfile{ShipitMCP: true}).equal(LaunchProfile{ShipitMCP: true}) || (LaunchProfile{ShipitMCP: true}).Summary() != "" {
		t.Fatal("the opt-in is not part of a profile's identity, or it is summarized")
	}
	stored := cfg.LaunchSettings(fixtureProject)
	if !stored[ClaudeCode].Phases["build"].ShipitMCP || stored[ClaudeCode].Default.ShipitMCP || !stored[Codex].Default.ShipitMCP {
		t.Fatalf("stored settings = %+v", stored)
	}
	// It must be a boolean, and no change of the command line sets or
	// clears it by name.
	for _, launch := range []string{`{"codex":{"default":{"shipit_mcp":"yes"}}}`, `{"codex":{"default":{"shipit_mcp":1}}}`, `{"codex":{"shipit_mcp":true}}`} {
		if _, err := Load(launchConfig(t, launch)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", launch, err)
		}
	}
	var setting LaunchSettingError
	for _, field := range []string{"shipit_mcp", "shipit-mcp"} {
		if _, _, _, err := ConfigureLaunch(path, fixtureProject, LaunchChange{Harness: Codex, Unset: []string{field}}); !errors.As(err, &setting) {
			t.Errorf("unset %s: %v", field, err)
		}
	}
	// A change of another field keeps it, in the default and in a phase
	// whose only setting it is; clearing the profile removes it.
	changed, _, _, err := ConfigureLaunch(path, fixtureProject, LaunchChange{Harness: Codex, Set: LaunchProfile{Model: "gpt-x"}})
	if err != nil || !reflect.DeepEqual(changed.Launch(fixtureProject, Codex, "build"), LaunchProfile{ShipitMCP: true, Model: "gpt-x"}) {
		t.Fatalf("change beside the opt-in: %+v, %v", changed.LaunchSettings(fixtureProject), err)
	}
	changed, _, _, err = ConfigureLaunch(path, fixtureProject, LaunchChange{Harness: ClaudeCode, Phase: "build", Set: LaunchProfile{Permission: "plan"}})
	if err != nil || !changed.LaunchSettings(fixtureProject)[ClaudeCode].Phases["build"].ShipitMCP {
		t.Fatalf("change of the phase: %+v, %v", changed.LaunchSettings(fixtureProject), err)
	}
	changed, _, _, err = ConfigureLaunch(path, fixtureProject, LaunchChange{Harness: ClaudeCode, Phase: "build", Unset: []string{"permission"}})
	if err != nil || !changed.LaunchSettings(fixtureProject)[ClaudeCode].Phases["build"].ShipitMCP {
		t.Fatalf("a phase with the opt-in alone was removed: %+v, %v", changed.LaunchSettings(fixtureProject), err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Count(string(data), `"shipit_mcp":true`) != 2 {
		t.Fatalf("the file lost the opt-in: %s, %v", data, err)
	}
	changed, _, _, err = ConfigureLaunch(path, fixtureProject, LaunchChange{Harness: Codex, Clear: true})
	if err != nil || changed.Launch(fixtureProject, Codex, "build").ShipitMCP || changed.Launch(fixtureProject, Codex, "tad").ShipitMCP {
		t.Fatalf("clear kept the opt-in: %+v, %v", changed.LaunchSettings(fixtureProject), err)
	}
}
