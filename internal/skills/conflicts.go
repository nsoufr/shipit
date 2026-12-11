package skills

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"
)

// Reason says why an existing entry blocks a bundled skill.
type Reason string

const (
	// ReasonEdited is a Shipit receipt that no longer matches its bytes.
	ReasonEdited Reason = "edited"
	// ReasonUnmanaged is a skill with the bundled name and no Shipit receipt.
	ReasonUnmanaged Reason = "unmanaged"
	// ReasonUnrecognized is a destination Shipit cannot read as a skill,
	// such as a directory without SKILL.md, a file or a link.
	ReasonUnrecognized Reason = "unrecognized"
	// ReasonDuplicate is another legacy or personal entry exposing the name.
	ReasonDuplicate Reason = "legacy_duplicate"
)

// Decision answers one conflict.
type Decision int

const (
	Undecided Decision = iota
	Keep
	Replace
)

// Policy selects how Install treats conflicts. ReportConflicts leaves them
// reported, as without consent. A remembered keep for the same bytes and
// bundle version counts as kept under every policy but ReplaceConflicts.
type Policy int

const (
	ReportConflicts Policy = iota
	AskConflicts
	KeepConflicts
	ReplaceConflicts
)

// SkillConflict is an existing entry that blocks a bundled skill. Path is the
// entry that is kept, or backed up and removed on replacement.
type SkillConflict struct {
	Target      Target
	Skill       string
	Destination string
	Path        string
	Reason      Reason
}

// Replacement is an entry removed with consent after a verified backup.
type Replacement struct {
	Path       string `json:"path"`
	Reason     Reason `json:"reason"`
	BackupPath string `json:"backup_path"`
}

// keptFile in the backup directory remembers keep choices by content.
const keptFile = "kept-skills.json"

type keptChoice struct {
	Target        Target `json:"target"`
	Skill         string `json:"skill"`
	Path          string `json:"path"`
	BundleVersion int    `json:"bundle_version"`
	SHA256        string `json:"sha256"`
	SourceDigest  string `json:"source_digest,omitempty"`
}

type keptRecord struct {
	Version int          `json:"version"`
	Kept    []keptChoice `json:"kept"`
}

// personal holds one target's locked root while its skills are resolved.
type personal struct {
	target    Target
	root      *os.File
	roots     Override
	opts      Options
	bundle    bundle
	conflicts map[string]string
	scanErr   error
	kept      []keptChoice
}

// resolve installs one skill. A conflict found by inspection is decided by
// the policy; each replacement rescans, so the skill ends installed, kept,
// or with the next conflict reported. An entry is replaced at most once.
func (p *personal) resolve(ctx context.Context, skill SkillDigest) SkillResult {
	base := SkillResult{Name: skill.Name, Path: filepath.Join(p.roots.SkillsDir, skill.Name, skillFile)}
	if project := p.opts.Project; project != nil {
		if data, err := projectSkillData(p.roots.SkillsDir, skill.Name); err == nil && bytes.Equal(data, p.bundle.files[skill.Name]) {
			return base.finish(Unchanged, nil) // the authored skill is already in the harness layout
		}
		if err := project.exclude(ctx, base.Path); err != nil {
			return base.fail(Failed, err)
		}
	}
	for {
		result := base
		switch path := p.conflicts[skill.Name]; {
		case p.scanErr != nil:
			// A failed rescan fails every later skill rather than skip discovery.
			return result.fail(Failed, p.scanErr)
		case path != "":
			result.Status, result.ConflictPath, result.Reason = Conflict, path, p.scanReason(skill.Name, path)
		default:
			result = installSkill(ctx, p.root, p.opts.BackupDir, p.bundle, skill, result)
		}
		if len(base.Replaced) != 0 && (result.Status == Installed || result.Status == Updated || result.Status == Unchanged) {
			result.Status = Replaced
		}
		if result.Status != Conflict || result.Reason == "" {
			return result
		}
		c := SkillConflict{Target: p.target, Skill: skill.Name, Destination: base.Path, Path: p.entry(result.ConflictPath), Reason: result.Reason}
		if slices.ContainsFunc(base.Replaced, func(r Replacement) bool { return r.Path == c.Path }) {
			return result.fail(Conflict, errors.New("the entry reappeared after its replacement"))
		}
		sum, sumErr := fingerprintPath(c.Path)
		decision, remember := p.decide(ctx, c, sum)
		switch decision {
		case Keep:
			result.Status, result.KeptPath, result.ConflictPath, result.Error = Kept, c.Path, "", ""
			if err := p.remember(remember, c, sum, sumErr); err != nil {
				result.Error = "the keep choice was not recorded: " + err.Error()
			}
			return result
		case Replace:
			if project := p.opts.Project; project != nil {
				if project.authoredUnder(c.Path) {
					return result.fail(Failed, errors.New("conflict contains a flow source"))
				}
				if err := project.untracked(ctx, c.Path); err != nil {
					return result.fail(Failed, err)
				}
			}
			r, err := Replacement{}, sumErr
			if err == nil {
				r, err = replaceEntry(ctx, p.opts.BackupDir, c, sum)
			}
			if r.BackupPath != "" {
				base.Replaced = append(base.Replaced, r)
				result.Replaced = base.Replaced
			}
			if err != nil {
				return result.fail(statusFor(err), err)
			}
			p.conflicts, p.scanErr = personalConflicts(p.target, p.roots, p.bundle)
		default:
			return result
		}
	}
}

