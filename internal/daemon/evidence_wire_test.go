package daemon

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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const wireCompletion = "shipit-artifact-complete\n"

func TestArtifactUploadToleratesTransientEmptyReads(t *testing.T) {
	cfg := layout(t)
	cancel, done := start(t, cfg)
	defer func() { cancel(); stopped(t, done) }()
	client, task := taskEvidenceFixture(t, cfg)
	data := "finite artifact body"
	manifest := ArtifactContent{Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
	draft := tracking.ArtifactDraft{Title: "Fixture"}
	for _, tc := range []struct {
		name    string
		emptyAt int
	}{
		{"before body bytes", 1},
		{"before final EOF", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.NewReader(data)
			reads := 0
			source := bodyReaderFunc(func(p []byte) (int, error) {
				reads++
				if reads == tc.emptyAt {
					return 0, nil
				}
				return body.Read(p)
			})
			version, err := client.CreateArtifact(t.Context(), task.ProjectID, task.ID, draft, manifest, source)
			check(t, err)
			var saved strings.Builder
			exported, err := client.ExportArtifact(t.Context(), task.ProjectID, task.ID, version.ID, 1, &saved)
			check(t, err)
			if version != exported || version.SHA256 != manifest.SHA256 || saved.String() != data {
				t.Fatalf("uploaded %+v, exported %+v and %q", version, exported, saved.String())
			}
		})
	}

	for _, size := range []int64{0, manifest.Size} {
		input := manifest
		if size == 0 {
			input = ArtifactContent{SHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}
		}
		reads := 0
		source := bodyReaderFunc(func([]byte) (int, error) {
			reads++
			if reads > 200 {
				t.Fatal("upload failed to bound consecutive empty reads")
			}
			return 0, nil
		})
		version, err := client.CreateArtifact(t.Context(), task.ProjectID, task.ID, draft, input, source)
		wantError(t, err, io.ErrNoProgress)
		wantError(t, err, ErrInvalidTransfer)
		if version != (tracking.ArtifactVersion{}) || errors.Is(err, ErrUncertainWrite) {
			t.Fatalf("empty reader with size %d returned %+v, %v", size, version, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		source = bodyReaderFunc(func([]byte) (int, error) {
			cancel()
			return 0, nil
		})
		_, err = client.CreateArtifact(ctx, task.ProjectID, task.ID, draft, input, source)
		cancel()
		wantError(t, err, context.Canceled)
	}
	page, err := client.ListArtifacts(t.Context(), task.ProjectID, task.ID, tracking.PageRequest{})
	check(t, err)
	if len(page.Items) != 2 {
		t.Fatalf("expected only the successful uploads to be published, got %+v", page)
	}
}

func TestUploadPublishesOnlyCompleteVerifiedContent(t *testing.T) {
	cfg := layout(t)
	cancel, done := start(t, cfg)
	defer func() { cancel(); stopped(t, done) }()
	client, task := taskEvidenceFixture(t, cfg)
	body := "a\x00\xffb"
	header := fmt.Sprintf("{\"version\":1,\"method\":\"artifact.create\",\"params\":{\"project_id\":%q,\"task_id\":%q,\"title\":\"Report\",\"size\":%d,\"sha256\":\"%x\"}}\n",
		task.ProjectID, task.ID, len(body), sha256.Sum256([]byte(body)))

	for _, tc := range []struct {
		name, payload, code string
	}{
		{"short body", body[:2], "invalid_transfer"},
		{"wrong hash", "xxxx" + wireCompletion, "invalid_transfer"},
		{"missing completion", body, "invalid_transfer"},
		{"partial completion", body + wireCompletion[:6], "invalid_transfer"},
		{"extra body", body + "z" + wireCompletion, "invalid_transfer"},
		{"trailing bytes", body + wireCompletion + "x", "invalid_transfer"},
		{"complete prefetched body", body + wireCompletion, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := evidenceConn(t, cfg)
			defer conn.Close()
			// Send metadata and body together to exercise header prefetch.
			_, err := io.WriteString(conn, header+tc.payload)
			check(t, err)
			check(t, conn.CloseWrite())
			read := bufio.NewReader(conn)
			ready, err := read.ReadString('\n')
			check(t, err)
			if ready != "{\"version\":1,\"status\":\"upload_ready\"}\n" {
				t.Fatalf("ready = %s", ready)
			}
			line, err := read.ReadString('\n')
			check(t, err)
			var reply struct {
				Error  string
				Result tracking.ArtifactVersion
			}
			check(t, json.Unmarshal([]byte(line), &reply))
			if reply.Error != tc.code {
				t.Fatalf("reply = %s, want %q", line, tc.code)
			}
			page, err := client.ListArtifacts(t.Context(), task.ProjectID, task.ID, tracking.PageRequest{})
			check(t, err)
			files, err := os.ReadDir(filepath.Join(cfg.DataDir, "artifacts"))
			check(t, err)
			if tc.code != "" {
				if len(page.Items) != 0 || len(files) != 0 {
					t.Fatalf("rejected upload left records/files: %+v / %v", page, files)
				}
				return
			}
			if len(page.Items) != 1 || len(files) != 1 || reply.Result != page.Items[0] ||
				reply.Result.Size != int64(len(body)) || reply.Result.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) {
				t.Fatalf("committed upload = %+v / %+v / %v", reply, page, files)
			}
			var output bytes.Buffer
			meta, err := client.ExportArtifact(t.Context(), task.ProjectID, task.ID, reply.Result.ID, 1, &output)
			check(t, err)
			if meta != reply.Result || output.String() != body {
				t.Fatalf("export = %+v, %q", meta, output.Bytes())
			}
			check(t, os.WriteFile(filepath.Join(cfg.DataDir, "artifacts", files[0].Name()), []byte("xxxx"), 0600))
			output.Reset()
			_, err = client.ExportArtifact(t.Context(), task.ProjectID, task.ID, reply.Result.ID, 1, &output)
			wantError(t, err, tracking.ErrArtifactContent)
			if output.Len() != 0 {
				t.Fatalf("tampered file reached client: %q", output.Bytes())
			}
		})
	}

	for _, params := range []string{
		strings.Replace(header, `"size":4,`, "", 1),
		strings.Replace(header, `"size":4`, `"size":null`, 1),
		strings.Replace(header, `"size":4`, `"size":-1`, 1),
		strings.Replace(header, `"size":4`, `"size":1073741825`, 1),
		strings.Replace(header, `"size":4`, `"size":4,"provenance":{"author":null}`, 1),
	} {
		reply := rawTracking(t, cfg, params)
		if bytes.Contains(reply, []byte("ready")) || !bytes.Contains(reply, []byte("\"error\"")) {
			t.Fatalf("malformed upload frame accepted: %s, reply %s", params, reply)
		}
	}
}

