package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

func TestTaskEvidenceCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	owner := strings.Repeat("7", 64)
	scope := []string{"--project-id", owner}
	successJSON[tracking.Project](t, f, append([]string{"project", "create", "--name", "Evidence"}, scope...)...)
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Evidence", "--original-report", "Original"}, scope...)...)
	scope = append(scope, "--task-id", string(task.ID))
	args := func(group, action string, options ...string) []string {
		return append(append([]string{"task", group, action}, scope...), options...)
	}

	first := successJSON[tracking.Comment](t, f, args("comment", "add", "--body", "Review\n\x1b[2J", "--source", "human", "--author", "Reviewer", "--reference", "review-1")...)
	second := successJSON[tracking.Comment](t, f, args("comment", "add", "--body", "Follow-up")...)
	if first.Provenance != (tracking.Provenance{Source: tracking.SourceHuman, Author: "Reviewer", Reference: "review-1"}) || second.Provenance.Source != tracking.SourceUnknown {
		t.Fatalf("provenance = %+v / %+v", first.Provenance, second.Provenance)
	}
	comment := successJSON[tracking.Comment](t, f, args("comment", "get", "--comment-id", string(first.ID))...)
	if comment != first {
		t.Fatalf("comment = %+v, want %+v", comment, first)
	}
	text := f.call(t, args("comment", "get", "--comment-id", string(first.ID))...)
	if text.code != 0 || !strings.Contains(text.out, "Review") || !strings.Contains(text.out, "review-1") {
		t.Fatalf("human comment = %+v", text)
	}
	assertSafeText(t, text.out)
	comments := successJSON[tracking.Page[tracking.Comment]](t, f, args("comment", "list", "--limit", "1")...)
	nextComments := successJSON[tracking.Page[tracking.Comment]](t, f, args("comment", "list", "--cursor", comments.NextCursor)...)
	if len(comments.Items) != 1 || comments.NextCursor == "" || len(nextComments.Items) != 1 ||
		nextComments.NextCursor != "" || comments.Items[0].ID >= nextComments.Items[0].ID {
		t.Fatalf("comment pages = %+v / %+v", comments, nextComments)
	}

	body := bytes.Repeat([]byte{0x00, 0xff, '\n', '\r', 0x10}, 950_000)
	input := filepath.Join(f.root, "bundle.bin")
	if err := os.WriteFile(input, body, 0600); err != nil {
		t.Fatal(err)
	}
	firstVersion := successJSON[tracking.ArtifactVersion](t, f, args("artifact", "create", "--title", "Binary", "--input", input, "--source", "harness", "--reference", "run-1")...)
	if firstVersion.Version != 1 || firstVersion.Size != int64(len(body)) ||
		firstVersion.SHA256 != fmt.Sprintf("%x", sha256.Sum256(body)) || firstVersion.Provenance.Source != tracking.SourceHarness {
		t.Fatalf("first version = %+v", firstVersion)
	}
	if err := os.WriteFile(input, nil, 0600); err != nil {
		t.Fatal(err)
	}
	id := []string{"--artifact-id", string(firstVersion.ID)}
	secondVersion := successJSON[tracking.ArtifactVersion](t, f, args("artifact", "append", append(append([]string{}, id...), "--title", "Empty", "--input", input)...)...)
	if secondVersion.ID != firstVersion.ID || secondVersion.Version != 2 || secondVersion.Size != 0 ||
		secondVersion.SHA256 != fmt.Sprintf("%x", sha256.Sum256(nil)) {
		t.Fatalf("second version = %+v", secondVersion)
	}
	head := successJSON[tracking.Page[tracking.ArtifactVersion]](t, f, args("artifact", "list")...)
	versions := successJSON[tracking.Page[tracking.ArtifactVersion]](t, f, args("artifact", "versions", append(append([]string{}, id...), "--limit", "1")...)...)
	nextVersions := successJSON[tracking.Page[tracking.ArtifactVersion]](t, f, args("artifact", "versions", append(append([]string{}, id...), "--cursor", versions.NextCursor)...)...)
	if len(head.Items) != 1 || head.Items[0] != secondVersion ||
		len(versions.Items) != 1 || versions.Items[0] != firstVersion || versions.NextCursor == "" ||
		len(nextVersions.Items) != 1 || nextVersions.Items[0] != secondVersion || nextVersions.NextCursor != "" {
		t.Fatalf("history = %+v / %+v / %+v", head, versions, nextVersions)
	}

	stop(os.Interrupt)
	stop = f.startDaemon(t, "daemon")
	defer stop(os.Interrupt)
	exact := append(append([]string{}, id...), "--version", "1")
	if got := successJSON[tracking.ArtifactVersion](t, f, args("artifact", "get", exact...)...); got != firstVersion {
		t.Fatalf("historical metadata after restart = %+v", got)
	}
	output := filepath.Join(f.root, "export-備考.bin")
	export := args("artifact", "export", append(append([]string{}, exact...), "--output", output)...)
	got := f.call(t, append([]string{"--json"}, export...)...)
	if got.code != 0 || got.errOut != "" || len(got.out) > 2000 || !strings.Contains(got.out, firstVersion.SHA256) || !strings.Contains(got.out, output) {
		t.Fatalf("export metadata = %+v", got)
	}
	if got := f.call(t, append([]string{"--json"}, export...)...); got.code == 0 {
		t.Fatal("overwriting an existing export succeeded")
	}
	actual, err := os.ReadFile(output)
	if err != nil || !bytes.Equal(actual, body) {
		t.Fatalf("historical body after restart or existing-file attempt: %d bytes, error %v", len(actual), err)
	}
	t.Run("non-UTF-8 output", func(t *testing.T) {
		output := filepath.Join(f.root, "export-\xff.bin")
		badExport := args("artifact", "export", append(append([]string{}, exact...), "--output", output)...)
		jsonError(t, f.call(t, append([]string{"--json"}, badExport...)...), 1, "artifact_output")
		entries, err := os.ReadDir(f.root)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.Name() == filepath.Base(output) || strings.HasPrefix(entry.Name(), ".shipit-export-") {
				t.Fatalf("invalid export left %q", entry.Name())
			}
		}
	})
	current := successJSON[tracking.Task](t, f, append([]string{"task", "get"}, scope...)...)
	if !reflect.DeepEqual(current, task) {
		t.Fatalf("task changed after evidence: %+v / %+v", current, task)
	}
	for _, test := range []struct{ group, action, want string }{
		{"comment", "list", "Comment "},
		{"artifact", "list", "Artifact "},
		{"artifact", "get", "SHA-256:"},
	} {
		options := []string{}
		if test.action == "get" {
			options = exact
		}
		human := f.call(t, args(test.group, test.action, options...)...)
		if human.code != 0 || !strings.Contains(human.out, test.want) {
			t.Fatalf("human result %s %s = %+v", test.group, test.action, human)
		}
		assertSafeText(t, human.out)
	}
	cmd := f.command(t, append([]string{"--json"}, args("artifact", "export", append(append([]string{}, exact...), "--output", "closed.bin")...)...)...)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = closedReaderPipe(t), &stderr
	jsonError(t, cliResult{code: startPipeCommand(t, cmd)(), errOut: stderr.String()}, 1, "artifact_export_published")
	if published, err := os.ReadFile(filepath.Join(f.root, "closed.bin")); err != nil || !bytes.Equal(published, body) {
		t.Fatalf("verified export with closed stdout = %d bytes, %v", len(published), err)
	}
}

