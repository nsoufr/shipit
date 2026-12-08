package daemon

import (
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/contribyard/shipit/internal/tracking/todoist"
	"golang.org/x/sys/unix"
)

const oauthRecordLimit = 16 << 10

var errOAuthDurability = errors.New("Todoist credential durability is unconfirmed")

type oauthCredential struct {
	RedirectPort int                `json:"redirect_port,omitempty"`
	ClientID     string             `json:"client_id,omitempty"`
	Account      todoist.ResourceID `json:"account,omitempty"`
	Mode         string             `json:"mode,omitempty"`
	Token        oauthToken         `json:"token,omitzero"`
	Expires      time.Time          `json:"expires,omitzero"`
}

func (c oauthCredential) valid() bool {
	if c.ClientID == "" && c.RedirectPort != 0 || c.ClientID != "" && (!validOAuthClientID(c.ClientID) || c.RedirectPort < 1 || c.RedirectPort > 65535) {
		return false
	}
	switch c.Mode {
	case "":
		return c.Account == "" && c.Token == (oauthToken{}) && c.Expires.IsZero()
	case "personal_token":
		return c.Account != "" && c.Token == (oauthToken{}) && c.Expires.IsZero()
	case "oauth":
		return c.ClientID != "" && c.Account != "" && c.Token.valid() && !c.Expires.IsZero()
	case "reconnect_required":
		return c.ClientID != "" && c.Account != "" && c.Token == (oauthToken{}) && c.Expires.IsZero()
	default:
		return false
	}
}

func (m *todoistAuth) credentialDirectory() (*os.File, error) {
	if !validPath(m.dataDir) {
		return nil, todoist.ErrCredential
	}
	if _, err := directory(filepath.Dir(m.dataDir), false); err != nil {
		return nil, todoist.ErrCredential
	}
	fd, err := unix.Open(m.dataDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, todoist.ErrCredential
	}
	dir := os.NewFile(uintptr(fd), m.dataDir)
	info, err := dir.Stat()
	if err != nil || !owned(info) || info.Mode().Perm()&0022 != 0 {
		_ = dir.Close()
		return nil, todoist.ErrCredential
	}
	return dir, nil
}

func readOAuthCredential(dir *os.File, name string) (oauthCredential, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return oauthCredential{}, nil
	}
	if err != nil {
		return oauthCredential{}, todoist.ErrCredential
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !owned(info) || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 ||
		info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return oauthCredential{}, todoist.ErrCredential
	}

	raw, err := io.ReadAll(io.LimitReader(file, oauthRecordLimit+1))
	var record oauthCredential
	if err != nil || len(raw) > oauthRecordLimit ||
		json.Unmarshal(raw, &record, json.RejectUnknownMembers(true)) != nil || !record.valid() {
		return oauthCredential{}, todoist.ErrCredential
	}
	return record, nil
}

func (m *todoistAuth) readCredential() (oauthCredential, error) {
	dir, err := m.credentialDirectory()
	if err != nil {
		return oauthCredential{}, err
	}
	defer dir.Close()
	return readOAuthCredential(dir, m.filename)
}

// The record lives separately from retained bbolt pages and workflow events.
func (m *todoistAuth) writeCredential(record oauthCredential) error {
	dir, err := m.credentialDirectory()
	if err != nil {
		return err
	}
	defer dir.Close()
	if _, err := readOAuthCredential(dir, m.filename); err != nil {
		return err
	}

	name := "." + m.filename + ".next"
	// A process interruption can leave a staged private file. The database
	// owner is the only process that uses this name.
	if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return todoist.ErrCredential
	}
	dirFD := int(dir.Fd())
	fd, err := unix.Openat(dirFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return todoist.ErrCredential
	}
	defer unix.Unlinkat(dirFD, name, 0)
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	if json.MarshalWrite(file, record) != nil || file.Sync() != nil || file.Close() != nil ||
		unix.Renameat(dirFD, name, dirFD, m.filename) != nil {
		return todoist.ErrCredential
	}
	if m.syncCredentialDir(dir) != nil {
		return errOAuthDurability
	}
	return nil
}

func validOAuthClientID(id string) bool {
	return strings.HasPrefix(id, "tdd_") && len(id) <= 256 && len(id) > 4 &&
		!strings.ContainsFunc(id, func(r rune) bool {
			return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-')
		})
}

func fixtureOAuthFilename(origin string) string {
	digest := oauthDigest(origin)
	return fmt.Sprintf("todoist-oauth-fixture-%s.json", digest)
}
