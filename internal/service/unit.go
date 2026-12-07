package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

const (
	unitName = "shipit.service"
	maxUnit  = 32 << 10
)

type DaemonPaths struct {
	Executable string
	ConfigDir  string
	DataDir    string
	RuntimeDir string
}

func renderUnit(paths DaemonPaths) ([]byte, error) {
	for _, path := range []string{paths.Executable, paths.ConfigDir, paths.DataDir, paths.RuntimeDir} {
		if !filepath.IsAbs(path) || !utf8.ValidString(path) || strings.ContainsRune(path, 0) {
			return nil, ErrPath
		}
	}
	// Systemd 262 validates the decoded executable more strictly than arguments.
	if strings.ContainsAny(paths.Executable, "'\"\\*?[") || strings.ContainsFunc(paths.Executable, func(r rune) bool {
		return asciiControl(r) || unicodeNoncharacter(r)
	}) {
		return nil, ErrExecutable
	}
	body := []byte("[Unit]\nDescription=Shipit daemon\n\n" +
		"[Service]\nType=notify\nNotifyAccess=main\nTimeoutStartSec=15s\nTimeoutStopSec=15s\n" +
		"ExecStart=" + unitWord(":"+paths.Executable) + " --config-dir " + unitWord(paths.ConfigDir) +
		" --data-dir " + unitWord(paths.DataDir) + " --runtime-dir " + unitWord(paths.RuntimeDir) + " daemon --systemd-notify\n\n" +
		"[Install]\nWantedBy=default.target\n")
	content := append(managedHeader(body), body...)
	if len(content) > maxUnit {
		return nil, ErrPath
	}
	return content, nil
}

func unitWord(value string) string {
	value = strings.ReplaceAll(value, "%", "%%")
	var word strings.Builder
	word.WriteByte('"')
	start := 0
	for offset, r := range value {
		if r <= 0xffff || !unicodeNoncharacter(r) {
			continue
		}
		// systemd rejects supplementary noncharacters in \U escapes. Its
		// \x escapes preserve each original UTF-8 byte.
		quoted := strconv.Quote(value[start:offset])
		word.WriteString(quoted[1 : len(quoted)-1])
		start = offset + utf8.UTFMax
		for _, b := range []byte(value[offset:start]) {
			fmt.Fprintf(&word, `\x%02x`, b)
		}
	}
	word.WriteString(strconv.Quote(value[start:])[1:])
	return word.String()
}

func asciiControl(r rune) bool { return r < ' ' || r == 127 }

func unicodeNoncharacter(r rune) bool {
	return r >= 0xfdd0 && r <= 0xfdef || r&0xfffe == 0xfffe
}

func managedHeader(body []byte) []byte {
	return fmt.Appendf(nil, "# Shipit managed unit v1 sha256=%x\n", sha256.Sum256(body))
}

// UnitDir selects the user manager's persistent unit directory. Overrides
// must be known to the manager independently of this CLI.
func UnitDir(explicit string) (string, error) {
	return unitDir(explicit, os.Getenv("XDG_CONFIG_HOME"), os.UserHomeDir)
}

func unitDir(explicit, xdg string, homeDir func() (string, error)) (string, error) {
	path := explicit
	if path == "" {
		if !filepath.IsAbs(xdg) {
			home, err := homeDir()
			if err != nil || !filepath.IsAbs(home) {
				return "", ErrPath
			}
			xdg = strings.TrimSuffix(home, "/") + "/.config"
		}
		path = strings.TrimSuffix(xdg, "/") + "/systemd/user"
	}
	return checkedUnitDir(path)
}

func checkedUnitDir(path string) (string, error) {
	if !filepath.IsAbs(path) || path == "/" || path != filepath.Clean(path) ||
		!utf8.ValidString(path) || strings.ContainsFunc(path, asciiControl) {
		return "", ErrPath
	}
	return path, nil
}

