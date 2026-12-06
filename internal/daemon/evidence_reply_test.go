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
	"maps"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	jsontext "encoding/json/jsontext"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestEvidenceReplyMetadataContract(t *testing.T) {
	task := tracking.TaskID(strings.Repeat("1", 32))
	id := strings.Repeat("2", 32)
	base := map[string]any{
		"id": id, "project_id": projectOne, "task_id": task, "recorded_at": "2026-02-03T00:00:00Z",
		"provenance": map[string]any{"source": "unknown"},
	}
	comment := maps.Clone(base)
	comment["body"] = "fixture"
	artifact := maps.Clone(base)
	artifact["version"] = 1
	artifact["title"] = "fixture"
	artifact["size"] = 0
	artifact["sha256"] = fmt.Sprintf("%x", sha256.Sum256(nil))
	callComment := func(c Client) error {
		_, err := c.GetComment(t.Context(), projectOne, task, tracking.CommentID(id))
		return err
	}
	callArtifact := func(c Client) error {
		_, err := c.GetArtifactVersion(t.Context(), projectOne, task, tracking.ArtifactID(id), 1)
		return err
	}
	for _, group := range []struct {
		method  string
		record  map[string]any
		call    func(Client) error
		missing string
	}{{commentGet, comment, callComment, "body"}, {artifactGetVersion, artifact, callArtifact, "size"}} {
		for _, change := range []struct {
			name  string
			field string
			value any
			omit  bool
		}{
			{name: "wrong scope", field: "task_id", value: strings.Repeat("9", 32)},
			{name: "missing mandatory", field: group.missing, omit: true},
			{name: "null mandatory", field: group.missing},
			{name: "nested null", field: "provenance", value: map[string]any{"source": "human", "author": nil}},
			{name: "unsupported provenance", field: "provenance", value: map[string]any{"source": "robot"}},
			{name: "extra field", field: "blob_id", value: "private"},
		} {
			t.Run(group.method+"/"+change.name, func(t *testing.T) {
				record := maps.Clone(group.record)
				if change.omit {
					delete(record, change.field)
				} else {
					record[change.field] = change.value
				}
				c, once := evidenceResultPeer(t, group.method, record)
				wantError(t, group.call(c), ErrProtocol)
				once()
			})
		}
	}
	comment["body"] = "wrong body"
	c, once := evidenceResultPeer(t, commentAdd, comment)
	_, err := c.AddComment(t.Context(), projectOne, task, tracking.CommentDraft{Body: "expected body"})
	wantError(t, err, ErrProtocol)
	wantError(t, err, ErrUncertainWrite)
	once()

	second := maps.Clone(artifact)
	second["version"] = 2
	third := maps.Clone(artifact)
	third["version"] = 3
	backdated := maps.Clone(second)
	backdated["recorded_at"] = "2026-02-02T23:59:59Z"
	wrongArtifact := maps.Clone(second)
	wrongArtifact["id"] = strings.Repeat("9", 32)
	penultimate := maps.Clone(artifact)
	penultimate["version"] = uint64(math.MaxUint64 - 1)
	last := maps.Clone(artifact)
	last["version"] = uint64(math.MaxUint64)
	opaque := "other-scope:opaque-token/備考\x01"
	for _, tc := range []struct {
		name         string
		items        []any
		cursor, next string
		accepted     bool
	}{
		{"consecutive", []any{artifact, second}, "", "noncanonical-token", true},
		{"opaque continuation", []any{third}, "other-scope:opaque-token", "", true},
		{"Unicode cursor with control", []any{artifact, second}, "", opaque, true},
		{"empty final continuation", []any{}, opaque, "", true},
		{"final possible version", []any{penultimate, last}, opaque, "", true},
		{"continuation cannot repeat version one", []any{artifact}, opaque, "", false},
		{"no successor after largest version", []any{penultimate, last}, opaque, "other", false},
		{"recorded time cannot decrease", []any{artifact, backdated}, "", "", false},
		{"every version belongs to the requested artifact", []any{artifact, wrongArtifact}, "", "", false},
		{"first page must start at first", []any{second}, "", "", false},
		{"cannot echo cursor", []any{second, third}, "received", "received", false},
		{"continuation needs a full page", []any{artifact}, "", "next", false},
		{"version gap", []any{artifact, third}, "", "", false},
		{"wrong order", []any{second, artifact}, "opaque", "", false},
		{"too many records", []any{artifact, second, third}, "", "", false},
		{"null items", nil, "", "", false},
		{"first page must have version one", []any{}, "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, once := evidenceResultPeer(t, artifactListVersions, map[string]any{"items": tc.items, "next_cursor": tc.next})
			result, err := c.ListArtifactVersions(t.Context(), projectOne, task, tracking.ArtifactID(id), tracking.PageRequest{Limit: 2, Cursor: tc.cursor})
			once()
			if tc.accepted {
				check(t, err)
				if len(result.Items) != len(tc.items) || result.NextCursor != tc.next {
					t.Fatalf("page = %+v", result)
				}
				return
			}
			wantError(t, err, ErrProtocol)
			if result.Items != nil || result.NextCursor != "" {
				t.Fatalf("rejected reply returned a page: %+v", result)
			}
		})
	}
	badPage := tracking.PageRequest{Limit: tracking.MaxPageSize + 1}
	_, err = c.ListArtifactVersions(t.Context(), projectOne, task, tracking.ArtifactID(id), badPage)
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.ListArtifacts(t.Context(), projectOne, task, badPage)
	wantError(t, err, tracking.ErrInvalid)
	_, err = c.ListComments(t.Context(), projectOne, task, badPage)
	wantError(t, err, tracking.ErrInvalid)

	artifact["size"] = MaxArtifactBytes + 1
	c, once = evidenceResultPeer(t, artifactExport, artifact)
	var output bytes.Buffer
	_, err = c.ExportArtifact(t.Context(), projectOne, task, tracking.ArtifactID(id), 1, &output)
	wantError(t, err, ErrProtocol)
	wantError(t, err, ErrArtifactTooLarge)
	if output.Len() != 0 {
		t.Fatal("oversized response reached the destination")
	}
	once()
}

