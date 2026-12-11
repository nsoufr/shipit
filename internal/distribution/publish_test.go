package distribution_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// publishFixture is a temporary Git repository with a tagged commit, a local
// release directory for it and a fake gh.
type publishFixture struct {
	t                  *testing.T
	repo, bin, ghRoot  string
	commit, releaseDir string
	extraEnv           []string
}

func newPublishFixture(t *testing.T, tag string) *publishFixture {
	t.Helper()
	root := t.TempDir()
	f := &publishFixture{t: t, repo: filepath.Join(root, "repo"), bin: filepath.Join(root, "bin"), ghRoot: filepath.Join(root, "gh")}
	toolDir(t, f.bin)
	uname, err := exec.LookPath("uname")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(uname, filepath.Join(f.bin, "uname")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.bin, "gh"), ghStub, 0o755)
	writeFile(t, filepath.Join(f.ghRoot, "repo"), testRepo+"\n", 0o644)
	writeFile(t, filepath.Join(f.ghRoot, "authenticated"), "", 0o644)
	installer := readFile(t, filepath.Join(repoRoot(t), "scripts", "install.sh"))
	writeFile(t, filepath.Join(f.repo, "scripts", "install.sh"), installer, 0o755)
	writeFile(t, filepath.Join(f.repo, ".gitignore"), "/bin/\n", 0o644)
	f.git("init", "--quiet", "--initial-branch=main")
	f.git("add", ".")
	f.git("commit", "--quiet", "-m", "Initial")
	if tag != "" {
		f.git("tag", "-a", tag, "-m", "Release "+tag)
	}
	f.commit = strings.TrimSpace(f.git("rev-parse", "HEAD"))
	f.writeRelease(strings.TrimPrefix(tag, "v"), tag)
	return f
}

func (f *publishFixture) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid",
		"-c", "commit.gpgSign=false", "-c", "tag.gpgSign=false"}, args...)...)
	cmd.Dir = f.repo
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// writeRelease writes what make release produces for the fixture commit.
func (f *publishFixture) writeRelease(version, tag string) {
	r := newRelease(tag)
	r.assets["RELEASE.txt"] = []byte(strings.Replace(string(r.assets["RELEASE.txt"]),
		"commit="+strings.Repeat("a", 40), "commit="+f.commit, 1))
	r.sign()
	f.releaseDir = filepath.Join(f.repo, "bin", "releases", version+"-"+f.commit)
	for name, data := range r.assets {
		mode := os.FileMode(0o644)
		if strings.HasPrefix(name, "shipit-") {
			mode = 0o755
		}
		writeFile(f.t, filepath.Join(f.releaseDir, name), string(data), mode)
	}
}

func (f *publishFixture) run(env ...string) result {
	f.t.Helper()
	cmd := exec.Command("bash", filepath.Join(repoRoot(f.t), "scripts", "publish.sh"))
	cmd.Dir = f.repo
	cmd.Env = append([]string{"PATH=" + f.bin, "LC_ALL=C", "FAKE_GH=" + f.ghRoot, "REPO=" + testRepo,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "TMPDIR=" + f.t.TempDir(),
		"SHIPIT_STUB_STATE=" + f.t.TempDir()}, env...)
	cmd.Env = append(cmd.Env, f.extraEnv...)
	out, err := cmd.CombinedOutput()
	f.t.Logf("publish.sh %v\n%s", env, out)
	return result{output: string(out), err: err}
}

func (f *publishFixture) ghCalls() string {
	data, _ := os.ReadFile(filepath.Join(f.ghRoot, "calls"))
	return string(data)
}

func (f *publishFixture) assertNoWrite(r result, message string) {
	f.t.Helper()
	if r.exitCode() == 0 {
		f.t.Fatalf("publish unexpectedly succeeded:\n%s", r.output)
	}
	assertContains(f.t, r.output, message)
	for _, write := range []string{"release create", "release edit"} {
		if strings.Contains(f.ghCalls(), write) {
			f.t.Fatalf("a refused publish ran gh %s:\n%s", write, f.ghCalls())
		}
	}
}

func (f *publishFixture) published() string {
	return filepath.Join(f.ghRoot, "releases", "v1.2.3")
}

func assertSameAssets(t *testing.T, published, releaseDir, installer string) {
	t.Helper()
	entries, err := os.ReadDir(published)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	want := "RELEASE.txt SHA256SUMS install.sh shipit-darwin-amd64 shipit-darwin-arm64 shipit-linux-amd64 shipit-linux-arm64"
	if strings.Join(names, " ") != want {
		t.Fatalf("published assets = %v, want %s", names, want)
	}
	for _, name := range names {
		source := filepath.Join(releaseDir, name)
		if name == "install.sh" {
			source = installer
		}
		if readFile(t, filepath.Join(published, name)) != readFile(t, source) {
			t.Fatalf("published %s differs from the verified release", name)
		}
	}
}