func TestArtifactCLILostAcknowledgmentAndInterruptedExport(t *testing.T) {
	f := newCLIFixture(t)
	stop := f.startDaemon(t, "daemon")
	defer stop(os.Interrupt)
	owner := strings.Repeat("6", 64)
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", owner, "--name", "Evidence")
	task := successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", "Fault fixture")
	scope := []string{"--project-id", owner, "--task-id", string(task.ID)}

	body := "artifact\x00\xff\n"
	input := filepath.Join(f.root, "input")
	if err := os.WriteFile(input, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	proxy, listener := f.withPeer(t, "lose")
	await := servePeer(t, listener, func(client *net.UnixConn, req requestFrame) error {
		if req.Method != "artifact.create" {
			return fmt.Errorf("unexpected upload method %q", req.Method)
		}
		addr := &net.UnixAddr{Net: "unix", Name: filepath.Join(f.run, "shipit.sock")}
		upstream, err := net.DialUnix("unix", nil, addr)
		if err != nil {
			return err
		}
		defer upstream.Close()
		_ = upstream.SetDeadline(time.Now().Add(4 * time.Second))
		if _, err := upstream.Write(req.raw); err != nil {
			return err
		}
		reader := bufio.NewReader(upstream)
		ready, err := reader.ReadBytes('\n')
		if err != nil {
			return err
		}
		if _, err := client.Write(ready); err != nil {
			return err
		}
		if _, err := io.Copy(upstream, client); err != nil {
			return err
		}
		if err := upstream.CloseWrite(); err != nil {
			return err
		}
		reply, err := reader.ReadString('\n')
		if err == nil && !strings.Contains(reply, "\"result\"") {
			err = fmt.Errorf("upload did not commit: %s", reply)
		}
		return err // Drop the acknowledgment after confirming the real commit.
	})
	upload := append([]string{"--json", "task", "artifact", "create", "--title", "Lost ACK", "--input", input}, scope...)
	jsonError(t, proxy.call(t, upload...), 7, "uncertain_write")
	await()
	page := successJSON[tracking.Page[tracking.ArtifactVersion]](t, f, append([]string{"task", "artifact", "list"}, scope...)...)
	if len(page.Items) != 1 || page.Items[0].Title != "Lost ACK" || page.Items[0].Version != 1 ||
		page.Items[0].SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) {
		t.Fatalf("reconciliation after lost upload acknowledgment: %+v", page)
	}
	version := page.Items[0]

	output := filepath.Join(f.root, "output")
	export := append([]string{"--json", "task", "artifact", "export", "--artifact-id", string(version.ID), "--version", "1", "--output", output}, scope...)
	proxy, listener = f.withPeer(t, "broken")
	tests := []string{
		body[:2],
		strings.Repeat("x", len(body)) + "shipit-artifact-complete\n",
		body + "shipit-artifact-complete\nx",
		body + "shipit-artifact-completX\n",
	}
	steps := make([]func(*net.UnixConn, requestFrame) error, 0, len(tests)+1)
	for _, stream := range tests {
		steps = append(steps, func(conn *net.UnixConn, req requestFrame) error {
			header, err := json.Marshal(map[string]any{"version": 1, "result": version})
			if err != nil {
				return err
			}
			// One write deliberately lets the client prefetch body bytes.
			_, err = conn.Write(append(append(header, '\n'), stream...))
			return err
		})
	}
	reached := make(chan error, 1)
	steps = append(steps, func(conn *net.UnixConn, req requestFrame) error {
		if err := json.NewEncoder(conn).Encode(map[string]any{"version": 1, "result": version}); err != nil {
			reached <- err
			return err
		}
		_, err := io.WriteString(conn, body[:2])
		reached <- err
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, conn)
		if errors.Is(err, syscall.ECONNRESET) {
			// An interrupted peer can close with unread partial response bytes.
			return nil
		}
		return err
	})
	await = servePeer(t, listener, steps...)
	for range tests {
		jsonError(t, proxy.call(t, export...), 1, "protocol_error")
		assertNoExport(t, f.root, output)
	}
	jsonError(t, runAndSignal(t, proxy.command(t, export...), reached, os.Interrupt), 130, "canceled")
	assertNoExport(t, f.root, output)
	await()

	t.Run("stdout digest mismatch", func(t *testing.T) {
		proxy, listener := f.withPeer(t, "stdout-broken")
		corrupt := strings.Repeat("x", len(body))
		await := servePeer(t, listener, func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "artifact.export" {
				return fmt.Errorf("unexpected export method %q", req.Method)
			}
			if err := json.NewEncoder(conn).Encode(map[string]any{"version": 1, "result": version}); err != nil {
				return err
			}
			_, err := io.WriteString(conn, corrupt+"shipit-artifact-complete\n")
			return err
		})
		got := proxy.call(t, append([]string{"--json", "task", "artifact", "export", "--stdout", "--artifact-id", string(version.ID), "--version", "1"}, scope...)...)
		if got.out != corrupt {
			t.Errorf("stdout before digest failure = %q, want %q", got.out, corrupt)
		}
		got.out = ""
		jsonError(t, got, 1, "protocol_error")
		await()
	})

	result := f.call(t, export[1:]...)
	if result.code != 0 || result.errOut != "" || !strings.Contains(result.out, "Exported to") ||
		!strings.Contains(result.out, version.SHA256) || strings.Contains(result.out, "\x00") {
		t.Fatalf("human export = %+v", result)
	}
}