func TestEvidencePageScopeWithoutItems(t *testing.T) {
	c := Client{RuntimeDir: layout(t).RuntimeDir}
	task := tracking.TaskID(strings.Repeat("1", 32))
	id := tracking.ArtifactID(strings.Repeat("2", 32))
	page := tracking.PageRequest{Cursor: "opaque 備考\x01"}
	for _, tc := range []struct {
		owner project.ID
		task  tracking.TaskID
	}{
		{"bad", task},
		{projectOne, "bad"},
	} {
		_, err := c.ListComments(t.Context(), tc.owner, tc.task, page)
		if !errors.Is(err, tracking.ErrInvalid) {
			t.Errorf("comment list with invalid scope: %v", err)
		}
		_, err = c.ListArtifacts(t.Context(), tc.owner, tc.task, page)
		if !errors.Is(err, tracking.ErrInvalid) {
			t.Errorf("artifact list with invalid scope: %v", err)
		}
		_, err = c.ListArtifactVersions(t.Context(), tc.owner, tc.task, id, page)
		if !errors.Is(err, tracking.ErrInvalid) {
			t.Errorf("version history with invalid scope: %v", err)
		}
	}
	_, err := c.ListArtifactVersions(t.Context(), projectOne, task, "bad", page)
	if !errors.Is(err, tracking.ErrInvalid) {
		t.Errorf("version history with invalid artifact: %v", err)
	}

	empty := map[string]any{"items": []any{}, "next_cursor": ""}
	peer, once := evidenceResultPeer(t, commentList, empty)
	comments, err := peer.ListComments(t.Context(), projectOne, task, page)
	check(t, err)
	once()
	if comments.Items == nil || len(comments.Items) != 0 || comments.NextCursor != "" {
		t.Fatalf("empty comment page = %+v", comments)
	}
	peer, once = evidenceResultPeer(t, artifactList, empty)
	artifacts, err := peer.ListArtifacts(t.Context(), projectOne, task, page)
	check(t, err)
	once()
	if artifacts.Items == nil || len(artifacts.Items) != 0 || artifacts.NextCursor != "" {
		t.Fatalf("empty artifact page = %+v", artifacts)
	}
}