func evidenceConn(t *testing.T, cfg Config) *net.UnixConn {
	t.Helper()
	addr := &net.UnixAddr{Name: filepath.Join(cfg.RuntimeDir, socketName), Net: "unix"}
	conn, err := net.DialUnix("unix", nil, addr)
	check(t, err)
	check(t, conn.SetDeadline(time.Now().Add(4*time.Second)))
	return conn
}

func taskEvidenceFixture(t *testing.T, cfg Config) (Client, tracking.Task) {
	t.Helper()
	client := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := client.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "Evidence"})
	check(t, err)
	task, err := client.CreateTask(t.Context(), projectOne, tracking.NewTask{Title: "Evidence", OriginalReport: "Original"})
	check(t, err)
	return client, task
}

func TestConcurrentArtifactVersionsAndAbortedClientBody(t *testing.T) {
	cfg := layout(t)
	cancel, done := start(t, cfg)
	shutdown := sync.OnceFunc(func() { cancel(); stopped(t, done) })
	defer shutdown()
	client, task := taskEvidenceFixture(t, cfg)
	ctx := t.Context()
	draft := tracking.ArtifactDraft{Title: "Version", Provenance: tracking.Provenance{Source: tracking.SourceExternal, Reference: "fixture"}}
	body := []byte{0, 0xff, 72, '\n'}
	input := ArtifactContent{Size: int64(len(body)), SHA256: fmt.Sprintf("%x", sha256.Sum256(body))}
	created, err := client.CreateArtifact(ctx, task.ProjectID, task.ID, draft, input, bytes.NewReader(body))
	check(t, err)
	for _, source := range [][]byte{body[:2], append(bytes.Clone(body), 'x'), {1, 2, 3, 4}} {
		_, err := client.AppendArtifact(ctx, task.ProjectID, task.ID, created.ID, draft, input, bytes.NewReader(source))
		wantError(t, err, ErrInvalidTransfer)
		if errors.Is(err, ErrUncertainWrite) {
			t.Fatalf("client reported pre-completion failure as uncertain: %v", err)
		}
	}
	type result struct {
		version tracking.ArtifactVersion
		err     error
	}
	results := make(chan result, 5)
	for i := range cap(results) {
		go func() {
			draft := draft
			draft.Title = fmt.Sprintf("Concurrent %d", i)
			version, err := client.AppendArtifact(ctx, task.ProjectID, task.ID, created.ID, draft, input, bytes.NewReader(body))
			results <- result{version, err}
		}()
	}
	accepted := map[uint64]tracking.ArtifactVersion{1: created}
	for range cap(results) {
		got := <-results
		check(t, got.err)
		if _, found := accepted[got.version.Version]; found {
			t.Fatalf("version repeated: %+v", got)
		}
		accepted[got.version.Version] = got.version
	}
	page, err := client.ListArtifactVersions(ctx, task.ProjectID, task.ID, created.ID, tracking.PageRequest{Limit: 2})
	check(t, err)
	if len(page.Items) != 2 || page.NextCursor == "" {
		t.Fatalf("first version page = %+v", page)
	}
	for i, item := range page.Items {
		if item != accepted[uint64(i+1)] {
			t.Fatalf("first page item %d = %+v", i, item)
		}
	}
	page, err = client.ListArtifactVersions(ctx, task.ProjectID, task.ID, created.ID, tracking.PageRequest{Cursor: page.NextCursor})
	check(t, err)
	if len(page.Items) != 4 || page.NextCursor != "" {
		t.Fatalf("second version page = %+v", page)
	}
	for i, item := range page.Items {
		if item != accepted[uint64(i+3)] {
			t.Fatalf("second page item %d = %+v", i, item)
		}
	}
	unchanged, err := client.GetTask(ctx, task.ProjectID, task.ID)
	check(t, err)
	if unchanged.OriginalReport != task.OriginalReport || unchanged.Revision != task.Revision {
		t.Fatalf("task changed: %+v", unchanged)
	}
	other, err := client.CreateTask(ctx, task.ProjectID, tracking.NewTask{Title: "Other task"})
	check(t, err)
	_, err = client.GetArtifactVersion(ctx, task.ProjectID, other.ID, created.ID, 1)
	wantError(t, err, tracking.ErrNotFound)
	_, err = client.AppendArtifact(ctx, task.ProjectID, other.ID, created.ID, draft, input, bytes.NewReader(body))
	wantError(t, err, tracking.ErrNotFound)
	_, err = client.ExportArtifact(ctx, projectTwo, task.ID, created.ID, 1, io.Discard)
	wantError(t, err, tracking.ErrNotFound)
	comment, err := client.AddComment(ctx, task.ProjectID, task.ID, tracking.CommentDraft{Body: "Private evidence"})
	check(t, err)
	_, err = client.GetComment(ctx, task.ProjectID, other.ID, comment.ID)
	wantError(t, err, tracking.ErrNotFound)
	_, err = client.AddComment(ctx, task.ProjectID, task.ID, tracking.CommentDraft{Body: "Follow-up"})
	check(t, err)
	comments, err := client.ListComments(ctx, task.ProjectID, task.ID, tracking.PageRequest{Limit: 1})
	check(t, err)
	_, err = client.ListComments(ctx, task.ProjectID, other.ID, tracking.PageRequest{Cursor: comments.NextCursor})
	wantError(t, err, tracking.ErrInvalid)

	shutdown()
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	defer db.Close()
	events, err := db.Events(0, 100)
	check(t, err)
	var artifactEvents, commentEvents int
	for _, event := range events {
		var audit tracking.AuditEvent
		check(t, json.Unmarshal(event.Data, &audit))
		switch audit.Kind {
		case "artifact.created", "artifact.version_added":
			artifactEvents++
			if audit.ArtifactID != created.ID || audit.ProjectID != task.ProjectID || audit.TaskID != task.ID ||
				audit.Revision != uint64(artifactEvents) || strings.Contains(string(event.Data), draft.Provenance.Reference) {
				t.Fatalf("unexpected artifact audit entry: %+v", audit)
			}
		case "comment.added":
			commentEvents++
			if audit.TaskID != task.ID || strings.Contains(string(event.Data), "Private evidence") {
				t.Fatalf("unexpected comment audit entry: %+v", audit)
			}
		}
	}
	if artifactEvents != len(accepted) || commentEvents != 2 {
		t.Fatalf("committed %d artifact and %d comment events", artifactEvents, commentEvents)
	}
}