// Discovery reports the destination itself when it is a link.
func (p *personal) scanReason(name, path string) Reason {
	if path == filepath.Join(p.roots.SkillsDir, name) {
		return ReasonUnrecognized
	}
	return ReasonDuplicate
}

// A reported SKILL.md stands for its skill directory, unless it sits
// directly in a root.
func (p *personal) entry(path string) string {
	if dir := filepath.Dir(path); filepath.Base(path) == skillFile && dir != p.roots.SkillsDir && dir != p.roots.LegacyDir {
		return dir
	}
	return path
}

// decide reports the decision and whether a keep should be remembered.
func (p *personal) decide(ctx context.Context, c SkillConflict, sum string) (Decision, bool) {
	choice := p.keepChoice(c, sum)
	switch {
	case p.opts.Conflicts == ReplaceConflicts:
		return Replace, false
	case sum != "" && slices.Contains(p.kept, choice):
		return Keep, false
	case p.opts.Conflicts == KeepConflicts:
		return Keep, true
	case p.opts.Conflicts == AskConflicts && p.opts.Ask != nil:
		decision := p.opts.Ask(ctx, c)
		return decision, decision == Keep
	}
	return Undecided, false
}

func (p *personal) keepChoice(c SkillConflict, sum string) keptChoice {
	choice := keptChoice{Target: c.Target, Skill: c.Skill, Path: c.Path, BundleVersion: p.bundle.manifest.Version, SHA256: sum}
	if p.bundle.project {
		choice.SourceDigest = p.bundle.versions[p.bundle.manifest.Version][c.Skill]
	}
	return choice
}

func (p *personal) remember(remember bool, c SkillConflict, sum string, sumErr error) error {
	if !remember {
		return nil
	}
	if sumErr != nil {
		return sumErr
	}
	choice := p.keepChoice(c, sum)
	p.kept = append(p.kept, choice)
	return recordKeep(p.opts.BackupDir, choice)
}

func loadKept(backups string) []keptChoice {
	dir, err := openDirectory(backups, false)
	if err != nil {
		return nil
	}
	defer dir.Close()
	return readKept(dir)
}

func readKept(dir *os.File) []keptChoice {
	data, err := readSkillAt(int(dir.Fd()), keptFile, false)
	var record keptRecord
	if err != nil || json.Unmarshal(data, &record) != nil || record.Version != 1 {
		return nil
	}
	return record.Kept
}

