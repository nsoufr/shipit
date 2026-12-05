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
	resolved, err := ResolvePaths("settings/../config arg", "")
	want := Paths{ConfigFile: filepath.Join(base, "config arg", "config.json"), DataDir: filepath.Join(base, "data env")}
	if err != nil || resolved != want {
		t.Fatalf("relative paths = %+v, %v; want %+v", resolved, err, want)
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
