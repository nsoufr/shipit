package daemon

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestOwnedWorktreeUsesOnlyEffectiveFlowSkills(t *testing.T) {
	const skill = "---\nname: inspect\ndescription: Review the card.\n---\nReview the original report.\n"
	for _, mode := range []string{"user", "accepted", "uncommitted skill", "uncommitted companion", "changed", "unaccepted", "invalid repository", "invalid configuration", "corrupt acceptance", "invalid skill", "tracked destination"} {
		t.Run(mode, func(t *testing.T) {
			f := newResourceFixture(t)
			ctx := t.Context()
			run := f.run(t, mode)
			path := filepath.Join(f.repo, flow.RepositoryFile)
			skillPath := filepath.Join(f.repo, "author", "SKILL.md")
			cfgFile := filepath.Join(f.data, "skill-config.json")
			definition := `{"phases":[{"name":"intake","skills":{"inspect":"author/SKILL.md"}}],"done":"intake"}`
			resourceOK(t, os.Mkdir(filepath.Dir(skillPath), 0700))
			wantSkill := false
			switch mode {
			case "user":
				f.resources.configFile = cfgFile
				resourceOK(t, os.WriteFile(cfgFile, []byte(`{"version":1,"flows":{"named":`+definition+`},"projects":{"`+string(f.owner)+`":{"flow":"named"}}}`), 0600))
				resourceOK(t, os.Mkdir(filepath.Join(f.data, "author"), 0700))
				resourceOK(t, os.WriteFile(filepath.Join(f.data, "author", "SKILL.md"), []byte(skill), 0600))
				wantSkill = true
			case "invalid configuration":
				f.resources.configFile = cfgFile
				resourceOK(t, os.WriteFile(cfgFile, []byte("{}"), 0600))
			case "invalid repository":
				resourceOK(t, os.WriteFile(path, []byte("{}"), 0600))
			case "corrupt acceptance":
				resourceOK(t, f.db.Write([]store.Change{{Namespace: "project.flow.acceptance", Key: string(f.owner), Value: []byte("{}")}},
					[]store.NewEvent{{Namespace: "fixture", Data: []byte("injected state")}}))
			default:
				content := skill
				if mode == "invalid skill" {
					content = "missing skill frontmatter"
				}
				resourceOK(t, os.WriteFile(path, []byte(definition), 0600))
				resourceOK(t, os.WriteFile(skillPath, []byte(content), 0600))
				if mode != "unaccepted" {
					identity, err := project.Discover(ctx, f.repo)
					resourceOK(t, err)
					_, err = f.local.EnsureProjectRepository(identity)
					resourceOK(t, err)
					view, err := resolveFlow(ctx, f.local, "", f.owner, "")
					resourceOK(t, err)
					_, err = resolveFlow(ctx, f.local, "", f.owner, view.Repository.Digest)
					resourceOK(t, err)
				}
				if mode != "uncommitted skill" {
					fixtureGit(t, f.repo, "add", "author")
					fixtureGit(t, f.repo, "commit", "-m", "committed skill fixture")
					f.commit = fixtureGit(t, f.repo, "rev-parse", "HEAD")
				}
				if mode == "uncommitted companion" {
					resourceOK(t, os.WriteFile(filepath.Join(f.repo, "author", "reference.txt"), []byte("reviewed but uncommitted"), 0600))
					view, err := resolveFlow(ctx, f.local, "", f.owner, "")
					resourceOK(t, err)
					_, err = resolveFlow(ctx, f.local, "", f.owner, view.Repository.Digest)
					resourceOK(t, err)
				}
				if mode == "tracked destination" {
					dest := filepath.Join(f.repo, ".agents", "skills", "inspect", "SKILL.md")
					resourceOK(t, os.MkdirAll(filepath.Dir(dest), 0700))
					resourceOK(t, os.WriteFile(dest, []byte("tracked project content\n"), 0600))
					fixtureGit(t, f.repo, "add", ".agents")
					fixtureGit(t, f.repo, "commit", "-m", "authored fixture")
					f.commit = fixtureGit(t, f.repo, "rev-parse", "HEAD")
				}
				if mode == "changed" {
					resourceOK(t, os.WriteFile(skillPath, []byte(skill+"Changed source.\n"), 0600))
				}
				wantSkill = mode == "accepted" || mode == "tracked destination"
			}
			owned, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
			resourceOK(t, err)
			if owned.State != tracking.ResourcesReady {
				t.Fatalf("skill fallback changed worktree readiness: %+v", owned)
			}
			installed := filepath.Join(owned.Worktree, ".agents", "skills", "inspect", "SKILL.md")
			if mode == "tracked destination" {
				data, err := os.ReadFile(installed)
				resourceOK(t, err)
				if string(data) != "tracked project content\n" {
					t.Fatal("worktree setup overwrote the tracked skill")
				}
			} else if wantSkill {
				data, err := os.ReadFile(installed)
				resourceOK(t, err)
				if len(data) <= len(skill) || string(data[:len(skill)]) != skill {
					t.Fatalf("installed skill diverged from the effective flow: %q", data)
				}
			} else {
				_, err := os.Stat(installed)
				resourceError(t, err, os.ErrNotExist)
			}
			if mode == "uncommitted skill" || mode == "uncommitted companion" {
				// Replaying worktree preparation for the same run does not open another episode.
				bundle, err := f.local.GetRunResources(f.owner, run.ID)
				resourceOK(t, err)
				f.resources.installWorkspaceSkills(ctx, workspace{bundle: bundle, owned: owned})
				page, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
				resourceOK(t, err)
				page.Items = slices.DeleteFunc(page.Items, func(entry tracking.InboxEntry) bool {
					return entry.Provenance.Author != "shipit-worktree-skills"
				})
				if len(page.Items) != 1 || page.Items[0].Kind != tracking.InboxIntegrationFailure {
					t.Fatalf("expected one worktree skill mismatch notice: %+v", page.Items)
				}
				path := filepath.Join(f.data, page.Items[0].Provenance.Reference)
				body, err := os.ReadFile(path)
				resourceOK(t, err)
				if !strings.Contains(string(body), string(run.ID)) || !strings.Contains(string(body), "does not match") {
					t.Fatalf("run log does not describe the rejected skill tree: %q", body)
				}
				logs, err := os.ReadDir(filepath.Dir(path))
				resourceOK(t, err)
				if len(logs) != 1 {
					t.Fatalf("preparation replay retained %d run logs, want 1", len(logs))
				}
				// A failed diagnostic write leaves the owned checkout usable.
				create := createDiagnosticLog
				t.Cleanup(func() { createDiagnosticLog = create })
				createDiagnosticLog = func(string, string) (*os.File, error) { return nil, os.ErrPermission }
				var logged strings.Builder
				original := log.Writer()
				log.SetOutput(&logged)
				f.resources.installWorkspaceSkills(ctx, workspace{bundle: bundle, owned: owned})
				log.SetOutput(original)
				// The operator log names the failure to record the notice, not the mismatch it was recording.
				if line := logged.String(); !strings.Contains(line, "could not record the worktree skill mismatch") ||
					!strings.Contains(line, os.ErrPermission.Error()) || strings.Contains(line, "does not match") {
					t.Fatalf("diagnostic failure logged the wrong error: %q", line)
				}
				stillReady, err := f.resources.Get(f.owner, run.ID)
				resourceOK(t, err)
				if stillReady.State != tracking.ResourcesReady {
					t.Fatalf("diagnostic failure changed worktree readiness: %+v", stillReady)
				}
			}
			_, err = os.Stat(filepath.Join(owned.Worktree, ".agents", "skills", "shipit-shape", "SKILL.md"))
			resourceError(t, err, os.ErrNotExist)
			_, err = f.resources.Release(ctx, f.owner, run.ID)
			resourceOK(t, err)
		})
	}
}