func TestPublishCreatesDraftThenPublishes(t *testing.T) {
	f := newPublishFixture(t, "v1.2.3")
	res := f.run("VERSION=v1.2.3")
	if res.exitCode() != 0 {
		t.Fatalf("publish failed: %v", res.err)
	}
	installer := filepath.Join(f.repo, "scripts", "install.sh")
	assertSameAssets(t, f.published(), f.releaseDir, installer)
	if readFile(t, filepath.Join(f.ghRoot, "meta", "v1.2.3.draft")) != "true\n" {
		t.Fatal("publish without PUBLISH=1 did not create a draft")
	}
	assertContains(t, f.ghCalls(), "auth status", "release create v1.2.3 --repo "+testRepo+" --verify-tag --title Shipit 1.2.3")
	assertContains(t, res.output, "draft")

	again := f.run("VERSION=v1.2.3")
	if again.exitCode() != 0 {
		t.Fatalf("idempotent publish failed: %v", again.err)
	}
	assertContains(t, again.output, "already has these assets")
	if strings.Count(f.ghCalls(), "release create") != 1 {
		t.Fatal("an identical rerun created the release again")
	}

	published := f.run("VERSION=v1.2.3", "PUBLISH=1")
	if published.exitCode() != 0 {
		t.Fatalf("publishing the draft failed: %v", published.err)
	}
	if readFile(t, filepath.Join(f.ghRoot, "meta", "v1.2.3.draft")) != "false\n" {
		t.Fatal("PUBLISH=1 did not publish the existing draft")
	}
	assertContains(t, f.ghCalls(), "release edit v1.2.3 --repo "+testRepo+" --draft=false")
}

func TestPublishDirectly(t *testing.T) {
	f := newPublishFixture(t, "v1.2.3")
	res := f.run("VERSION=v1.2.3", "PUBLISH=1")
	if res.exitCode() != 0 {
		t.Fatalf("publish failed: %v", res.err)
	}
	if readFile(t, filepath.Join(f.ghRoot, "meta", "v1.2.3.draft")) != "false\n" {
		t.Fatal("PUBLISH=1 created a draft")
	}
	if strings.Contains(f.ghCalls(), "--draft") {
		t.Fatalf("PUBLISH=1 passed --draft: %s", f.ghCalls())
	}
}

func TestPublishRefusesDifferentExistingAssets(t *testing.T) {
	f := newPublishFixture(t, "v1.2.3")
	if res := f.run("VERSION=v1.2.3"); res.exitCode() != 0 {
		t.Fatalf("publish failed: %v", res.err)
	}
	writeFile(t, filepath.Join(f.published(), "shipit-linux-amd64"), "different", 0o755)
	before := readFile(t, filepath.Join(f.published(), "shipit-linux-amd64"))
	res := f.run("VERSION=v1.2.3", "PUBLISH=1")
	if res.exitCode() == 0 {
		t.Fatal("publish over different assets succeeded")
	}
	assertContains(t, res.output, "already exists with different assets")
	if strings.Count(f.ghCalls(), "release create") != 1 || strings.Contains(f.ghCalls(), "release edit") {
		t.Fatalf("a refused publish wrote to the release: %s", f.ghCalls())
	}
	if readFile(t, filepath.Join(f.published(), "shipit-linux-amd64")) != before {
		t.Fatal("a refused publish replaced an asset")
	}

	// A missing or extra asset is also a different set.
	if err := os.Remove(filepath.Join(f.published(), "install.sh")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.published(), "shipit-linux-amd64"), readFile(t, filepath.Join(f.releaseDir, "shipit-linux-amd64")), 0o755)
	res = f.run("VERSION=v1.2.3")
	if res.exitCode() == 0 {
		t.Fatal("publish over a missing asset succeeded")
	}
	assertContains(t, res.output, "already exists with different assets")
	if strings.Count(f.ghCalls(), "release create") != 1 || strings.Contains(f.ghCalls(), "release edit") || exists(filepath.Join(f.published(), "install.sh")) {
		t.Fatalf("a refused publish wrote to the release: %s", f.ghCalls())
	}
}

