package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolvePaths(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "test home")
	explicitConfig := filepath.Join(base, "explicit config")
	explicitData := filepath.Join(base, "explicit data")
	xdgConfig := filepath.Join(base, "xdg config")
	xdgData := filepath.Join(base, "xdg data")
	envConfig := filepath.Join(base, "env config")
	envData := filepath.Join(base, "env data")
	for _, tc := range []struct {
		name                 string
		configDir, dataDir   string
		env                  map[string]string
		wantConfig, wantData string
		wantHomeCalls        int
	}{
		{
			name:      "explicit paths stay ahead of both environment layers",
			configDir: explicitConfig, dataDir: explicitData,
			env:        map[string]string{"SHIPIT_CONFIG_DIR": envConfig, "SHIPIT_DATA_DIR": envData, "XDG_CONFIG_HOME": xdgConfig, "XDG_DATA_HOME": xdgData},
			wantConfig: explicitConfig, wantData: explicitData,
		},
		{
			name:       "directory environment overrides win over XDG",
			env:        map[string]string{"SHIPIT_CONFIG_DIR": envConfig, "SHIPIT_DATA_DIR": envData, "XDG_CONFIG_HOME": xdgConfig, "XDG_DATA_HOME": xdgData},
			wantConfig: envConfig, wantData: envData,
		},
		{
			name:       "absolute XDG roots get the Shipit child directory",
			env:        map[string]string{"XDG_CONFIG_HOME": xdgConfig, "XDG_DATA_HOME": xdgData},
			wantConfig: filepath.Join(xdgConfig, "shipit"), wantData: filepath.Join(xdgData, "shipit"),
		},
		{
			name:       "falls back to home once for missing or relative XDG roots",
			env:        map[string]string{"XDG_CONFIG_HOME": "relative config"},
			wantConfig: filepath.Join(home, ".config", "shipit"), wantData: filepath.Join(home, ".local", "share", "shipit"),
			wantHomeCalls: 1,
		},
		{
			name:       "paths resolve independently",
			dataDir:    explicitData,
			wantConfig: filepath.Join(home, ".config", "shipit"), wantData: explicitData,
			wantHomeCalls: 1,
		},
		{
			name:       "absolute config XDG with home data fallback",
			env:        map[string]string{"XDG_CONFIG_HOME": xdgConfig, "XDG_DATA_HOME": "relative data"},
			wantConfig: filepath.Join(xdgConfig, "shipit"), wantData: filepath.Join(home, ".local", "share", "shipit"),
			wantHomeCalls: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			homeCalls := 0
			paths, err := resolvePaths(tc.configDir, tc.dataDir, func(key string) string {
				return tc.env[key]
			}, func() (string, error) {
				homeCalls++
				return home, nil
			})
			want := Paths{ConfigFile: filepath.Join(tc.wantConfig, "config.json"), DataDir: tc.wantData}
			if err != nil || paths != want || homeCalls != tc.wantHomeCalls {
				t.Fatalf("paths/home calls = %+v/%d, %v; want %+v/%d", paths, homeCalls, err, want, tc.wantHomeCalls)
			}
		})
	}
	if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
		t.Fatalf("path resolution wrote files: %v, %v", entries, err)
	}
}

func TestResolvePathsFromProcess(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	t.Setenv("SHIPIT_CONFIG_DIR", "config env")
	t.Setenv("SHIPIT_DATA_DIR", "data env")
	resolved, err := ResolvePaths("config arg", "")
	want := Paths{ConfigFile: filepath.Join(base, "config arg", "config.json"), DataDir: filepath.Join(base, "data env")}
	if err != nil || resolved != want {
		t.Fatalf("relative paths = %+v, %v; want %+v", resolved, err, want)
	}
}