func TestOwnedWorktreeDoesNotResolveSkillsThroughMissingMainCheckout(t *testing.T) {
	f := newResourceFixture(t)
	w := f.journal(t, f.run(t, "workspace ownership before source loss"))
	resourceOK(t, os.Rename(f.repo, f.repo+"-moved"))
	f.resources.installWorkspaceSkills(t.Context(), w)
	_, err := os.Stat(w.owned.Worktree)
	resourceError(t, err, os.ErrNotExist)
}

func TestWorktreeSkillMismatchPublicationFailures(t *testing.T) {
	for _, mode := range []string{"unsafe directory", "cannot create log", "cannot write log", "missing project"} {
		t.Run(mode, func(t *testing.T) {
			f := newResourceFixture(t)
			w := f.journal(t, f.run(t, "failed worktree diagnostic"))
			injected := errors.New("synthetic diagnostic failure")
			want := injected
			switch mode {
			case "unsafe directory":
				resourceOK(t, os.WriteFile(filepath.Join(f.data, "run-logs"), nil, 0600))
				want = ErrUnsafePath
			case "cannot create log", "cannot write log":
				create := createDiagnosticLog
				t.Cleanup(func() { createDiagnosticLog = create })
				createDiagnosticLog = func(dir, pattern string) (*os.File, error) {
					if mode == "cannot create log" {
						return nil, injected
					}
					f, err := create(dir, pattern)
					resourceOK(t, err)
					resourceOK(t, f.Close())
					return f, nil
				}
				if mode == "cannot write log" {
					want = os.ErrClosed
				}
			case "missing project":
				w.bundle.ProjectID = project.ID(strings.Repeat("f", 64))
				want = tracking.ErrNotFound
			}
			resourceError(t, f.resources.recordWorktreeSkillMismatch(w, injected), want)
			page, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
			resourceOK(t, err)
			if len(page.Items) != 0 {
				t.Fatalf("publication failure left an inbox notice: %+v", page.Items)
			}
		})
	}
}