func assertNoExport(t *testing.T, root, output string) {
	t.Helper()
	if _, err := os.Lstat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed export left destination: %v", err)
	}
	stage, err := filepath.Glob(filepath.Join(root, ".shipit-export-*"))
	if err != nil || len(stage) != 0 {
		t.Fatalf("failed export left staging entries: %v, %v", stage, err)
	}
}

func TestArtifactCLIArgumentsAndPaths(t *testing.T) {
	f := newCLIFixture(t)
	for _, test := range [][]string{
		{"comment", "--help"}, {"artifact", "--help"}, {"comment", "add", "--help"}, {"artifact", "export", "--help"},
	} {
		got := f.call(t, append([]string{"task"}, test...)...)
		if got.code != 0 || !strings.Contains(got.out, "Usage:") {
			t.Fatalf("help %v = %+v", test, got)
		}
	}
	owner := strings.Repeat("8", 64)
	task := strings.Repeat("c", 32)
	scope := []string{"--project-id", owner, "--task-id", task}
	for _, tc := range []struct {
		args []string
		exit int
		code string
	}{
		{[]string{"artifact", "unknown"}, 2, "invalid_arguments"},
		{[]string{"comment", "add", "--body", "--author=missed"}, 2, "invalid_arguments"},
		{[]string{"comment", "add", "--body=literal", "--author=a", "--author=b"}, 2, "invalid_arguments"},
		{[]string{"comment", "list", "--limit", "101"}, 4, "invalid_input"},
		{[]string{"artifact", "get", "--artifact-id", task, "--version", "0"}, 2, "invalid_arguments"},
		{[]string{"artifact", "export", "--output=-", "--artifact-id", task, "--version", "1"}, 2, "invalid_arguments"},
		{[]string{"artifact", "create", "--title", "Artifact", "--input=-"}, 2, "invalid_arguments"},
		{[]string{"comment", "list", "--repo", f.root}, 2, "invalid_arguments"},
	} {
		jsonError(t, f.call(t, append(append([]string{"--json", "task"}, tc.args...), scope...)...), tc.exit, tc.code)
	}
	bad := filepath.Join(f.root, "absent")
	link := filepath.Join(f.root, "link")
	if err := os.Symlink(bad, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(f.root, "pipe")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{bad, f.root, link, fifo} {
		jsonError(t, f.call(t, append([]string{"--json", "task", "artifact", "create", "--title", "Artifact", "--input", input}, scope...)...), 1, "artifact_input")
	}
	large := filepath.Join(f.root, "large")
	file, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate((1 << 30) + 1); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	jsonError(t, f.call(t, append([]string{"--json", "task", "artifact", "create", "--title", "Artifact", "--input", large}, scope...)...), 4, "artifact_too_large")

	export := []string{"--json", "task", "artifact", "export", "--artifact-id", task, "--version", "1"}
	for _, output := range []string{filepath.Join(bad, "file"), f.root + "/"} {
		jsonError(t, f.call(t, append(append(append([]string{}, export...), "--output", output), scope...)...), 1, "artifact_output")
	}
	jsonError(t, f.call(t, append(append(export, "--output", link), scope...)...), 6, "artifact_destination_exists")
	if dest, err := os.Readlink(link); err != nil || dest != bad {
		t.Fatalf("export changed existing link: %q / %v", dest, err)
	}
	jsonError(t, f.call(t, "--json", "task", "comment", "list", "--project-id", "bad", "--task-id", task), 4, "invalid_input")
	if err := os.Mkdir(f.config, 0700); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, f.config, "{broken")
	jsonError(t, f.call(t, append([]string{"--json", "task", "comment", "list"}, scope...)...), 1, "configuration_error")
}

