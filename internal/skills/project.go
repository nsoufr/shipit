package skills

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"golang.org/x/sys/unix"
)

// ProjectInstall supplies the verified destination and the effective flow's
// source. Automatic copies are made while preparing an owned worktree.
type ProjectInstall struct {
	Tree       project.Worktree
	Definition flow.Definition
	Source     Source
	Automatic  bool
}

// Source is the embedded default flow, a user configuration directory, or a
// repository directory with the exact digests from its accepted declaration.
type Source struct {
	Directory string
	Digests   map[string]string
}

func (s Source) read(name, file string) ([]byte, error) {
	if s.Directory == "" {
		data, err := embedded.ReadFile(bundleDir + "/" + file)
		if err != nil || file != name+"/"+skillFile {
			return nil, fmt.Errorf("%w: no embedded flow skill %q", ErrBundle, name)
		}
		return data, nil
	}
	expected := s.Digests[strings.TrimPrefix(file, "./")]
	if s.Digests != nil && expected == "" {
		return nil, fmt.Errorf("%w: skill %q has no reviewed digest", ErrBundle, name)
	}
	data, err := flow.ReadSkill(s.Directory, file, expected)
	if err != nil || !validSkill(name, data) || bytes.Contains(data, []byte(projectReceipt)) {
		return nil, fmt.Errorf("%w: %s must be a readable SKILL.md with matching name, description and body", ErrBundle, name)
	}
	return data, nil
}

// Document is the exact authored skill, without an installation receipt.
type Document struct {
	name string
	data []byte
}

func (s Source) Skill(name, file string) (Document, error) {
	data, err := s.read(name, file)
	return Document{name: name, data: data}, err
}

func (d Document) Text() string   { return string(d.data) }
func (d Document) Digest() string { return digest(d.data) }

func projectRoots(tree project.Worktree, target Target) Override {
	if target == Claude {
		return Override{SkillsDir: filepath.Join(tree.Root, ".claude", "skills"), LegacyDir: filepath.Join(tree.Root, ".claude", "commands"), checkout: tree.Root}
	}
	root := filepath.Join(tree.Root, ".agents", "skills")
	return Override{SkillsDir: root, LegacyDir: root, checkout: tree.Root}
}

// Current checks the exact entry in the worktree where dispatch will start.
func (d Document) Current(tree string, target Target) bool {
	data, err := projectSkillData(projectRoots(project.Worktree{Root: tree}, target).SkillsDir, d.name)
	if err != nil {
		return false
	}
	content, ok := projectSkillContent(d.name, data)
	return bytes.Equal(data, d.data) || ok && bytes.Equal(content, d.data)
}