func TestOwnedWorktreeSkillsFollowTrackedLinksInsideTheCheckout(t *testing.T) {
	const skill = "---\nname: inspect\ndescription: Review the card.\n---\nReview the original report.\n"
	f := newResourceFixture(t)
	ctx := t.Context()
	resourceOK(t, os.WriteFile(filepath.Join(f.repo, flow.RepositoryFile),
		[]byte(`{"phases":[{"name":"intake","skills":{"inspect":"author/SKILL.md"}}],"done":"intake"}`), 0600))
	resourceOK(t, os.Mkdir(filepath.Join(f.repo, "author"), 0700))
	resourceOK(t, os.WriteFile(filepath.Join(f.repo, "author", "SKILL.md"), []byte(skill), 0600))
	linked := filepath.Join(f.repo, ".agents", "skills", "debug-scheduling")
	resourceOK(t, os.MkdirAll(linked, 0700))
	resourceOK(t, os.WriteFile(filepath.Join(linked, "SKILL.md"), []byte("---\nname: debug-scheduling\ndescription: Debug.\n---\nSteps.\n"), 0600))
	claude := filepath.Join(f.repo, ".claude", "skills")
	resourceOK(t, os.MkdirAll(claude, 0700))
	resourceOK(t, os.Symlink("../../.agents/skills/debug-scheduling", filepath.Join(claude, "debug-scheduling")))
	identity, err := project.Discover(ctx, f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	view, err := resolveFlow(ctx, f.local, "", f.owner, "")
	resourceOK(t, err)
	_, err = resolveFlow(ctx, f.local, "", f.owner, view.Repository.Digest)
	resourceOK(t, err)
	fixtureGit(t, f.repo, "add", "author", ".agents", ".claude", flow.RepositoryFile)
	fixtureGit(t, f.repo, "commit", "-m", "tracked skill links")
	f.commit = fixtureGit(t, f.repo, "rev-parse", "HEAD")

	var logged strings.Builder
	original := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(original)
	run := f.run(t, "tracked links")
	owned, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	for _, harness := range []string{".agents", ".claude"} {
		if _, err := os.Stat(filepath.Join(owned.Worktree, harness, "skills", "inspect", "SKILL.md")); err != nil {
			t.Fatalf("%s skill missing behind a tracked link: %v", harness, err)
		}
	}
	if logged.Len() != 0 {
		t.Fatalf("tracked links inside the checkout were reported: %q", logged.String())
	}
	_, err = f.resources.Release(ctx, f.owner, run.ID)
	resourceOK(t, err)

	// A link that leaves the checkout still blocks that harness, and the
	// operator log says why.
	resourceOK(t, os.Symlink(t.TempDir(), filepath.Join(claude, "outside")))
	fixtureGit(t, f.repo, "add", ".claude")
	fixtureGit(t, f.repo, "commit", "-m", "escaping link")
	f.commit = fixtureGit(t, f.repo, "rev-parse", "HEAD")
	run = f.run(t, "escaping link")
	owned, err = f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	if _, err := os.Stat(filepath.Join(owned.Worktree, ".claude", "skills", "inspect", "SKILL.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an opaque link did not block the Claude installation: %v", err)
	}
	if line := logged.String(); !strings.Contains(line, "could not prepare all claude worktree skills for run "+string(run.ID)) ||
		!strings.Contains(line, "outside") || !strings.Contains(line, "unsafe skill path") {
		t.Fatalf("operator log does not say why skills were not prepared: %q", line)
	}
}
