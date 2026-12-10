package config

import (
	"bytes"
	"crypto/rand"
	json "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"syscall"

	"github.com/contribyard/shipit/internal/project"
	"golang.org/x/sys/unix"
)

var (
	ErrBackendUnavailable = errors.New("only local tracking can be initialized")
	ErrWrite              = errors.New("cannot safely write Shipit configuration")
	ErrPublishUncertain   = errors.New("configuration publication durability uncertain")
)

// ProjectChange configures just the named project and the supplied role keys.
type ProjectChange struct {
	Backend     Backend          `json:"backend,omitempty"`
	Roles       map[string]Route `json:"roles,omitempty"`
	GlobalRoles map[string]Route `json:"global_roles,omitempty"`
}

func (change ProjectChange) Validate() error {
	if change.Backend != "" && !validBackend(change.Backend) ||
		routeProblem(change.Roles) != "" || routeProblem(change.GlobalRoles) != "" {
		return ErrInvalid
	}
	if change.Backend == Todoist {
		return ErrBackendUnavailable
	}
	return nil
}

// PreviewProject checks the operation without changing the loaded document.
func (cfg Config) PreviewProject(id project.ID, change ProjectChange) error {
	_, _, err := cfg.withProject(id, change)
	return err
}

func (cfg Config) withProject(id project.ID, change ProjectChange) (Config, bool, error) {
	if !id.Valid() {
		return Config{}, false, ErrInvalid
	}
	if err := change.Validate(); err != nil {
		return Config{}, false, err
	}
	effective, exists := cfg.Project(id)
	if change.Backend == "" && effective.Backend != Local {
		return Config{}, false, ErrBackendUnavailable
	}
	if !exists && change.Backend == "" {
		change.Backend = Local
	}
	doc := cfg.document
	current := doc.Projects[id]
	modified := !exists
	if change.Backend != "" && (current.Backend == nil || *current.Backend != change.Backend) {
		current.Backend = &change.Backend
		modified = true
	}
	current.Roles = maps.Clone(current.Roles)
	doc.Roles = maps.Clone(doc.Roles)
	modified = mergeRoutes(&current.Roles, change.Roles) || modified
	modified = mergeRoutes(&doc.Roles, change.GlobalRoles) || modified
	if modified {
		doc.Projects = maps.Clone(doc.Projects)
		if doc.Projects == nil {
			doc.Projects = make(map[project.ID]projectOverride)
		}
		doc.Projects[id] = current
	}
	return Config{document: doc}, modified, nil
}

func mergeRoutes(dest *map[string]Route, change map[string]Route) bool {
	modified := false
	for role, route := range change {
		if (*dest)[role] == route {
			continue
		}
		if *dest == nil {
			*dest = make(map[string]Route)
		}
		(*dest)[role] = route
		modified = true
	}
	return modified
}

// ConfigureProject reloads under a directory writer lock and publishes one
// complete v1 document. It never replaces a symbolic link or a foreign file.
// A manually edited document that differs from the staged snapshot is retained.
func ConfigureProject(path string, id project.ID, change ProjectChange) (Project, bool, error) {
	dir, err := lockConfigDir(path)
	if err != nil {
		return Project{}, false, err
	}
	defer dir.Close()
	return configureProject(dir, id, change, publishConfig)
}

// ConfigureLaunch changes one launch profile of a registered project the
// same way. It returns the configuration as published, or as it stands when
// nothing changed, with its Revision. A change that names a Revision other
// than the current one is ErrRevision.
func ConfigureLaunch(path string, id project.ID, change LaunchChange) (Config, string, bool, error) {
	dir, err := lockConfigDir(path)
	if err != nil {
		return Config{}, "", false, err
	}
	defer dir.Close()
	return configureLaunch(dir, id, change, publishConfig)
}

func configureLaunch(dir *os.File, id project.ID, change LaunchChange,
	publish func(*os.File, fs.FileInfo, []byte, []byte) error) (Config, string, bool, error) {
	updated, data, changed, err := configure(dir, func(cfg Config, before []byte) (Config, bool, error) {
		if change.Revision != "" && change.Revision != Revision(before) {
			return Config{}, false, ErrRevision
		}
		return change.apply(cfg, id)
	}, publish)
	if err != nil {
		return Config{}, "", false, err
	}
	return updated, Revision(data), changed, nil
}