func projectSkillData(rootPath, name string) ([]byte, error) {
	root, err := openDirectory(rootPath, false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir, err := openChild(root, name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return readInstalled(dir)
}

const projectReceipt = "<!-- shipit-project-skill/v1 "

func projectSkillContent(name string, data []byte) ([]byte, bool) {
	index := bytes.LastIndex(data, []byte(projectReceipt))
	if index < 0 {
		return nil, false
	}
	content := data[:index]
	sum, closed := strings.CutSuffix(string(data[index+len(projectReceipt):]), receiptSuffix)
	return content, closed && digest(content) == sum && validSkill(name, content)
}

func projectBundle(source Source, definition flow.Definition, b bundle) (bundle, error) {
	result := bundle{manifest: b.manifest, files: make(map[string][]byte), project: true}
	result.manifest.Skills = nil
	for _, phase := range definition.Phases {
		for name, file := range phase.Skills {
			data, err := source.read(name, file)
			if err != nil {
				return bundle{}, err
			}
			if old := result.files[name]; old != nil && !bytes.Equal(old, data) {
				return bundle{}, fmt.Errorf("%w: skill %q has different definitions across phases", ErrBundle, name)
			}
			result.files[name] = data
		}
	}
	for name, data := range result.files {
		result.manifest.Skills = append(result.manifest.Skills, SkillDigest{name, digest(data)})
	}
	slices.SortFunc(result.manifest.Skills, func(a, b SkillDigest) int { return strings.Compare(a.Name, b.Name) })
	current := make(map[string]string, len(result.files))
	for _, skill := range result.manifest.Skills {
		current[skill.Name] = skill.SHA256
	}
	result.versions = map[int]map[string]string{b.manifest.Version: current}
	return result, nil
}

// authoredUnder identifies source files that a destination or conflicting
// directory contains. Preserve both the declared path and any local alias.
func (p ProjectInstall) authoredUnder(path string) bool {
	if p.Source.Directory == "" {
		return false
	}
	for _, phase := range p.Definition.Phases {
		for _, file := range phase.Skills {
			source := filepath.Join(p.Source.Directory, file)
			actual, _ := filepath.EvalSymlinks(source)
			if atOrBelow(source, path) || actual != "" && atOrBelow(actual, path) {
				return true
			}
		}
	}
	return false
}

func (p ProjectInstall) gitOutput(cmd *exec.Cmd) ([]byte, error) {
	cmd.Dir = p.Tree.Root
	cmd.Env = project.GitEnvironment(cmd.Environ())
	return cmd.Output()
}

// untracked guards both destinations and any duplicate selected for
// replacement. Consent to replace a skill never authorizes editing Git's index.
func (p ProjectInstall) untracked(ctx context.Context, path string) error {
	relative := strings.ToLower(strings.TrimPrefix(path, p.Tree.Root+"/"))
	out, err := p.gitOutput(exec.CommandContext(ctx, "git", "-c", "core.fsmonitor=false", "ls-files", "--cached", "-z"))
	if err != nil {
		return fmt.Errorf("cannot check whether the project skill is tracked: %w", err)
	}
	for path := range strings.SplitSeq(string(out), "\x00") {
		path = strings.ToLower(path)
		if path == relative || strings.HasPrefix(path, relative+"/") {
			return fmt.Errorf("project skill path is tracked: %q", relative)
		}
	}
	return nil
}

func (p ProjectInstall) exclude(ctx context.Context, path string) error {
	dir := filepath.Dir(path)
	if p.authoredUnder(dir) {
		return fmt.Errorf("project skill destination contains a flow source")
	}
	if err := p.untracked(ctx, dir); err != nil {
		return err
	}
	relative := strings.TrimPrefix(dir, p.Tree.Root+"/")
	pattern := "/" + relative + "/"
	if err := appendExclude(p.Tree.CommonDir, pattern); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "-c", "core.fsmonitor=false", "check-ignore", "--no-index", "-z", "--stdin")
	cmd.Stdin = strings.NewReader(filepath.ToSlash(relative) + "/" + skillFile + "\x00")
	if _, err := p.gitOutput(cmd); err != nil {
		return fmt.Errorf("Git does not exclude project skill %q: %w", relative, err)
	}
	return nil
}

func appendExclude(common, pattern string) error {
	info, err := openDirectory(filepath.Join(common, "info"), true)
	if err != nil {
		return err
	}
	defer info.Close()
	fd := int(info.Fd())
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	// Use the same no-follow descriptor for inspection and append.
	number, err := unix.Openat(fd, "exclude", unix.O_RDWR|unix.O_APPEND|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(number), "exclude")
	defer file.Close()
	data, err := readSkillFile(file, true)
	if err != nil {
		return err
	}
	if slices.Contains(strings.Split(string(data), "\n"), pattern) {
		return nil
	}
	if len(data) != 0 && data[len(data)-1] != '\n' {
		pattern = "\n" + pattern
	}
	_, err = file.WriteString(pattern + "\n")
	return errors.Join(err, file.Sync(), info.Sync())
}

// OwnedInstallation recognizes an intact Shipit copy in an ignored Git
// status entry. Local edits and companions still block workspace removal.
func OwnedInstallation(tree, relative string) bool {
	parts := strings.Split(relative, "/")
	if len(parts) != 4 || parts[0] != ".agents" && parts[0] != ".claude" ||
		parts[1] != "skills" || !flow.ValidName(parts[2]) || parts[3] != skillFile {
		return false
	}
	data, err := projectSkillData(filepath.Join(tree, parts[0], parts[1]), parts[2])
	_, valid := projectSkillContent(parts[2], data)
	return err == nil && valid
}
