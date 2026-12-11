package flow

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"reflect"
	"slices"
	"strings"
	"syscall"
)

const maxFile = 1 << 20

// ErrObservationUnavailable means the repository could not be inspected.
var ErrObservationUnavailable = errors.New("repository flow observation unavailable")

// Manifest identifies exactly the bytes reviewed by the user. It carries
// digests and declarations only. It never stores skill or script contents.
type Manifest struct {
	Definition Definition        `json:"definition"`
	File       string            `json:"file_digest"`
	Files      map[string]string `json:"files"`
	SkillTrees map[string]string `json:"skill_trees,omitempty"`
	Digest     string            `json:"digest"`
}

func hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func ValidDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size && hex.EncodeToString(decoded) == value
}

func (m Manifest) digest() string {
	// Paths are already canonical and JSON's deterministic mode sorts
	// the map. Include the raw definition digest to detect formatting edits.
	parts := []any{m.File, m.Files}
	if len(m.SkillTrees) != 0 {
		parts = append(parts, m.SkillTrees)
	}
	data, _ := json.Marshal(parts, json.Deterministic(true))
	return hash(data)
}

func (m Manifest) Valid() bool {
	if m.Definition.Validate() != nil || !ValidDigest(m.File) || m.Digest != m.digest() {
		return false
	}
	files := make(map[string]bool)
	for _, p := range m.Definition.Phases {
		for _, file := range p.files() {
			if !ValidDigest(m.Files[file]) {
				return false
			}
			files[file] = true
		}
	}
	if len(m.SkillTrees) != 0 {
		dirs := make(map[string]bool)
		for _, phase := range m.Definition.Phases {
			for _, file := range phase.Skills {
				dir := path.Dir(strings.TrimPrefix(file, "./"))
				if !ValidDigest(m.SkillTrees[dir]) {
					return false
				}
				dirs[dir] = true
			}
		}
		if len(m.SkillTrees) != len(dirs) {
			return false
		}
	}
	return len(m.Files) == len(files)
}

// ChangedPhases returns affected accepted phases in declaration order.
func (m Manifest) ChangedPhases(current *Manifest) []string {
	names := m.Definition.Names()
	if current == nil || current.Definition.Done != m.Definition.Done || !slices.Equal(names, current.Definition.Names()) {
		return names
	}
	var changed []string
	definitionChanged := false
	for i, phase := range m.Definition.Phases {
		edited := !reflect.DeepEqual(phase, current.Definition.Phases[i])
		definitionChanged = definitionChanged || edited
		treeChanged := false
		for _, file := range phase.Skills {
			dir := path.Dir(strings.TrimPrefix(file, "./"))
			treeChanged = treeChanged || m.SkillTrees[dir] != current.SkillTrees[dir]
		}
		if edited || treeChanged || slices.ContainsFunc(phase.files(), func(file string) bool { return m.Files[file] != current.Files[file] }) {
			changed = append(changed, phase.Name)
		}
	}
	if m.File != current.File && !definitionChanged {
		// A byte edit with no identifiable phase impact requires a full review.
		return names
	}
	return changed
}

// ReadRepository confines file lookups to one verified worktree. Missing
// declarations and unreadable or invalid declarations are distinct.
func ReadRepository(directory string) (*Manifest, error) {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot open the repository worktree", ErrObservationUnavailable)
	}
	defer root.Close()
	data, flowInfo, err := readFile(root, RepositoryFile, maxFile)
	if errors.Is(err, fs.ErrNotExist) {
		if _, linkErr := root.Lstat(RepositoryFile); errors.Is(linkErr, fs.ErrNotExist) {
			return nil, nil
		}
	}
	if err != nil {
		if transientRead(err) {
			return nil, &FileReadError{Path: RepositoryFile}
		}
		return nil, fmt.Errorf("cannot read %s", RepositoryFile)
	}
	result := &Manifest{File: hash(data), Files: make(map[string]string)}
	if err := decode(data, &result.Definition); err != nil {
		return nil, err
	}
	for _, phase := range result.Definition.Phases {
		for _, file := range phase.Skills {
			if skillDirectory(file) == "." {
				return result, fmt.Errorf("phase %s: %w", phase.Name, errDedicatedSkillDirectory)
			}
		}
	}
	remaining := 8*maxFile - len(data)
	problem := result.readReferences(root, remaining)
	if !errors.Is(problem, ErrObservationUnavailable) {
		treeProblem := result.readSkillTrees(root, remaining, flowInfo)
		if problem == nil || errors.Is(treeProblem, ErrObservationUnavailable) || errors.Is(treeProblem, errDedicatedSkillDirectory) {
			problem = treeProblem
		}
	}
	if problem == nil {
		result.Digest = result.digest()
	}
	return result, problem
}

// CheckFiles verifies user-flow references relative to the configuration.
func CheckFiles(directory string, definition Definition) error {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return fmt.Errorf("cannot open the flow configuration directory")
	}
	defer root.Close()
	result := Manifest{Definition: definition, Files: make(map[string]string)}
	return result.readReferences(root, 8*maxFile)
}