func TestArtifactMetadataSizeAndDigest(t *testing.T) {
	base := tracking.ArtifactVersion{
		ID: tracking.ArtifactID(strings.Repeat("2", 32)), ProjectID: projectOne,
		TaskID: tracking.TaskID(strings.Repeat("1", 32)), Version: 1, Title: "Fixture",
		Provenance: tracking.Provenance{Source: tracking.SourceUnknown},
		RecordedAt: time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC),
	}
	const content = "other contents"
	for _, tc := range []struct {
		name    string
		size    int64
		content string
		wantErr error
	}{
		{name: "empty"},
		{name: "nonempty", size: int64(len(content)), content: content},
		{name: "empty with nonempty digest", content: content, wantErr: ErrProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := base
			record.Size = tc.size
			record.SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(tc.content)))
			t.Run(artifactGetVersion, func(t *testing.T) {
				c, once := evidenceResultPeer(t, artifactGetVersion, record)
				got, err := c.GetArtifactVersion(t.Context(), record.ProjectID, record.TaskID, record.ID, record.Version)
				once()
				want := record
				if tc.wantErr != nil {
					want = tracking.ArtifactVersion{}
				}
				if !errors.Is(err, tc.wantErr) || got != want {
					t.Fatalf("get returned %+v, %v; want %+v, %v", got, err, want, tc.wantErr)
				}
			})
			for _, method := range []string{artifactList, artifactListVersions} {
				t.Run(method, func(t *testing.T) {
					reply := tracking.Page[tracking.ArtifactVersion]{Items: []tracking.ArtifactVersion{record}}
					c, once := evidenceResultPeer(t, method, reply)
					var got tracking.Page[tracking.ArtifactVersion]
					var err error
					if method == artifactListVersions {
						got, err = c.ListArtifactVersions(t.Context(), record.ProjectID, record.TaskID, record.ID, tracking.PageRequest{})
					} else {
						got, err = c.ListArtifacts(t.Context(), record.ProjectID, record.TaskID, tracking.PageRequest{})
					}
					once()
					if tc.wantErr != nil {
						wantError(t, err, tc.wantErr)
						if got.Items != nil || got.NextCursor != "" {
							t.Fatalf("rejected reply returned a page: %+v", got)
						}
						return
					}
					check(t, err)
					if len(got.Items) != 1 || got.Items[0] != record || got.NextCursor != "" {
						t.Fatalf("page = %+v, want %+v", got, reply)
					}
				})
			}
		})
	}
}

func evidenceResultPeer(t *testing.T, method string, result any) (Client, func()) {
	t.Helper()
	frame, err := json.Marshal(map[string]any{"version": 1, "result": result})
	check(t, err)
	return trackingReplyPeer(t, method, append(frame, '\n'))
}

func TestArtifactClientRejectsBeforeCompletion(t *testing.T) {
	cfg := layout(t)
	client := Client{RuntimeDir: cfg.RuntimeDir}
	task := tracking.TaskID(strings.Repeat("e", 32))
	id := tracking.ArtifactID(strings.Repeat("d", 32))
	draft := tracking.ArtifactDraft{Title: "Fixture"}
	manifest := ArtifactContent{SHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}
	_, err := client.CreateArtifact(t.Context(), projectOne, task, draft, manifest, nil)
	wantError(t, err, tracking.ErrInvalid)
	_, err = client.ExportArtifact(t.Context(), projectOne, task, id, 1, nil)
	wantError(t, err, tracking.ErrInvalid)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = client.ExportArtifact(ctx, projectOne, task, id, 1, &bytes.Buffer{})
	wantError(t, err, context.Canceled)
	_, err = client.CreateArtifact(t.Context(), projectOne, task, draft, manifest, bytes.NewReader(nil))
	wantError(t, err, ErrUnavailable)
	draft.Title = strings.Repeat("x", maxTrackingRequest)
	_, err = client.CreateArtifact(t.Context(), projectOne, task, draft, manifest, bytes.NewReader(nil))
	wantError(t, err, ErrRequestTooLarge)
	draft.Title = "Fixture"

	for _, tc := range []struct {
		reply string
		want  error
	}{
		{"", ErrUnavailable},
		{"{\"version\":1,\"error\":\"invalid_input\"}\n", tracking.ErrInvalid},
		{"{\"version\":1,\"result\":{}}\n", ErrProtocol},
	} {
		c, once := trackingReplyPeer(t, artifactCreate, []byte(tc.reply))
		_, err := c.CreateArtifact(t.Context(), projectOne, task, draft, manifest, bytes.NewReader(nil))
		wantError(t, err, tc.want)
		if errors.Is(err, ErrUncertainWrite) {
			t.Fatalf("pre-ready reply was reported uncertain: %v", err)
		}
		once()
	}
	c, once := trackingReplyPeer(t, artifactExport, nil)
	_, err = c.ExportArtifact(t.Context(), projectOne, task, id, 1, &bytes.Buffer{})
	wantError(t, err, ErrUnavailable)
	once()

	cancelServer, done := start(t, cfg)
	defer func() { cancelServer(); stopped(t, done) }()
	client, existing := taskEvidenceFixture(t, cfg)
	check(t, os.Symlink(cfg.RuntimeDir, filepath.Join(cfg.DataDir, "artifacts")))
	_, err = client.ListArtifacts(t.Context(), existing.ProjectID, existing.ID, tracking.PageRequest{})
	wantError(t, err, tracking.ErrArtifactContent)
}