// recordKeep replaces the choice for the same entry and drops choices made
// for other bundle versions, which are asked again anyway.
func recordKeep(backups string, choice keptChoice) error {
	dir, err := openDirectory(backups, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	fd := int(dir.Fd())
	stage := ".kept-skills-" + rand.Text()
	err = unix.Flock(fd, unix.LOCK_EX)
	if err == nil {
		kept := slices.DeleteFunc(readKept(dir), func(k keptChoice) bool {
			return k.BundleVersion != choice.BundleVersion || k.Target == choice.Target && k.Skill == choice.Skill && k.Path == choice.Path
		})
		data, _ := json.Marshal(keptRecord{Version: 1, Kept: append(kept, choice)})
		err = writePrivate(dir, stage, data)
	}
	if err == nil {
		if err = unix.Renameat(fd, stage, fd, keptFile); err != nil {
			err = errors.Join(err, unix.Unlinkat(fd, stage, 0))
		}
	}
	return errors.Join(err, dir.Sync())
}

// replaceEntry sets the entry aside under a hidden name in its directory,
// checks it still has the bytes the decision was made on, copies it to a
// verified backup, and only then removes it. Any earlier failure puts the
// entry back unless its name is in use again.
func replaceEntry(ctx context.Context, backups string, c SkillConflict, sum string) (Replacement, error) {
	if err := ctx.Err(); err != nil {
		return Replacement{}, err
	}
	dir := filepath.Dir(c.Path)
	parent, err := openDirectory(dir, false)
	if err != nil {
		return Replacement{}, err
	}
	defer parent.Close()
	fd, name, hidden := int(parent.Fd()), filepath.Base(c.Path), ".shipit-replacing-"+rand.Text()
	if err := unix.Renameat(fd, name, fd, hidden); err != nil {
		return Replacement{}, pathError(err)
	}
	now, err := fingerprintAt(fd, hidden)
	if err == nil && now != sum {
		err = errChanged
	}
	var backup string
	if err == nil {
		backup, err = backupEntry(backups, c, fd, hidden, sum)
	}
	if err != nil {
		return Replacement{}, errors.Join(err, restoreEntry(fd, dir, hidden, name))
	}
	replaced := Replacement{Path: c.Path, Reason: c.Reason, BackupPath: backup}
	if err := errors.Join(removeTree(fd, hidden), parent.Sync()); err != nil {
		return replaced, fmt.Errorf("backed up to %q but could not remove %q: %v", backup, filepath.Join(dir, hidden), err)
	}
	return replaced, nil
}

func restoreEntry(parent int, dir, hidden, name string) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: its name is in use again, so the entry stays at %q", errChanged, filepath.Join(dir, hidden))
	}
	return unix.Renameat(parent, hidden, parent, name)
}

// backupEntry copies the entry to <backups>/<target>-<skill>-<random> and
// verifies the copy before reporting it.
func backupEntry(backups string, c SkillConflict, parent int, name, sum string) (string, error) {
	dir, err := openDirectory(backups, true)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	fd, copied := int(dir.Fd()), fmt.Sprintf("%s-%s-%s", c.Target, c.Skill, rand.Text())
	walk := treeWalk{hash: sha256.New()}
	if err = walk.visit(parent, name, ".", fd, copied); err == nil {
		err = verifyCopy(fd, copied, sum)
	}
	if err != nil {
		return "", errors.Join(err, removeTree(fd, copied))
	}
	return filepath.Join(backups, copied), dir.Sync()
}

func verifyCopy(parent int, name, sum string) error {
	if got, err := fingerprintAt(parent, name); got != sum {
		return errors.Join(err, errors.New("the backup does not match the entry"))
	}
	return nil
}

const (
	maxTreeEntries = 4096
	maxTreeBytes   = 64 << 20
)

func fingerprintPath(path string) (string, error) {
	parent, err := openDirectory(filepath.Dir(path), false)
	if err != nil {
		return "", err
	}
	defer parent.Close()
	return fingerprintAt(int(parent.Fd()), filepath.Base(path))
}