func (result *Manifest) readReferences(root *os.Root, remaining int) error {
	var problem error
	for _, p := range result.Definition.Phases {
		for _, file := range p.files() {
			if _, found := result.Files[file]; found {
				continue
			}
			content, _, err := readFile(root, file, min(maxFile, remaining))
			if err != nil {
				if transientRead(err) {
					return &FileReadError{Path: file}
				}
				if problem == nil {
					problem = fmt.Errorf("phase %s has an unreadable, missing or oversized referenced file", p.Name)
				}
				result.Files[file] = ""
				continue
			}
			remaining -= len(content)
			result.Files[file] = hash(content)
		}
	}
	return problem
}

func transientRead(err error) bool {
	return !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, syscall.ELOOP) &&
		!strings.Contains(err.Error(), "escapes from parent")
}

var errDedicatedSkillDirectory = errors.New("a dedicated skill directory is required for each repository skill; it must be a subdirectory and must not contain the flow file")

func (result *Manifest) readSkillTrees(root *os.Root, remaining int, flowInfo fs.FileInfo) error {
	result.SkillTrees = make(map[string]string)
	for _, phase := range result.Definition.Phases {
		for _, file := range phase.Skills {
			dir := skillDirectory(file)
			if _, found := result.SkillTrees[dir]; found {
				continue
			}
			digest, failedPath, err := skillTreeDigest(root, dir, &remaining, flowInfo)
			result.SkillTrees[dir] = digest
			if err != nil {
				if errors.Is(err, errDedicatedSkillDirectory) {
					return fmt.Errorf("phase %s: %w", phase.Name, err)
				}
				if transientRead(err) {
					return &FileReadError{Path: failedPath}
				}
				return fmt.Errorf("phase %s has an unreadable or oversized skill directory", phase.Name)
			}
		}
	}
	return nil
}

func skillDirectory(file string) string {
	return path.Dir(strings.TrimPrefix(file, "./"))
}

func skillTreeDigest(root *os.Root, dir string, remaining *int, flowInfo fs.FileInfo) (string, string, error) {
	if dir == "." {
		return "", dir, errDedicatedSkillDirectory
	}
	files := make(map[string]string)
	var failedPath string
	err := fs.WalkDir(root.FS(), dir, func(name string, entry fs.DirEntry, err error) error {
		failedPath = name
		if err != nil {
			return err
		}
		if path.Base(name) == ".git" {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 || len(files) == 1024 || !validFile(name) {
			return fs.ErrInvalid
		}
		content, info, err := readFile(root, name, min(maxFile, *remaining))
		if err != nil {
			return err
		}
		if os.SameFile(info, flowInfo) {
			return errDedicatedSkillDirectory
		}
		*remaining -= len(content)
		files[name] = hash(content)
		return nil
	})
	if err != nil {
		return "", failedPath, err
	}
	data, _ := json.Marshal(files, json.Deterministic(true))
	return hash(data), "", nil
}

// CheckSkillTrees compares the requested skill directories in a checkout to
// their accepted digests. The flow declaration and unrelated scripts are
// resolved separately in the main worktree.
func (m Manifest) CheckSkillTrees(directory string, files ...string) error {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	remaining := 8 * maxFile
	checked := make(map[string]bool)
	for _, file := range files {
		dir := skillDirectory(file)
		if checked[dir] {
			continue
		}
		digest, _, err := skillTreeDigest(root, dir, &remaining, nil)
		if err != nil || digest != m.SkillTrees[dir] {
			return fmt.Errorf("skill directory %s in the isolated checkout does not match the accepted repository flow", dir)
		}
		checked[dir] = true
	}
	return nil
}

func decode(data []byte, definition *Definition) error {
	decoder := jsontext.NewDecoder(bytes.NewReader(data))
	for {
		token, err := decoder.ReadToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || token.Kind() == 'n' {
			return fmt.Errorf("flow must be JSON with unique fields and no nulls")
		}
	}
	if json.Unmarshal(data, definition, json.RejectUnknownMembers(true)) != nil {
		return fmt.Errorf("flow contains an unknown or mistyped field")
	}
	return definition.Validate()
}

func readFile(root *os.Root, file string, limit int) ([]byte, fs.FileInfo, error) {
	handle, err := root.OpenFile(file, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	defer handle.Close()
	return readOpenedFile(handle, limit)
}

func readOpenedFile(handle *os.File, limit int) ([]byte, fs.FileInfo, error) {
	info, err := handle.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fs.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(handle, int64(limit)+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > limit {
		return nil, nil, fs.ErrInvalid
	}
	return data, info, nil
}

// ReadSkill confines skill reads to their declared source and binds repository
// content to the digest already reviewed by the user.
func ReadSkill(directory, file, expected string) ([]byte, error) {
	file = strings.TrimPrefix(file, "./")
	if !validFile(file) || path.Base(file) != "SKILL.md" {
		return nil, fmt.Errorf("invalid flow skill path")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, fmt.Errorf("cannot open the flow skill source")
	}
	defer root.Close()
	data, _, err := readFile(root, file, maxFile)
	if err != nil || expected != "" && hash(data) != expected {
		return nil, fmt.Errorf("flow skill is unreadable or changed since review")
	}
	return data, nil
}

// ReadScript returns a confined script snapshot. Repository callers pass the
// accepted digest so a file changed after inspection cannot be executed.
func ReadScript(directory, file, expected string) ([]byte, error) {
	file = strings.TrimPrefix(file, "./")
	if !validFile(file) {
		return nil, fs.ErrInvalid
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	content, _, err := readFile(root, file, maxFile)
	if err != nil || expected != "" && hash(content) != expected {
		return nil, fs.ErrInvalid
	}
	return content, nil
}