type bodyReaderFunc func([]byte) (int, error)

func (r bodyReaderFunc) Read(p []byte) (int, error) { return r(p) }

func TestArtifactCompletionAndProgressErrors(t *testing.T) {
	end := time.Now().Add(time.Second)
	link := artifactSocket{end: end}
	if got := link.progressDeadline(); got != end {
		t.Fatalf("progress deadline = %s, overall deadline = %s", got, end)
	}
	manifest := ArtifactContent{SHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}
	body := checkArtifactBody(t.Context(), bytes.NewReader(nil), manifest, requireArtifactEOF)
	body.start = func() error { return io.ErrClosedPipe }
	_, err := io.Copy(io.Discard, body)
	wantError(t, err, io.ErrClosedPipe)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	body = checkArtifactBody(ctx, bytes.NewReader(nil), manifest, func(io.Reader) error {
		cancel()
		return nil
	})
	_, err = io.Copy(io.Discard, body)
	wantError(t, err, context.Canceled)
	body = checkArtifactBody(ctx, bytes.NewReader(nil), manifest, requireArtifactEOF)
	_, err = io.Copy(io.Discard, body)
	wantError(t, err, context.Canceled)
	wantError(t, requireArtifactEOF(iotest.ErrReader(io.ErrClosedPipe)), io.ErrClosedPipe)
	empty := bodyReaderFunc(func([]byte) (int, error) { return 0, nil })
	wantError(t, requireArtifactEOF(empty), io.ErrNoProgress)
	manifest.Size = 1
	body = checkArtifactBody(t.Context(), empty, manifest, requireArtifactEOF)
	_, err = io.Copy(io.Discard, body)
	wantError(t, err, io.ErrNoProgress)
	wantError(t, err, ErrInvalidTransfer)
}

