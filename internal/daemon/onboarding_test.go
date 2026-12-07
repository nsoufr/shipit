package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestOnboardingRegistrationCASAndOfferCollision(t *testing.T) {
	cfg := layout(t)
	if err := os.Mkdir(cfg.DataDir, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := filepath.Join(filepath.Dir(cfg.DataDir), "checkout")
	cmd := exec.CommandContext(t.Context(), "git", "init", "-q", repo)
	cmd.Env = project.GitEnvironment(cmd.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	identity, err := project.Discover(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	id := identity.ID
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var mutex sync.Mutex
	var clockCalls int
	clocked := make(chan struct{}, 2)
	release := make(chan struct{})
	local := tracking.NewLocal(db, func() time.Time {
		mutex.Lock()
		clockCalls++
		call := clockCalls
		mutex.Unlock()
		if call <= 2 {
			clocked <- struct{}{}
			<-release
		}
		return at
	})

	input := OnboardingReceipt{ProjectID: id, ConfigStatus: "published",
		Config: &config.Project{Backend: config.Local, Concurrency: 20, Roles: map[string]config.Route{}}}
	var outcomes [2]OnboardingReceipt
	var writes sync.WaitGroup
	for i, name := range []string{"first", "second"} {
		writes.Go(func() {
			outcomes[i] = registerOnboarding(local, identity, tracking.ProjectDraft{Name: name}, input)
		})
	}
	<-clocked
	<-clocked
	close(release)
	writes.Wait()
	first, second := outcomes[0], outcomes[1]
	if first.Registration == second.Registration || !first.valid(id) || !second.valid(id) ||
		*first.Project != *second.Project || first.Project.Revision != 1 ||
		first.Repository == nil || second.Repository == nil || *first.Repository != *second.Repository ||
		first.Repository.CommonDir != identity.CommonDir || first.OfferID != second.OfferID || first.OfferID != tracking.DeploymentProbeOfferID(id) {
		t.Fatalf("contended onboarding = %+v, %+v", first, second)
	}
	offer, err := local.GetInboxEntry(id, first.OfferID)
	if err != nil {
		t.Fatal(err)
	}
	offer.Message = "Some other offer"
	body, err := json.Marshal(offer)
	if err != nil {
		t.Fatal(err)
	}
	// A foreign record at the deterministic inbox identity must remain intact.
	onboardingStoreWrite(t, db, "inbox.entries."+string(id), string(offer.ID), body)
	draft := tracking.ProjectDraft{Name: "keep existing name"}
	if got := registerOnboarding(local, identity, draft, input); !got.valid(id) || got.Failure != OnboardingOffer ||
		got.Registration != "existing" || got.Execution == nil || got.OfferID != "" {
		t.Fatalf("offer collision masked partial registration: %+v", got)
	}
	onboardingStoreWrite(t, db, "project.execution", string(id), []byte(`{}`))
	if got := registerOnboarding(local, identity, draft, input); !got.valid(id) || got.Failure != OnboardingRegistration ||
		got.Registration != "existing" || got.Project == nil || got.Execution != nil {
		t.Fatalf("execution read failure masked registration: %+v", got)
	}
	onboardingStoreWrite(t, db, "project.repositories", string(id), []byte(`{}`))
	if got := registerOnboarding(local, identity, draft, input); !got.valid(id) || got.Failure != OnboardingBinding ||
		got.Registration != "existing" || got.Project == nil || got.Repository != nil {
		t.Fatalf("repository collision masked partial registration: %+v", got)
	}
	onboardingStoreWrite(t, db, "tracking.projects", string(id), []byte(`{}`))
	if got := registerOnboarding(local, identity, draft, input); !got.valid(id) || got.Failure != OnboardingRegistration ||
		got.Registration != "" || got.Project != nil {
		t.Fatalf("registry read failure claimed a project: %+v", got)
	}
}

func onboardingStoreWrite(t *testing.T, db *store.Store, namespace, key string, value []byte) {
	t.Helper()
	if err := db.Write([]store.Change{{Namespace: namespace, Key: key, Value: value}}, []store.NewEvent{{Namespace: "onboarding.test"}}); err != nil {
		t.Fatalf("inject storage fault: %v", err)
	}
}

func TestOnboardingWireRevalidatesRepositoryAndCurrentConfig(t *testing.T) {
	cfg := layout(t)
	root := filepath.Dir(cfg.DataDir)
	repo := filepath.Join(root, "repo")
	cmd := exec.CommandContext(t.Context(), "git", "init", "-q", repo)
	cmd.Env = project.GitEnvironment(cmd.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	worktree, err := project.DiscoverWorktree(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConfigFile = filepath.Join(root, "config", "config.json")
	if err := os.Mkdir(filepath.Dir(cfg.ConfigFile), 0700); err != nil {
		t.Fatal(err)
	}
	params := OnboardingRequest{ProjectID: worktree.ID, Checkout: worktree.Root, ConfigFile: cfg.ConfigFile, DataDir: cfg.DataDir, Name: "Project"}
	cancel, done := start(t, cfg)
	client := Client{RuntimeDir: cfg.RuntimeDir}

	bad := params
	bad.Name = " "
	if _, err := client.Onboard(t.Context(), bad); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("invalid draft: %v", err)
	}
	bad = params
	bad.ProjectID = project.ID(strings.Repeat("c", 64))
	if _, err := client.Onboard(t.Context(), bad); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("incorrect Git identity: %v", err)
	}
	for _, tc := range []struct {
		config string
		want   OnboardingFailure
	}{{`{"version":1,"backend":"todoist"}`, OnboardingBackend}, {`{"version":55}`, OnboardingConfig}} {
		if err := os.WriteFile(cfg.ConfigFile, []byte(tc.config), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := client.Onboard(t.Context(), params)
		if err != nil || got.Failure != tc.want || got.Config != nil || got.Project != nil {
			t.Fatalf("configuration preconditions: %+v %v", got, err)
		}
	}
	if _, err := client.GetProject(t.Context(), params.ProjectID); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("failed config registered a project: %v", err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	cfg.ConfigFile = filepath.Join(repo, "config.json")
	cancel, done = start(t, cfg)
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	params.ConfigFile = cfg.ConfigFile
	if got, err := client.Onboard(t.Context(), params); err != nil || got.Failure != OnboardingRepoPath {
		t.Fatalf("wire bypass wrote into the checkout: %+v %v", got, err)
	}
	if _, err := os.Lstat(cfg.ConfigFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("onboarding wrote into a repository: %v", err)
	}
}

func TestOnboardingReceiptRejectsContradictions(t *testing.T) {
	id := project.ID(strings.Repeat("a", 64))
	other := project.ID(strings.Repeat("b", 64))
	for _, tc := range []struct {
		name   string
		result OnboardingReceipt
		want   bool
	}{
		{"foreign scope", OnboardingReceipt{ProjectID: other, Failure: OnboardingMismatch}, false},
		{"false settings", OnboardingReceipt{ProjectID: id, ConfigStatus: "published", Failure: OnboardingRegistration}, false},
		{"invalid route", OnboardingReceipt{ProjectID: id, ConfigStatus: "published", Failure: OnboardingRegistration,
			Config: &config.Project{Backend: config.Local, Concurrency: 1, Roles: map[string]config.Route{"qa": {Harness: "other"}}}}, false},
		{"different registration", OnboardingReceipt{ProjectID: id, Registration: "existing", Project: &tracking.Project{ID: other}, Failure: OnboardingRegistration}, false},
		{"false execution", OnboardingReceipt{ProjectID: id, Execution: &tracking.ExecutionControl{ProjectID: id}, Failure: OnboardingMismatch}, false},
		{"foreign repository outside registration", OnboardingReceipt{ProjectID: id, Failure: OnboardingMismatch,
			Repository: &tracking.ProjectRepository{ProjectID: other, CommonDir: "/other"}}, false},
		{"unknown failure", OnboardingReceipt{ProjectID: id, Failure: "other"}, false},
		{"config uncertain", OnboardingReceipt{ProjectID: id, Failure: OnboardingConfigUnsure, ConfigStatus: "uncertain"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.result.valid(id) != tc.want {
				t.Fatalf("unexpected receipt validation for %+v", tc.result)
			}
		})
	}
	var uncertain OnboardingReceipt
	uncertain.recordConfig(config.Project{}, false, config.ErrPublishUncertain)
	if uncertain.Failure != OnboardingConfigUnsure || uncertain.ConfigStatus != "uncertain" || uncertain.Config != nil {
		t.Fatalf("uncertain configuration was claimed as published: %+v", uncertain)
	}
}