// Only root or the calling user may control ancestors. A sticky shared
// ancestor protects entries owned by either trusted user.
func checkUnitDirectory(path string, create bool) (fs.FileInfo, error) {
	if parent := filepath.Dir(path); parent != path {
		if _, err := checkUnitDirectory(parent, create); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(path)
	if create && errors.Is(err, fs.ErrNotExist) {
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return nil, err
	}
	owner := int(info.Sys().(*syscall.Stat_t).Uid)
	if !info.IsDir() || owner != 0 && owner != os.Geteuid() ||
		info.Mode().Perm()&0022 != 0 && info.Mode()&os.ModeSticky == 0 {
		return nil, ErrPath
	}
	return info, nil
}

func ownedUnitDirectory(path string, create bool) error {
	info, err := checkUnitDirectory(path, create)
	if err != nil {
		return err
	}
	if int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() || info.Mode().Perm()&0022 != 0 {
		return ErrPath
	}
	return nil
}

// readUnit returns nil content when the path is absent. It refuses altered
// definitions and files that may be aliases or controlled by another user.
func readUnit(path string) ([]byte, error) {
	return readDefinition(path, readManagedUnit)
}

func readDefinition(path string, read func(*os.File) ([]byte, error)) ([]byte, error) {
	if err := ownedUnitDirectory(filepath.Dir(path), false); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, errors.Join(ErrUnitFile, err)
	}
	file, err := openDefinition(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case errors.Is(err, unix.ELOOP):
		return nil, ErrConflict
	case err != nil:
		return nil, errors.Join(ErrUnitFile, err)
	}
	defer file.Close()
	return read(file)
}

func openDefinition(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}

func readManagedUnit(file *os.File) ([]byte, error) {
	data, err := readOwnedDefinitionData(file)
	if err != nil {
		return nil, err
	}
	header, body, _ := bytes.Cut(data, []byte("\n"))
	if !bytes.Equal(header, bytes.TrimSuffix(managedHeader(body), []byte("\n"))) {
		return nil, ErrConflict
	}
	return data, nil
}

func readOwnedDefinitionData(file *os.File) ([]byte, error) {
	return readPrivateDefinitionData(file, ErrConflict)
}

func readPrivateDefinitionData(file *os.File, twoLinkErr error) ([]byte, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, errors.Join(ErrUnitFile, err)
	}
	stat := info.Sys().(*syscall.Stat_t)
	if info.Mode() != 0600 || int(stat.Uid) != os.Geteuid() {
		return nil, ErrConflict
	}
	switch stat.Nlink {
	case 1:
	case 2:
		return nil, twoLinkErr
	default:
		return nil, ErrConflict
	}
	data, err := io.ReadAll(io.LimitReader(file, maxUnit+1))
	if err != nil {
		return nil, errors.Join(ErrUnitFile, err)
	}
	if len(data) > maxUnit {
		return nil, ErrConflict
	}
	return data, nil
}

func publishUnit(ctx context.Context, path string, data []byte, writeStage func(*os.File, []byte) error) (published bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	dir := filepath.Dir(path)
	if err := ownedUnitDirectory(dir, true); err != nil {
		return false, errors.Join(ErrUnitFile, err)
	}
	stage, err := os.CreateTemp(dir, ".shipit-unit-*")
	if err != nil {
		return false, errors.Join(ErrUnitFile, err)
	}
	defer func() {
		if removeErr := os.Remove(stage.Name()); removeErr != nil {
			err = errors.Join(ErrUnitFile, err, removeErr)
		}
	}()

	if err := writeStage(stage, data); err != nil {
		return false, errors.Join(ErrUnitFile, err)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := os.Link(stage.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, ErrConflict
		}
		return false, errors.Join(ErrUnitFile, err)
	}
	return true, nil
}

func writeUnitStage(stage *os.File, data []byte) (err error) {
	defer func() { err = errors.Join(err, stage.Close()) }()
	if err := stage.Chmod(0600); err != nil {
		return err
	}
	if _, err := stage.Write(data); err != nil {
		return err
	}
	return stage.Sync()
}