func TestArtifactClientFailedTransportBeforeCompletion(t *testing.T) {
	task := tracking.TaskID(strings.Repeat("5", 32))
	draft := tracking.ArtifactDraft{Title: "Fixture"}
	for _, data := range []string{"", strings.Repeat("x", 100_000)} {
		t.Run(fmt.Sprintf("peer closed for %d bytes", len(data)), func(t *testing.T) {
			c, finish := artifactFaultPeer(t, func(conn *net.UnixConn) error {
				if _, err := bufio.NewReader(conn).ReadBytes('\n'); err != nil {
					return err
				}
				if err := conn.CloseRead(); err != nil {
					return err
				}
				_, err := io.WriteString(conn, "{\"version\":1,\"status\":\"upload_ready\"}\n")
				return err
			})
			input := ArtifactContent{Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
			_, err := c.CreateArtifact(t.Context(), projectOne, task, draft, input, strings.NewReader(data))
			wantError(t, err, ErrUnavailable)
			if errors.Is(err, ErrUncertainWrite) {
				t.Fatalf("peer closed before completion: %v", err)
			}
			finish()
		})
	}

	c, finish := artifactFaultPeer(t, func(conn *net.UnixConn) error {
		var first [1]byte
		if _, err := conn.Read(first[:]); err != nil {
			return err
		}
		return conn.Close()
	})
	draft.Title = strings.Repeat("x", maxTrackingRequest-1024)
	input := ArtifactContent{SHA256: fmt.Sprintf("%x", sha256.Sum256(nil))}
	_, err := c.CreateArtifact(t.Context(), projectOne, task, draft, input, bytes.NewReader(nil))
	wantError(t, err, ErrUnavailable)
	finish()

	cfg := layout(t)
	client := Client{RuntimeDir: cfg.RuntimeDir}
	draft.Title = "Fixture"
	_, err = client.CreateArtifact(t.Context(), projectOne, task, draft,
		ArtifactContent{Size: -1, SHA256: input.SHA256}, bytes.NewReader(nil))
	wantError(t, err, tracking.ErrInvalid)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c, finish = artifactFaultPeer(t, func(conn *net.UnixConn) error {
		if _, err := bufio.NewReader(conn).ReadBytes('\n'); err != nil {
			return err
		}
		_, err := io.WriteString(conn, "{\"version\":1,\"status\":\"upload_ready\"}\n")
		return err
	})
	source := bodyReaderFunc(func([]byte) (int, error) {
		cancel()
		return 0, ctx.Err()
	})
	input.Size = 1
	_, err = c.CreateArtifact(ctx, projectOne, task, draft, input, source)
	wantError(t, err, context.Canceled)
	if errors.Is(err, ErrUncertainWrite) {
		t.Fatalf("source cancellation reported uncertain: %v", err)
	}
	finish()
}

func TestArtifactClientRecoversRejectionBeforeCompletion(t *testing.T) {
	task := tracking.TaskID(strings.Repeat("5", 32))
	for _, tc := range []struct {
		name, data, reply string
		want              error
	}{
		{"body write rejected", strings.Repeat("x", 100_000), `{"version":1,"error":"artifact_content"}`, tracking.ErrArtifactContent},
		{"completion line write rejected", "", `{"version":1,"error":"artifact_content"}`, tracking.ErrArtifactContent},
		{"malformed rejection", "x", `{"version":1,"error":"artifact_content","result":{}}`, ErrUnavailable},
		{"success before completion", "x", `{"version":1,"result":{}}`, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, finish := artifactFaultPeer(t, func(conn *net.UnixConn) error {
				if _, err := bufio.NewReader(conn).ReadBytes('\n'); err != nil {
					return err
				}
				if err := conn.CloseRead(); err != nil {
					return err
				}
				_, err := io.WriteString(conn, "{\"version\":1,\"status\":\"upload_ready\"}\n"+tc.reply+"\n")
				return err
			})
			manifest := ArtifactContent{Size: int64(len(tc.data)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(tc.data)))}
			version, err := c.CreateArtifact(t.Context(), projectOne, task, tracking.ArtifactDraft{Title: "Fixture"}, manifest, strings.NewReader(tc.data))
			finish()
			wantError(t, err, tc.want)
			if version != (tracking.ArtifactVersion{}) || errors.Is(err, ErrUncertainWrite) {
				t.Fatalf("incomplete upload = %+v, %v", version, err)
			}
		})
	}

	t.Run("no terminal reply before socket deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*ioTimeout)
		defer cancel()
		clientDone := make(chan struct{})
		c, finish := artifactFaultPeer(t, func(conn *net.UnixConn) error {
			if _, err := bufio.NewReader(conn).ReadBytes('\n'); err != nil {
				return err
			}
			if err := conn.CloseRead(); err != nil {
				return err
			}
			if _, err := io.WriteString(conn, "{\"version\":1,\"status\":\"upload_ready\"}\n"); err != nil {
				return err
			}
			<-clientDone
			return nil
		})
		manifest := ArtifactContent{Size: 1, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("x")))}
		version, err := c.CreateArtifact(ctx, projectOne, task, tracking.ArtifactDraft{Title: "Fixture"}, manifest, strings.NewReader("x"))
		close(clientDone)
		finish()
		wantError(t, err, ErrUnavailable)
		if version != (tracking.ArtifactVersion{}) || errors.Is(err, ErrUncertainWrite) || ctx.Err() != nil {
			t.Fatalf("silent peer returned %+v, %v, context %v", version, err, ctx.Err())
		}
	})
}

func artifactFaultPeer(t *testing.T, reply func(*net.UnixConn) error) (Client, func()) {
	t.Helper()
	cfg := layout(t)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	listener := fixtureListener(t, cfg, 0600)
	done := make(chan error, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		if err == nil {
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(time.Second))
			err = reply(conn)
		}
		done <- err
	}()
	return Client{RuntimeDir: cfg.RuntimeDir}, func() {
		t.Helper()
		check(t, <-done)
	}
}

