package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Paths holds the configuration file and directory for mutable Shipit data.
type Paths struct {
	ConfigFile string
	DataDir    string
}

var (
	ErrHome = errors.New("cannot resolve user home directory")
	ErrPath = errors.New("invalid Shipit directory")
)

// ResolvePaths selects each directory independently from the explicit arguments,
// the Shipit environment overrides, XDG, or the user's home. It creates no files.
func ResolvePaths(configDir, dataDir string) (Paths, error) {
	return resolvePaths(configDir, dataDir, os.Getenv, os.UserHomeDir)
}

func resolvePaths(configDir, dataDir string, getenv func(string) string, homeDir func() (string, error)) (Paths, error) {
	configDir = directoryChoice(configDir, getenv("SHIPIT_CONFIG_DIR"), getenv("XDG_CONFIG_HOME"))
	dataDir = directoryChoice(dataDir, getenv("SHIPIT_DATA_DIR"), getenv("XDG_DATA_HOME"))
	if configDir == "" || dataDir == "" {
		home, err := homeDir()
		if err != nil || !filepath.IsAbs(home) {
			return Paths{}, ErrHome
		}
		if configDir == "" {
			configDir = appendPath(home, ".config/shipit")
		}
		if dataDir == "" {
			dataDir = appendPath(home, ".local/share/shipit")
		}
	}

	configDir, err := absoluteDirectory(configDir)
	if err != nil {
		return Paths{}, fmt.Errorf("configuration directory: %w", err)
	}
	dataDir, err = absoluteDirectory(dataDir)
	if err != nil {
		return Paths{}, fmt.Errorf("data directory: %w", err)
	}
	return Paths{ConfigFile: appendPath(configDir, "config.json"), DataDir: dataDir}, nil
}

func directoryChoice(explicit, environment, xdg string) string {
	switch {
	case explicit != "":
		return explicit
	case environment != "":
		return environment
	case filepath.IsAbs(xdg):
		return appendPath(xdg, "shipit")
	default:
		return ""
	}
}

func absoluteDirectory(path string) (string, error) {
	if strings.ContainsRune(path, 0) {
		return "", ErrPath
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", ErrPath
	}
	return appendPath(wd, path), nil
}

func appendPath(dir, suffix string) string {
	// Preserve the order in which the OS follows symlinks and dot segments.
	return strings.TrimSuffix(dir, "/") + "/" + suffix
}