func TestArtifactPublicationHandlesRacesAndPostPublicationFailure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mutate      func(t *testing.T, root, output string, dst io.Writer)
		wantErr     error
		wantContent string
	}{
		{"competing file", func(t *testing.T, _, output string, _ io.Writer) {
			if err := os.WriteFile(output, []byte("existing"), 0600); err != nil {
				t.Fatal(err)
			}
		}, exportExistsError, "existing"},
		{"replaced directory", func(t *testing.T, root, _ string, _ io.Writer) {
			if err := os.Rename(root, root+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
		}, exportFileError, ""},
		{"stage cleanup failure", func(t *testing.T, root, _ string, _ io.Writer) {
			stages, err := filepath.Glob(filepath.Join(root, ".shipit-export-*"))
			if err != nil || len(stages) != 1 {
				t.Fatalf("stage = %v, err = %v", stages, err)
			}
			if err := os.WriteFile(filepath.Join(stages[0], "unexpected"), []byte("preserved"), 0600); err != nil {
				t.Fatal(err)
			}
		}, exportPublishedError, "verified"},
		{"staging file closed", func(t *testing.T, _, _ string, dst io.Writer) {
			if err := dst.(*os.File).Close(); err != nil {
				t.Fatal(err)
			}
		}, exportFileError, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "export")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(root, "result")
			result, err := exportFile(t.Context(), output, func(dst io.Writer) (tracking.ArtifactVersion, error) {
				n, err := io.WriteString(dst, "verified")
				if err != nil {
					t.Fatal(err)
				}
				tc.mutate(t, root, output, dst)
				return tracking.ArtifactVersion{Size: int64(n)}, nil
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("publication = %+v, err = %v, want %v", result, err, tc.wantErr)
			}
			body, err := os.ReadFile(output)
			if tc.wantContent == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed export left destination: %q (%v)", body, err)
				}
			} else if err != nil || string(body) != tc.wantContent {
				t.Fatalf("output = %q (%v), want %q", body, err, tc.wantContent)
			}
		})
	}
}

