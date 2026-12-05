package smoke

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

const syntheticHarness = "shipit-synthetic-harness"

// The standalone invocation of this test binary is a fake harness, with no external dependencies beyond Git.
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == syntheticHarness {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := emitHarnessResult(ctx, os.Args[2], os.Args[3]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

type pullRequest struct {
	Head struct {
		SHA string `json:"sha"`
	} `json:"head"`
	UpdatedAt time.Time `json:"updated_at"`
}

func emitHarnessResult(ctx context.Context, repo, timestamp string) error {
	instant, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "HEAD")
	cmd.Dir = repo
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("read fixture revision: %w", err)
	}
	var result pullRequest
	result.Head.SHA = strings.TrimSpace(string(output))
	result.UpdatedAt = instant
	return json.NewEncoder(os.Stdout).Encode(result)
}

func TestInfrastructureSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	workspace := t.TempDir()
	repo := filepath.Join(workspace, "synthetic-repo")
	instant := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	timestamp := instant.Format(time.RFC3339)

	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = workspace
		cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_DATE="+timestamp, "GIT_COMMITTER_DATE="+timestamp)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("run Git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "--quiet", "--template=", "--initial-branch=main", repo)
	git("-C", repo, "-c", "user.name=Shipit Smoke", "-c", "user.email=shipit@example.invalid",
		"-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "Synthetic revision")
	revision := git("-C", repo, "rev-parse", "--verify", "HEAD")
	t.Logf("temporary Git repository created at revision %s using fake clock %s", revision, timestamp)

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, syntheticHarness, repo, timestamp)
	cmd.Dir = workspace
	payload, err := cmd.Output()
	if err != nil {
		t.Fatalf("invoke synthetic harness process: %v", err)
	}
	var result pullRequest
	if err := json.Unmarshal(payload, &result); err != nil {
		t.Fatalf("decode synthetic harness result: %v", err)
	}
	if result.Head.SHA != revision || !result.UpdatedAt.Equal(instant) {
		t.Fatalf("harness reported revision %q at %s; want %q at %s", result.Head.SHA, result.UpdatedAt, revision, instant)
	}
	badCmd := exec.CommandContext(ctx, executable, syntheticHarness, filepath.Join(workspace, "absent"), timestamp)
	badCmd.Dir = workspace
	badOutput, err := badCmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(string(badOutput), "read fixture revision") {
		t.Fatalf("invalid harness directory: expected exit 1 with revision error, got %v\n%s", err, badOutput)
	}
	t.Log("synthetic harness subprocess reported the fixture revision and rejected a missing repository")

	const pullPath = "/repos/fixture/shipit/pulls/1"
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+pullPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(payload); err != nil {
			t.Errorf("write synthetic SCM response: %v", err)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	request := func(path string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("request synthetic SCM: %v", err)
		}
		t.Cleanup(func() {
			if err := response.Body.Close(); err != nil {
				t.Errorf("close synthetic SCM response: %v", err)
			}
		})
		return response
	}
	response := request(pullPath)
	var observed pullRequest
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("synthetic SCM response: %s with content type %q", response.Status, response.Header.Get("Content-Type"))
	}
	if err := json.NewDecoder(response.Body).Decode(&observed); err != nil {
		t.Fatalf("decode synthetic SCM response: %v", err)
	}
	if observed != result {
		t.Fatalf("synthetic SCM response = %+v, want %+v", observed, result)
	}
	if missing := request("/repos/fixture/shipit/pulls/2"); missing.StatusCode != http.StatusNotFound {
		t.Fatalf("missing pull request status = %s, want 404", missing.Status)
	}
	t.Log("synthetic SCM served the fixture pull request and returned 404 for a missing pull request")

	assertPersistence(t, filepath.Join(workspace, "synthetic.db"), observed)
}

func assertPersistence(t *testing.T, path string, observed pullRequest) {
	t.Helper()
	open := func(readOnly bool) *bolt.DB {
		t.Helper()
		db, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: readOnly, Timeout: time.Second})
		if err != nil {
			t.Fatalf("open real bbolt database: %v", err)
		}
		return db
	}
	closeDB := func(db *bolt.DB) {
		t.Helper()
		if err := db.Close(); err != nil {
			t.Errorf("close real bbolt database: %v", err)
		}
	}

	bucketName, key := []byte("smoke"), []byte("pull-request")
	payload, err := json.Marshal(observed)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		db := open(false)
		defer closeDB(db)
		if err := db.Update(func(tx *bolt.Tx) error {
			bucket, err := tx.CreateBucket(bucketName)
			if err != nil {
				return err
			}
			return bucket.Put(key, payload)
		}); err != nil {
			t.Fatalf("commit real bbolt transaction: %v", err)
		}

		rollback := errors.New("synthetic transaction failure")
		if err := db.Update(func(tx *bolt.Tx) error {
			if err := tx.Bucket(bucketName).Put(key, []byte("uncommitted overwrite")); err != nil {
				return err
			}
			return rollback
		}); !errors.Is(err, rollback) {
			t.Fatalf("rollback error = %v, want %v", err, rollback)
		}
	}()

	db := open(true)
	defer closeDB(db)
	if err := db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(bucketName)
		if bucket == nil {
			return errors.New("persisted bucket is missing")
		}
		var persisted pullRequest
		if err := json.Unmarshal(bucket.Get(key), &persisted); err != nil {
			return err
		}
		if persisted != observed {
			return fmt.Errorf("persisted pull request = %+v, want %+v", persisted, observed)
		}
		return nil
	}); err != nil {
		t.Fatalf("verify reopened bbolt database: %v", err)
	}
	t.Log("real bbolt persisted the SCM result across reopen and discarded the failed transaction")
}
