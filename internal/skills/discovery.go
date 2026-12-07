package skills

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const maxDiscoveryEntries = 20000

// Duplicate discovery is limited to the target's supported personal roots.
// Unlike installation, inspection also checks nested Codex skill names and
// filename-based Claude commands. A linked namespace with unknown names makes
// absence unprovable, so return the path for the user to inspect.
func personalConflicts(target Target, roots Override, b bundle) (map[string]string, error) {
	conflicts := make(map[string]string)
	known := b.versions[b.manifest.Version]
	if roots.LegacyDir != roots.SkillsDir {
		if err := scanConflicts(roots.LegacyDir, false, target, known, conflicts); err != nil {
			return nil, err
		}
	}
	err := scanConflicts(roots.SkillsDir, true, target, known, conflicts)
	return conflicts, err
}

func scanConflicts(root string, destination bool, target Target, known, conflicts map[string]string) error {
	return scanNamespace(root, destination, target, known, conflicts, true)
}

func scanNamespace(root string, destination bool, target Target, known, conflicts map[string]string, followLink bool) error {
	commands := target == Claude && !destination
	if !followLink {
		commands = false // The linked namespace consists of skill directories.
	}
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
		if strings.HasPrefix(base, ".") && path != root ||
			target == Claude && destination && !direct && filepath.Dir(parent) != root {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if commands && strings.EqualFold(filepath.Ext(base), ".md") {
			if record(strings.TrimSuffix(base, filepath.Ext(base)), path) {
				return nil
			}
		}
		if !commands && entry.IsDir() && (!destination || !direct || known[base] == "") {
			if record(base, path) {
				return nil
			}
		}
		if linked {
			if !commands && record(base, path) || directDestination && base == skillFile {
				aliases, err := inspectConventionalLink(path, target, known, followLink)
				for name := range aliases {
					record(name, path)
				}
				return err
			}
			info, err := os.Stat(path)
			if err != nil || info.IsDir() || base == skillFile {
				return fmt.Errorf("cannot establish skill names in %q: %w", path, errUnsafe)
			}
			return nil
		}
		if entry.IsDir() || commands || base != skillFile {
			return nil
		}
		data, err := readSkillAt(unix.AT_FDCWD, path, false)
		if err != nil {
			if directDestination {
				return nil // The installer will report the unsafe destination.
			}
			return fmt.Errorf("cannot inspect skill %q: %w", path, err)
		}
		metadata, _, err := skillFrontmatter(data)
		if err == nil && (!directDestination || metadata.Name != filepath.Base(parent)) {
			record(metadata.Name, path)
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
		return aliases, scanNamespace(resolved, false, target, known, aliases, false)
	}
	if filepath.Base(path) == skillFile {
		data, err := readSkillAt(unix.AT_FDCWD, resolved, false)
		if err != nil {
			return nil, err
		}
		metadata, _, err := skillFrontmatter(data)
		if err == nil {
			aliases[metadata.Name] = path
		}
	}
	return aliases, nil
}