func TestPublishRefusals(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(f *publishFixture)
		env     []string
		message string
	}{
		{"missing version", nil, nil, "VERSION=vX.Y.Z"},
		{"malformed version", nil, []string{"VERSION=1.2.3"}, "VERSION=vX.Y.Z"},
		{"prerelease version", nil, []string{"VERSION=v1.2.3-rc1"}, "VERSION=vX.Y.Z"},
		{"bad PUBLISH", nil, []string{"VERSION=v1.2.3", "PUBLISH=yes"}, "PUBLISH"},
		{"bad repo", nil, []string{"VERSION=v1.2.3", "REPO=nope"}, "REPO"},
		{"untracked file", func(f *publishFixture) {
			writeFile(t, filepath.Join(f.repo, "stray.txt"), "x", 0o644)
		}, []string{"VERSION=v1.2.3"}, "Publish requires a clean checkout."},
		{"modified file", func(f *publishFixture) {
			writeFile(t, filepath.Join(f.repo, "scripts", "install.sh"), "#!/bin/sh\n", 0o755)
		}, []string{"VERSION=v1.2.3"}, "Publish requires a clean checkout."},
		{"missing tag", nil, []string{"VERSION=v1.2.4"}, "v1.2.4 must be an annotated tag"},
		{"lightweight tag", func(f *publishFixture) {
			f.git("tag", "v1.2.4")
		}, []string{"VERSION=v1.2.4"}, "v1.2.4 must be an annotated tag"},
		{"HEAD is not the tag", func(f *publishFixture) {
			f.git("commit", "--quiet", "--allow-empty", "-m", "Later")
		}, []string{"VERSION=v1.2.3"}, "HEAD is not at v1.2.3"},
		{"missing release", func(f *publishFixture) {
			if err := os.RemoveAll(f.releaseDir); err != nil {
				t.Fatal(err)
			}
		}, []string{"VERSION=v1.2.3"}, "make release"},
		{"checksum mismatch", func(f *publishFixture) {
			writeFile(t, filepath.Join(f.releaseDir, "shipit-darwin-arm64"), "tampered", 0o755)
		}, []string{"VERSION=v1.2.3"}, "Release checksums do not verify"},
		{"extra file", func(f *publishFixture) {
			writeFile(t, filepath.Join(f.releaseDir, "notes.txt"), "x", 0o644)
		}, []string{"VERSION=v1.2.3"}, "exactly the four executables, RELEASE.txt and SHA256SUMS"},
		{"incomplete inventory", func(f *publishFixture) {
			sums := readFile(t, filepath.Join(f.releaseDir, "SHA256SUMS"))
			writeFile(t, filepath.Join(f.releaseDir, "SHA256SUMS"), strings.SplitAfterN(sums, "\n", 2)[1], 0o644)
		}, []string{"VERSION=v1.2.3"}, "exactly one entry"},
		{"manifest for another version", func(f *publishFixture) {
			f.git("tag", "-a", "v1.2.4", "-m", "Other")
			f.writeRelease("1.2.4", "v1.2.3")
		}, []string{"VERSION=v1.2.4"}, "RELEASE.txt does not record v1.2.4"},
		{"executable version", func(f *publishFixture) {
			native := filepath.Join(f.releaseDir, "shipit-"+runtime.GOOS+"-"+runtime.GOARCH)
			writeFile(t, native, strings.Replace(readFile(t, native), "printf 'shipit %s\\n' \"$reported\"", "printf 'shipit 9.9.9\\n'", 1), 0o755)
			f.resign()
		}, []string{"VERSION=v1.2.3"}, "does not report shipit 1.2.3"},
		{"gh not authenticated", func(f *publishFixture) {
			if err := os.Remove(filepath.Join(f.ghRoot, "authenticated")); err != nil {
				t.Fatal(err)
			}
		}, []string{"VERSION=v1.2.3"}, "gh auth login"},
		{"gh missing", func(f *publishFixture) {
			if err := os.Remove(filepath.Join(f.bin, "gh")); err != nil {
				t.Fatal(err)
			}
		}, []string{"VERSION=v1.2.3"}, "requires gh"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublishFixture(t, "v1.2.3")
			if tc.setup != nil {
				tc.setup(f)
			}
			f.assertNoWrite(f.run(tc.env...), tc.message)
			if exists(f.published()) {
				t.Fatal("a refused publish created the release")
			}
		})
	}
}

// resign recomputes SHA256SUMS after a deliberate executable change.
func (f *publishFixture) resign() {
	r := release{assets: map[string][]byte{}}
	for _, name := range []string{"RELEASE.txt", "shipit-linux-amd64", "shipit-linux-arm64", "shipit-darwin-amd64", "shipit-darwin-arm64"} {
		r.assets[name] = []byte(readFile(f.t, filepath.Join(f.releaseDir, name)))
	}
	r.sign()
	writeFile(f.t, filepath.Join(f.releaseDir, "SHA256SUMS"), string(r.assets["SHA256SUMS"]), 0o644)
}
