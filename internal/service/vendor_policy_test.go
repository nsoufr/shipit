package service

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
)

const validFedoraPolicy = "[Service]\nTimeoutStopFailureMode=abort\n"

func TestTimeoutPolicyContents(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		want       bool
	}{
		{"Fedora policy", validFedoraPolicy, true},
		{"indented lines and comments", " # header\n\t; note\n\n\t[Service] \n\tTimeoutStopFailureMode=abort", true},
		{"empty", "", false},
		{"missing setting", "[Service]\n# TimeoutStopFailureMode=abort\n", false},
		{"missing section", "TimeoutStopFailureMode=abort\n", false},
		{"different shutdown policy", "[Service]\nTimeoutStopFailureMode=terminate\n", false},
		{"duplicate setting", validFedoraPolicy + "TimeoutStopFailureMode=abort\n", false},
		{"additional section", validFedoraPolicy + "[Unit]\n", false},
		{"command override", validFedoraPolicy + "ExecStart=\nExecStart=/bin/false\n", false},
		{"environment override", validFedoraPolicy + "Environment=OVERRIDE=1\n", false},
		{"service type override", validFedoraPolicy + "Type=simple\n", false},
		{"notify source override", validFedoraPolicy + "NotifyAccess=all\n", false},
		{"unknown setting", validFedoraPolicy + "FutureSetting=value\n", false},
		{"continued setting", "[Service]\nTimeoutStopFailureMode=\\\nabort\n", false},
		{"continued comment", "# ambiguous \\ \n" + validFedoraPolicy, false},
		{"invalid byte", "# \xff\n" + validFedoraPolicy, false},
		{"control byte", "# comment\x00\n" + validFedoraPolicy, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := readTimeoutPolicyContents(strings.NewReader(tc.data)); got != tc.want {
				t.Fatalf("accepted=%t, want %t for %q", got, tc.want, tc.data)
			}
		})
	}
}

func TestTimeoutPolicyReadBounds(t *testing.T) {
	prefix := validFedoraPolicy + "#"
	atLimit := prefix + strings.Repeat("x", maxUnit-len(prefix))
	if !readTimeoutPolicyContents(strings.NewReader(atLimit)) {
		t.Fatal("rejected a valid policy at the size limit")
	}
	excess := strings.NewReader(atLimit + strings.Repeat("x", maxUnit))
	if readTimeoutPolicyContents(excess) || excess.Len() != maxUnit-1 {
		t.Fatalf("invalid read past size limit, %d bytes unread", excess.Len())
	}
	if readTimeoutPolicyContents(iotest.ErrReader(errors.New("read failed"))) {
		t.Fatal("accepted a failed policy read")
	}
}

func TestTimeoutPolicyFilesystem(t *testing.T) {
	if os.Getenv("SHIPIT_DEVCONTAINER") != "1" {
		t.Fatal("Fedora policy fixture requires the Docker dev image")
	}
	if !trustedTimeoutPolicy(fedoraTimeoutPolicy) {
		t.Fatal("verified Fedora policy fixture rejected in Docker")
	}
	dir := filepath.Dir(fedoraTimeoutPolicy)
	for _, path := range []string{
		filepath.Join(dir, "missing.conf"),
		filepath.Join(fedoraTimeoutPolicy, "10-timeout-abort.conf"),
		dir,
		filepath.Join(t.TempDir(), "10-timeout-abort.conf"),
	} {
		if trustedTimeoutPolicy(path) {
			t.Errorf("accepted invalid policy source %q", path)
		}
	}
	policy := filepath.Join(t.TempDir(), filepath.Base(fedoraTimeoutPolicy))
	must(t, os.WriteFile(policy, []byte(validFedoraPolicy), 0600))
	must(t, os.Chmod(policy, 0666))
	file, err := openDefinition(policy)
	must(t, err)
	if readTimeoutPolicy(file) {
		t.Error("accepted a policy that other users can write")
	}
	must(t, file.Close())
	if readTimeoutPolicy(file) {
		t.Error("accepted a policy when descriptor metadata was unavailable")
	}
	alias := filepath.Join(t.TempDir(), filepath.Base(fedoraTimeoutPolicy))
	must(t, os.Symlink(policy, alias))
	if file, err := openDefinition(alias); err == nil {
		_ = file.Close()
		t.Error("followed a policy file symlink")
	}
}

type policyFileInfo struct {
	fs.FileInfo
	mode fs.FileMode
	uid  uint32
}

func (info policyFileInfo) Mode() fs.FileMode { return info.mode }
func (info policyFileInfo) Sys() any          { return &syscall.Stat_t{Uid: info.uid} }

func TestTimeoutPolicyOwnership(t *testing.T) {
	for _, tc := range []struct {
		mode fs.FileMode
		uid  uint32
		want bool
	}{
		{0644, 0, true},
		{0664, 0, false},
		{0646, 0, false},
		{0777 | fs.ModeSticky | fs.ModeDir, 0, false},
		{0644, 1000, false},
	} {
		if got := vendorOwned(policyFileInfo{mode: tc.mode, uid: tc.uid}); got != tc.want {
			t.Errorf("mode %v uid %d accepted=%t, want %t", tc.mode, tc.uid, got, tc.want)
		}
	}
}