// fingerprintAt hashes names, permissions, file bytes and link targets of
// an entry without following links.
func fingerprintAt(parent int, name string) (string, error) {
	walk := treeWalk{hash: sha256.New()}
	if err := walk.visit(parent, name, ".", -1, ""); err != nil {
		return "", err
	}
	return hex.EncodeToString(walk.hash.Sum(nil)), nil
}

// treeWalk hashes a bounded tree and, given a destination, copies it.
type treeWalk struct {
	hash    hash.Hash
	entries int
	bytes   int64
}

func (w *treeWalk) visit(parent int, name, rel string, dst int, dstName string) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if w.entries++; w.entries > maxTreeEntries {
		return fmt.Errorf("%w: more than %d entries", errUnsafe, maxTreeEntries)
	}
	perm := uint32(stat.Mode) & 0o777
	switch stat.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return w.link(parent, name, rel, dst, dstName)
	case unix.S_IFREG:
		return w.file(parent, name, rel, perm, dst, dstName)
	case unix.S_IFDIR:
		return w.dir(parent, name, rel, perm, dst, dstName)
	}
	return fmt.Errorf("%w: %q is not a file, directory or link", errUnsafe, rel)
}

func (w *treeWalk) link(parent int, name, rel string, dst int, dstName string) error {
	buffer := make([]byte, 4096)
	n, err := unix.Readlinkat(parent, name, buffer)
	target := string(buffer[:max(n, 0)])
	fmt.Fprintf(w.hash, "link %q %q\n", rel, target)
	if err == nil && dst >= 0 {
		err = unix.Symlinkat(target, dst, dstName)
	}
	return err
}

func (w *treeWalk) file(parent int, name, rel string, perm uint32, dst int, dstName string) error {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	in := os.NewFile(uintptr(fd), name)
	defer in.Close()
	fmt.Fprintf(w.hash, "file %q %o\n", rel, perm)
	writers := []io.Writer{w.hash}
	var out *os.File
	if dst >= 0 {
		created, err := unix.Openat(dst, dstName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if err != nil {
			return err
		}
		out = os.NewFile(uintptr(created), dstName)
		defer out.Close()
		writers = append(writers, out)
	}
	n, err := io.Copy(io.MultiWriter(writers...), io.LimitReader(in, maxTreeBytes-w.bytes+1))
	fmt.Fprintf(w.hash, "\n%d\n", n)
	if w.bytes += n; w.bytes > maxTreeBytes {
		err = errors.Join(err, fmt.Errorf("%w: more than %d bytes", errUnsafe, maxTreeBytes))
	}
	if err == nil && out != nil {
		err = errors.Join(out.Chmod(fs.FileMode(perm)), out.Sync())
	}
	return err
}

func (w *treeWalk) dir(parent int, name, rel string, perm uint32, dst int, dstName string) error {
	fd, err := unix.Openat(parent, name, dirFlags, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), name)
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	slices.Sort(names)
	fmt.Fprintf(w.hash, "dir %q %o %d\n", rel, perm, len(names))
	child := -1
	if err == nil && dst >= 0 {
		if err = unix.Mkdirat(dst, dstName, 0700); err == nil {
			child, err = unix.Openat(dst, dstName, dirFlags, 0)
		}
	}
	for i := 0; err == nil && i < len(names); i++ {
		err = w.visit(fd, names[i], rel+"/"+names[i], child, names[i])
	}
	if child >= 0 {
		err = errors.Join(err, unix.Fchmod(child, perm), unix.Fsync(child), unix.Close(child))
	}
	return err
}

// removeTree removes an entry without following links. A missing entry is
// already removed.
func removeTree(parent int, name string) error {
	var stat unix.Stat_t
	err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return errors.Join(err, unix.Unlinkat(parent, name, 0))
	}
	fd, err := unix.Openat(parent, name, dirFlags, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), name)
	names, err := dir.Readdirnames(-1)
	for i := 0; err == nil && i < len(names); i++ {
		err = removeTree(fd, names[i])
	}
	return errors.Join(err, dir.Close(), unix.Unlinkat(parent, name, unix.AT_REMOVEDIR))
}