func TestArtifactExportFailuresUseRealStoreAndSocket(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.DataDir, 0700))
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(projectOne, tracking.ProjectDraft{Name: "Fixture"})
	check(t, err)
	task, err := local.CreateTask(projectOne, tracking.NewTask{Title: "Fixture"})
	check(t, err)
	artifacts, err := tracking.OpenArtifacts(local, cfg.DataDir)
	check(t, err)
	data := "verified"
	version, err := artifacts.CreateArtifact(projectOne, task.ID, tracking.ArtifactDraft{Title: "Fixture"}, strings.NewReader(data))
	check(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = artifacts.OpenArtifactContentContext(ctx, projectOne, task.ID, version.ID, 1)
	wantError(t, err, context.Canceled)

	payload := fmt.Sprintf(`{"project_id":%q,"task_id":%q,"artifact_id":%q,"version":1}`, projectOne, task.ID, version.ID)
	check(t, os.Mkdir(cfg.RuntimeDir, 0700))
	listener := fixtureListener(t, cfg, 0600)
	clientConn := evidenceConn(t, cfg)
	defer clientConn.Close()
	serverConn, err := listener.AcceptUnix()
	check(t, err)
	check(t, serverConn.Close())
	serveArtifactExport(t.Context(), artifactSocket{serverConn, time.Now().Add(ioTimeout)}, artifacts,
		request{Version: protocolVersion, Method: artifactExport, Params: jsontext.Value(payload)})
	check(t, listener.Close())

	// Local history can predate the API ceiling. Change only size in a
	// fixture record to test its metadata without allocating a 1 GiB blob.
	namespace := fmt.Sprintf("tracking.artifact_versions.%s.%s.%s", projectOne, task.ID, version.ID)
	key := "0000000000000001"
	record, err := db.Get(namespace, key)
	check(t, err)
	var fields map[string]any
	check(t, json.Unmarshal(record, &fields))
	fields["size"] = MaxArtifactBytes + 1
	record, err = json.Marshal(fields)
	check(t, err)
	check(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: record}},
		[]store.NewEvent{{Namespace: "synthetic", Data: []byte("legacy size fixture")}}))
	check(t, db.Close())

	cancelServer, done := start(t, cfg)
	defer func() { cancelServer(); stopped(t, done) }()
	client := Client{RuntimeDir: cfg.RuntimeDir}
	_, err = client.ExportArtifact(t.Context(), projectOne, task.ID, version.ID, 1, &bytes.Buffer{})
	wantError(t, err, ErrArtifactTooLarge)
	frame := rawTracking(t, cfg, "{\"version\":1,\"method\":\"artifact.export\",\"params\":null}\n")
	if string(frame) != "{\"version\":1,\"error\":\"invalid_request\"}\n" {
		t.Fatalf("invalid explicit export scope = %s", frame)
	}

	version.Size = int64(len(data))
	frame, err = json.Marshal(map[string]any{"version": 1, "result": version})
	check(t, err)
	wire := append(append(frame, '\n'), data+artifactCompletion...)
	c, once := trackingReplyPeer(t, artifactExport, wire)
	_, err = c.ExportArtifact(t.Context(), projectOne, task.ID, version.ID, 1, writeFault{})
	wantError(t, err, io.ErrClosedPipe)
	once()

	t.Run("cancel in destination write", func(t *testing.T) {
		client, finish := trackingReplyPeer(t, artifactExport, wire)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var received []byte
		destination := bodyWriterFunc(func(p []byte) (int, error) {
			received = bytes.Clone(p)
			cancel()
			return 0, io.ErrClosedPipe
		})
		result, err := client.ExportArtifact(ctx, projectOne, task.ID, version.ID, 1, destination)
		if len(received) == 0 || !bytes.HasPrefix([]byte(data), received) {
			t.Fatalf("destination received %q before cancellation, want a nonempty prefix of %q", received, data)
		}
		if err != context.Canceled || result != (tracking.ArtifactVersion{}) {
			t.Fatalf("canceled export returned %+v, %v, want zero metadata and context.Canceled", result, err)
		}
		finish()
	})
}

type bodyWriterFunc func([]byte) (int, error)

func (w bodyWriterFunc) Write(p []byte) (int, error) { return w(p) }
