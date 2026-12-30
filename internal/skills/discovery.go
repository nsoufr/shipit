package skills

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
)

const maxDiscoveryEntries = 20000

// Duplicate discovery is limited to the target's supported personal roots.
// Unlike installation, inspection also checks nested Codex skill names and
// filename-based Claude commands. A linked namespace with unknown names makes
// absence unprovable, so return the path for the user to inspect. A project
// may track links from a harness root to skills elsewhere in its checkout;
// those are inspected like a conventionally named link.
func personalConflicts(target Target, roots Override, b bundle) (map[string]string, error) {
	conflicts := make(map[string]string)
	known := b.versions[b.manifest.Version]
	if roots.LegacyDir != roots.SkillsDir {
		if err := scanConflicts(roots.LegacyDir, false, target, known, conflicts, roots.checkout); err != nil {
			return nil, err
		}
	}
	err := scanConflicts(roots.SkillsDir, true, target, known, conflicts, roots.checkout)
	return conflicts, err
}

func scanConflicts(root string, destination bool, target Target, known, conflicts map[string]string, checkout string) error {
	return scanNamespace(root, destination, target, known, conflicts, true, checkout)
}

func scanNamespace(root string, destination bool, target Target, known, conflicts map[string]string, followLink bool, checkout string) error {
	commands := target == Claude && !destination && followLink
	count := 0
	record := func(name, path string) bool {
		name = strings.ToLower(name)
		if known[name] == "" {
			return false
		}
		if conflicts[name] == "" {
			conflicts[name] = path
		}
		return true
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if root == path && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		count++
		if count > maxDiscoveryEntries {
			return fmt.Errorf("discovery limit reached in %q", root)
		}
		if path == root && entry.IsDir() {
			return nil
		}

		base := entry.Name()
		parent := filepath.Dir(path)
		direct := parent == root
		directDestination := destination && filepath.Dir(parent) == root && known[filepath.Base(parent)] != ""
		linked := entry.Type()&fs.ModeSymlink != 0
		// A Claude skill exposes one entrypoint. Its other child paths are
		// support files, including links and directories.
		claudeSkills := target == Claude && !commands
		claudeChildren := claudeSkills && (!direct || !followLink)
		skillEntry := base == skillFile && (!claudeSkills || claudeChildren)
		if strings.HasPrefix(base, ".") && path != root ||
			claudeChildren && (!skillEntry || entry.IsDir()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if commands && path != root {
			// Descendants of a command directory have colon-qualified names.
			if entry.IsDir() {
				return filepath.SkipDir
			}
			if ext := filepath.Ext(base); strings.EqualFold(ext, ".md") {
				record(strings.TrimSuffix(base, ext), path)
			}
			return nil
		}
		if !commands && entry.IsDir() && (!destination || !direct || known[base] == "") {
			if record(base, path) {
				return nil
			}
		}
		if linked {
			if !commands && record(base, path) || directDestination && skillEntry {
				aliases, err := inspectConventionalLink(path, target, known, followLink)
				for name := range aliases {
					record(name, path)
				}
				return err
			}
			info, err := os.Stat(path)
			if err == nil && info.IsDir() && direct && followLink && !skillEntry {
				aliases, inside, err := inspectCheckoutLink(path, checkout, target, known)
				if inside {
					for name := range aliases {
						record(name, path)
					}
					return err
				}
			}
			if err != nil || info.IsDir() || skillEntry {
				return fmt.Errorf("cannot establish skill names in %q: %w", path, errUnsafe)
			}
			return nil
		}
		if entry.IsDir() || commands || !skillEntry {
			return nil
		}
		name, err := personalSkillName(path, target)
		if err != nil {
			return fmt.Errorf("cannot establish skill name in %q: %w", path, err)
		}
		if !directDestination || name != filepath.Base(parent) {
			record(name, path)
		}
		return nil
	})
}

// A conventionally named link is already a conflict for its own skill.
// Inspect the linked content read-only to detect other names it exposes.
// Secondary directory links are opaque because their graph is untrusted.
func inspectConventionalLink(path string, target Target, known map[string]string, followLink bool) (map[string]string, error) {
	resolved, resolveErr := filepath.EvalSymlinks(path)
	info, statErr := os.Stat(path)
	if err := errors.Join(resolveErr, statErr); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	aliases := make(map[string]string)
	if info.IsDir() {
		if !followLink {
			return nil, fmt.Errorf("cannot establish skill names in nested link %q: %w", path, errUnsafe)
		}
		return aliases, scanNamespace(resolved, false, target, known, aliases, false, "")
	}
	if filepath.Base(path) == skillFile {
		name, err := personalSkillName(resolved, target)
		if err != nil {
			return nil, fmt.Errorf("cannot establish skill name in %q: %w", path, err)
		}
		aliases[name] = path
	}
	return aliases, nil
}

// A direct directory link that resolves inside the project checkout is
// inspected read-only, like a conventional link. One that leaves the checkout
// or resolves nowhere stays opaque, and a personal root has no checkout.
func inspectCheckoutLink(path, checkout string, target Target, known map[string]string) (map[string]string, bool, error) {
	if checkout == "" {
		return nil, false, nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	root, rootErr := filepath.EvalSymlinks(checkout)
	if err != nil || rootErr != nil || !atOrBelow(resolved, root) {
		return nil, false, nil
	}
	aliases := make(map[string]string)
	return aliases, true, scanNamespace(resolved, false, target, known, aliases, false, "")
}

func personalSkillName(path string, target Target) (string, error) {
	data, err := readSkillAt(unix.AT_FDCWD, path, false)
	if err != nil {
		return "", err
	}
	if target == Codex {
		return codexPersonalName(data)
	}
	metadata, _, err := skillFrontmatter(data)
	if err != nil {
		return "", nil
	}
	return metadata.Name, nil
}

// Codex accepts padded delimiters and normalizes whitespace in the name.
// An unreadable YAML header may be accepted after native scalar repair.
// Treat that identity as unknown instead of inferring absence.
func codexPersonalName(data []byte) (string, error) {
	lines := strings.Split(strings.TrimPrefix(string(data), "\ufeff"), "\n")
	if strings.TrimSpace(lines[0]) != "---" {
		return "", nil
	}
	for i, line := range lines[1:] {
		if strings.TrimSpace(line) == "---" {
			var metadata struct {
				Name string `yaml:"name"`
			}
			header := strings.Join(lines[1:i+1], "\n")
			if err := yaml.Unmarshal([]byte(header), &metadata); err != nil {
				return "", errors.New("cannot parse personal skill frontmatter")
			}
			return strings.Join(strings.Fields(metadata.Name), " "), nil
		}
	}
	return "", nil
}