// lockConfigDir opens the configuration's directory, creating it when
// absent, and takes its writer lock.
func lockConfigDir(path string) (*os.File, error) {
	parent, name := filepath.Split(path)
	if name != "config.json" {
		return nil, ErrWrite
	}
	if _, err := os.Stat(parent); errors.Is(err, fs.ErrNotExist) {
		if _, err := project.ResolveWritePath(parent); err != nil || os.MkdirAll(parent, 0700) != nil {
			return nil, ErrWrite
		}
	}
	fd, err := unix.Open(parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, ErrWrite
	}
	dir := os.NewFile(uintptr(fd), parent)
	info, err := dir.Stat()
	if err != nil || !ownedForConfiguration(info) || unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		_ = dir.Close()
		return nil, ErrWrite
	}
	return dir, nil
}

func configureProject(dir *os.File, id project.ID, change ProjectChange,
	publish func(*os.File, fs.FileInfo, []byte, []byte) error) (Project, bool, error) {
	updated, _, changed, err := configure(dir, func(cfg Config, _ []byte) (Config, bool, error) {
		return cfg.withProject(id, change)
	}, publish)
	if err != nil {
		return Project{}, false, err
	}
	effective, _ := updated.Project(id)
	return effective, changed, nil
}

// configure reads the current document, applies change to it and publishes
// the result when it changed anything. It returns the resulting
// configuration and its exact bytes: the current ones when nothing changed.
func configure(dir *os.File, change func(Config, []byte) (Config, bool, error),
	publish func(*os.File, fs.FileInfo, []byte, []byte) error) (Config, []byte, bool, error) {
	before, current, err := configSnapshot(dir)
	if err != nil {
		return Config{}, nil, false, err
	}
	cfg := Config{document: defaultDocument()}
	if before != nil {
		cfg, err = parseConfig(before)
		if err != nil {
			return Config{}, nil, false, err
		}
	}
	updated, changed, err := change(cfg, before)
	if err != nil {
		return Config{}, nil, false, err
	}
	if !changed {
		return updated, before, false, nil
	}
	data, err := json.Marshal(updated.document, json.Deterministic(true))
	if err != nil || len(data) >= maxConfigSize {
		return Config{}, nil, false, ErrWrite
	}
	data = append(data, '\n')
	if err := publish(dir, current, before, data); err != nil {
		return Config{}, nil, false, err
	}
	return updated, data, true, nil
}

func configSnapshot(dir *os.File) ([]byte, fs.FileInfo, error) {
	fd, err := unix.Openat(int(dir.Fd()), "config.json", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, ErrWrite
	}
	file := os.NewFile(uintptr(fd), "config.json")
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !ownedForConfiguration(info) {
		return nil, nil, ErrWrite
	}
	data, err := io.ReadAll(io.LimitReader(file, maxConfigSize+1))
	if err != nil || len(data) > maxConfigSize {
		return nil, nil, ErrRead
	}
	return data, info, nil
}

func ownedForConfiguration(info fs.FileInfo) bool {
	return int(info.Sys().(*syscall.Stat_t).Uid) == os.Geteuid() && info.Mode().Perm()&0022 == 0
}

func publishConfig(dir *os.File, current fs.FileInfo, before, data []byte) error {
	name := ".shipit-config-" + rand.Text()
	if err := stageConfig(dir, name, func(file *os.File) error {
		_, err := file.Write(data)
		return err
	}); err != nil {
		return ErrWrite
	}
	fd := int(dir.Fd())
	defer unix.Unlinkat(fd, name, 0)
	if current == nil {
		err := unix.Linkat(fd, name, fd, "config.json", 0)
		cleanupErr := unix.Unlinkat(fd, name, 0)
		return finishConfig(dir, err, cleanupErr)
	}
	after, info, err := configSnapshot(dir)
	if err != nil || info == nil || !os.SameFile(info, current) || !bytes.Equal(before, after) {
		return ErrWrite
	}
	return finishConfig(dir, unix.Renameat(fd, name, fd, "config.json"), nil)
}

func finishConfig(dir *os.File, publishErr, cleanupErr error) error {
	if publishErr != nil {
		return ErrWrite
	}
	if errors.Join(cleanupErr, dir.Sync()) != nil {
		return ErrPublishUncertain
	}
	return nil
}

func stageConfig(dir *os.File, name string, write func(*os.File) error) error {
	parent := int(dir.Fd())
	fd, err := unix.Openat(parent, name, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	if err := errors.Join(write(file), file.Sync(), file.Close()); err != nil {
		_ = unix.Unlinkat(parent, name, 0)
		return err
	}
	return nil
}