func TestResolvePathsPreservesDirectorySelection(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	actual := filepath.Join(base, "actual directory")
	if err := os.MkdirAll(filepath.Join(actual, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("actual directory", "child"), "shortcut"); err != nil {
		t.Fatal(err)
	}
	for directory, document := range map[string]string{
		base:   `{"version":1,"project_concurrency":19}`,
		actual: `{"version":1,"project_concurrency":7}`,
	} {
		for _, relative := range []string{"config.json", "shipit/config.json"} {
			path := filepath.Join(directory, relative)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}

	const relative = "shortcut/.."
	absolute := base + "/" + relative
	for _, tc := range []struct {
		name, configDir, dataDir, effectiveDir string
		env                                    map[string]string
	}{
		{name: "explicit", configDir: absolute, dataDir: absolute, effectiveDir: actual},
		{
			name: "environment", effectiveDir: actual,
			env: map[string]string{"SHIPIT_CONFIG_DIR": relative, "SHIPIT_DATA_DIR": relative},
		},
		{
			name: "XDG", effectiveDir: filepath.Join(actual, "shipit"),
			env: map[string]string{"XDG_CONFIG_HOME": absolute, "XDG_DATA_HOME": absolute},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, key := range []string{"SHIPIT_CONFIG_DIR", "SHIPIT_DATA_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
				t.Setenv(key, tc.env[key])
			}
			paths, err := ResolvePaths(tc.configDir, tc.dataDir)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(paths.ConfigFile)
			if err != nil {
				t.Fatal(err)
			}
			settings, _ := cfg.Project("")
			if settings.Concurrency != 7 {
				t.Errorf("selected project concurrency = %d, want 7 from the requested directory", settings.Concurrency)
			}
			wantData, err := os.Stat(tc.effectiveDir)
			if err != nil {
				t.Fatal(err)
			}
			gotData, err := os.Stat(paths.DataDir)
			if err != nil || !os.SameFile(gotData, wantData) {
				t.Errorf("data path %q does not identify the requested directory: %v", paths.DataDir, err)
			}
		})
	}

	paths, err := ResolvePaths(relative+"/future config", relative+"/future data")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	settings, _ := cfg.Project("")
	assertProject(t, settings, Local, 20, map[string]Route{})
	for _, path := range []string{paths.ConfigFile, filepath.Join(actual, "future config"), paths.DataDir, filepath.Join(actual, "future data")} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("resolving or loading paths created %q: %v", path, err)
		}
	}
	futureConfig := filepath.Join(actual, "future config")
	futureData := filepath.Join(actual, "future data")
	for _, path := range []string{futureConfig, futureData} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(futureConfig, "config.json"), []byte(`{"version":1,"project_concurrency":11}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(paths.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	settings, _ = cfg.Project("")
	if settings.Concurrency != 11 {
		t.Errorf("selected project concurrency after creating the config = %d, want 11", settings.Concurrency)
	}
	want, err := os.Stat(futureData)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.Stat(paths.DataDir); err != nil || !os.SameFile(got, want) {
		t.Errorf("data path %q does not identify the directory once it exists: %v", paths.DataDir, err)
	}
}

func TestResolvePathsPreservesComponentsBeforeParentTraversal(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("config.json", []byte(`{"version":1,"project_concurrency":19}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("regular", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("absent", "dangling"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{name: "absent"},
		{name: "regular", wantErr: ErrRead},
		{name: "dangling", wantErr: ErrRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			override := tc.name + "/.."
			paths, err := ResolvePaths(override, override)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(paths.ConfigFile)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("load returned %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil {
				settings, _ := cfg.Project("")
				assertProject(t, settings, Local, 20, map[string]Route{})
			}
			if _, err := os.Stat(paths.DataDir); err == nil {
				t.Fatal("data directory was selected without traversing the specified path")
			}
		})
	}
}

func TestResolvePathsFailures(t *testing.T) {
	const secret = "synthetic-secret-for-path"
	for _, tc := range []struct {
		name, config, data, home string
		homeErr                  error
		wantErr                  error
	}{
		{name: "missing home", homeErr: errors.New(secret), wantErr: ErrHome},
		{name: "relative home", home: secret, wantErr: ErrHome},
		{name: "invalid config override", config: secret + "\x00", data: "/data", wantErr: ErrPath},
		{name: "invalid data override", config: "/config", data: secret + "\x00", wantErr: ErrPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolvePaths(tc.config, tc.data, func(string) string { return "" }, func() (string, error) {
				return tc.home, tc.homeErr
			})
			if !errors.Is(err, tc.wantErr) || strings.Contains(err.Error(), secret) {
				t.Fatalf("path error = %v, want safe %v", err, tc.wantErr)
			}
		})
	}
}

func TestResolvePathsFromRemovedWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	_, err := ResolvePaths("relative settings", dir)
	if !errors.Is(err, ErrPath) {
		t.Fatalf("resolving a relative path from a removed working directory returned %v, want %v", err, ErrPath)
	}
}