func TestArtifactLocalFileFailures(t *testing.T) {
	transfer := func(dst io.Writer) (tracking.ArtifactVersion, error) {
		t.Fatal("an invalid export target reached the daemon")
		return tracking.ArtifactVersion{}, nil
	}
	for _, tc := range []struct {
		name        string
		mode        os.FileMode
		mask        int
		destination string
	}{
		{"read-only destination directory", 0500, 0, "output"},
		{"staging directory cannot be opened", 0700, 0700, "output"},
		{"staging directory lacks owner read", 0700, 0477, "output"},
		{"staging directory cannot create file", 0700, 0200, "output"},
		{"invalid destination name", 0700, 0, strings.Repeat("x", 4096)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Chmod(root, tc.mode); err != nil {
				t.Fatal(err)
			}
			defer os.Chmod(root, 0700)
			old := unix.Umask(tc.mask)
			defer unix.Umask(old)
			_, err := exportFile(t.Context(), filepath.Join(root, tc.destination), transfer)
			if !errors.Is(err, exportFileError) {
				t.Fatalf("path failure = %v, want %v", err, exportFileError)
			}
			if tc.destination == "output" {
				assertNoExport(t, root, filepath.Join(root, tc.destination))
			}
		})
	}

	root := t.TempDir()
	unsafe := filepath.Join(root, "unsafe")
	if err := os.Mkdir(unsafe, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafe, 0755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if _, err := openExportStage(int(dir.Fd()), "unsafe"); !errors.Is(err, exportFileError) {
		t.Fatalf("public stage unexpectedly opened: %v", err)
	}
	if err := os.Rename(unsafe, filepath.Join(root, "private")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "private"), 0700); err != nil {
		t.Fatal(err)
	}
	stage, err := openExportStage(int(dir.Fd()), "private")
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(stage)
	if err := os.Rename(filepath.Join(root, "private"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := cleanExportStage(int(dir.Fd()), stage, "private"); !errors.Is(err, exportFileError) {
		t.Fatalf("replaced stage path cleanup = %v", err)
	}

	output := filepath.Join(root, "cancel")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = exportFile(ctx, output, func(dst io.Writer) (tracking.ArtifactVersion, error) {
		cancel()
		return tracking.ArtifactVersion{}, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("publication after cancellation = %v", err)
	}
	assertNoExport(t, root, output)
	_, err = exportFile(t.Context(), output, func(dst io.Writer) (tracking.ArtifactVersion, error) {
		return tracking.ArtifactVersion{}, &os.PathError{Op: "write", Path: "private", Err: unix.ENOSPC}
	})
	if !errors.Is(err, exportFileError) {
		t.Fatalf("disk error = %v", err)
	}
	assertNoExport(t, root, output)

	path := filepath.Join(root, "input")
	if err := os.WriteFile(path, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = uploadFile(ctx, path, func(daemon.ArtifactContent, io.Reader) (tracking.ArtifactVersion, error) {
		t.Fatal("cancelled source reached the daemon")
		return tracking.ArtifactVersion{}, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled digest = %v", err)
	}
	_, err = readArtifactManifest(t.Context(), iotest.ErrReader(unix.EIO), 1)
	if !errors.Is(err, inputFileError) {
		t.Fatalf("failed digest = %v", err)
	}
	_, err = readArtifactManifest(t.Context(), strings.NewReader("changed"), 3)
	if got := diagnose(err); got.Code != "invalid_transfer" {
		t.Fatalf("mismatched manifest = %+v", got)
	}
	if got := diagnose(tracking.ErrArtifactContent); got.Code != "artifact_content" {
		t.Fatalf("private content failure = %+v", got)
	}
}
