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
	"strings"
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
	parent := strings.TrimRight(filepath.Dir(path), "/")
	// Dir cleans its input, changing the meaning of a symlink before '..'.
	original, name := filepath.Split(path)
	if name != "config.json" {
		return Project{}, false, ErrWrite
	}
	if _, err := os.Stat(original); errors.Is(err, fs.ErrNotExist) {
		if !configAbsent(path) || parent != strings.TrimRight(original, "/") || os.MkdirAll(original, 0700) != nil {
			return Project{}, false, ErrWrite
		}
	}
	fd, err := unix.Open(original, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return Project{}, false, ErrWrite
	}
	dir := os.NewFile(uintptr(fd), original)
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil || !ownedForConfiguration(info) || unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return Project{}, false, ErrWrite
	}
	return configureProject(dir, id, change, publishConfig)
}

func configureProject(dir *os.File, id project.ID, change ProjectChange,
	publish func(*os.File, fs.FileInfo, []byte, []byte) error) (Project, bool, error) {
	before, current, err := configSnapshot(dir)
	if err != nil {
		return Project{}, false, err
	}
	cfg := Config{document: defaultDocument()}
	if before != nil {
		cfg, err = parseConfig(before)
		if err != nil {
			return Project{}, false, err
		}
	}
	updated, changed, err := cfg.withProject(id, change)
	if err != nil {
		return Project{}, false, err
	}
	effective, _ := updated.Project(id)
	if !changed {
		return effective, false, nil
	}
	data, err := json.Marshal(updated.document, json.Deterministic(true))
	if err != nil || len(data) >= maxConfigSize {
		return Project{}, false, ErrWrite
	}
	if err := publish(dir, current, before, append(data, '\n')); err != nil {
		return Project{}, false, err
	}
	return effective, true, nil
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
