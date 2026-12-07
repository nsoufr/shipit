package service

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const fedoraTimeoutPolicy = "/usr/lib/systemd/user/service.d/10-timeout-abort.conf"

func trustedTimeoutPolicy(path string) bool {
	if !vendorPolicyDirectory(filepath.Dir(path)) {
		return false
	}
	file, err := openDefinition(path)
	if err != nil {
		return false
	}
	defer file.Close()
	return readTimeoutPolicy(file)
}

func vendorPolicyDirectory(path string) bool {
	parent := filepath.Dir(path)
	if parent != path && !vendorPolicyDirectory(parent) {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && vendorOwned(info)
}

func vendorOwned(info fs.FileInfo) bool {
	return info.Sys().(*syscall.Stat_t).Uid == 0 && info.Mode().Perm()&0022 == 0
}

func readTimeoutPolicy(file *os.File) bool {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !vendorOwned(info) || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return false
	}
	return readTimeoutPolicyContents(file)
}

func readTimeoutPolicyContents(reader io.Reader) bool {
	data, err := io.ReadAll(io.LimitReader(reader, maxUnit+1))
	return err == nil && len(data) <= maxUnit && validTimeoutPolicy(data)
}

// Accept only the two lines of Fedora's shutdown policy, with ASCII blank
// lines and comments. Reject continuations and controls rather than trying
// to interpret the general systemd file syntax.
func validTimeoutPolicy(data []byte) bool {
	expected := [...]string{"[Service]", "TimeoutStopFailureMode=abort"}
	matched := 0
	for raw := range strings.SplitSeq(string(data), "\n") {
		line := strings.Trim(raw, " \t")
		if strings.HasSuffix(line, `\`) || strings.ContainsFunc(line, func(r rune) bool {
			return r < ' ' && r != '\t' || r > '~'
		}) {
			return false
		}
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if matched == len(expected) || line != expected[matched] {
			return false
		}
		matched++
	}
	return matched == len(expected)
}
