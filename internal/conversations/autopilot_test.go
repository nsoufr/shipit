package conversations

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	runA = "run_0123456789abcdef0123456789abcdef"
	runB = "run_fedcba9876543210fedcba9876543210"
	runC = "run_00000000000000000000000000000001"
	runD = "run_00000000000000000000000000000002"
)

// daemonBrief is the prompt the daemon gives an autopilot run.
func daemonBrief(card, phase, run string) string {
	return "Shipit task " + card + " in project p (phase " + phase + ", revision 4, run " + run +
		").\nUse the executable in SHIPIT_BIN with task report and --run-id " + run + " to report the outcome.\n" +
		"<untrusted_task_title_x>Fix login</untrusted_task_title_x>"
}

func daemonInlineBrief(skill, card, phase, run string) string {
	return "Shipit sent the " + skill + " skill inline because the harness lacks its current version. Follow its instructions for the task below.\n\n# Skill\n\n" +
		daemonBrief(card, phase, run)
}

func checkout(root, run string) string { return filepath.Join(root, run, "checkout-"+run) }

type autopilotStore struct {
	name   string
	source Source
	// add records a transcript of id in dir whose first user message is prompt.
	add func(id, dir, prompt string, mod time.Time)
}

func autopilotStores(t *testing.T) []autopilotStore {
	t.Helper()
	claude, codex := t.TempDir(), t.TempDir()
	return []autopilotStore{
		{"claude", NewClaude(claude), func(id, dir, prompt string, mod time.Time) {
			claudeFile(t, claude, dir, id, mod, claudeUser(t, dir, prompt, nil))
		}},
		{"codex", NewCodex(codex), func(id, dir, prompt string, mod time.Time) {
			codexFile(t, codex, "2026/12/20", "rollout-"+id+".jsonl", mod, meta(id, dir, ""), codexUser(prompt))
		}},
	}
}

func sessionID(n int) string { return fmt.Sprintf("%08d-0000-4000-8000-000000000000", n) }

func TestTask74AutopilotTranscriptsInRunCheckoutsAreTheTaskConversations(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, s := range autopilotStores(t) {
		t.Run(s.name, func(t *testing.T) {
			data := t.TempDir()
			root, foreign := filepath.Join(data, "workspaces", "project"), filepath.Join(data, "workspaces", "another")
			// One run checkout still exists; the other was removed with its run.
			existing, removed := checkout(root, runA), checkout(root, runB)
			ok(t, os.MkdirAll(existing, 0o700))
			s.add(sessionID(1), existing, "$shipit-delegate "+daemonBrief(task, "build", runA), now)
			s.add(sessionID(2), removed, daemonInlineBrief("shipit-qa", task, "qa", runB), now.Add(-time.Minute))
			// Claude records a slash command with its arguments.
			command := "$shipit-delegate " + daemonBrief(task, "build", runC)
			if s.name == "claude" {
				command = "<command-message>shipit-delegate</command-message>\n<command-name>/shipit-delegate</command-name>\n<command-args>" +
					daemonBrief(task, "build", runC) + "</command-args>"
			}
			s.add(sessionID(3), checkout(root, runC), command, now.Add(-2*time.Minute))
			// A run without a skill mark, and with a phase that is no phase name.
			s.add(sessionID(4), checkout(root, runD), daemonBrief(task, "Not/Valid", runD), now.Add(-3*time.Minute))

			// Not this task's autopilot conversations:
			// the checkout of another project,
			s.add(sessionID(10), checkout(foreign, runA), "$shipit-delegate "+daemonBrief(task, "build", runA), now)
			// malformed checkout shapes,
			for i, dir := range []string{
				filepath.Join(root, runA, "checkout-"+runB),
				filepath.Join(root, runA),
				filepath.Join(root, "run_0123", "checkout-run_0123"),
				filepath.Join(root, runA, "checkout-"+runA, "nested"),
				filepath.Join(root, "nested", runA, "checkout-"+runA),
				filepath.Join("workspaces", "project", runA, "checkout-"+runA),
			} {
				s.add(sessionID(11+i), dir, "$shipit-delegate "+daemonBrief(task, "build", runA), now)
			}
			// a prompt that names another run than its directory,
			s.add(sessionID(20), checkout(root, runA), "$shipit-delegate "+daemonBrief(task, "build", runB), now)
			// a prompt whose two run IDs disagree,
			s.add(sessionID(21), checkout(root, runA), strings.Replace("$shipit-delegate "+daemonBrief(task, "build", runA), "--run-id "+runA, "--run-id "+runB, 1), now)
			// a prompt the daemon did not write, and one that only quotes it,
			s.add(sessionID(22), checkout(root, runA), "Shipit task "+task+" in project p (build, revision 4): Fix login", now)
			s.add(sessionID(23), checkout(root, runA), "Review this prior prompt:\n"+daemonBrief(task, "build", runA), now)
			// and another task's run.
			s.add(sessionID(24), checkout(root, runA), "$shipit-delegate "+daemonBrief(other, "build", runA), now)

			q := Query{Task: task, Dirs: []string{"/work/repo"}, RunRoots: []string{root, filepath.Join("workspaces", "project"), ""}}
			found, err := Find(t.Context(), []Source{s.source}, q)
			ok(t, err)
			if len(found) != 4 {
				t.Fatalf("found %+v", found)
			}
			want := []Conversation{
				{ID: sessionID(1), Dir: existing, Run: runA, Phase: "build", Title: "shipit-delegate"},
				{ID: sessionID(2), Dir: removed, Run: runB, Phase: "qa", Title: "shipit-qa"},
				{ID: sessionID(3), Dir: checkout(root, runC), Run: runC, Phase: "build", Title: "shipit-delegate"},
				{ID: sessionID(4), Dir: checkout(root, runD), Run: runD, Phase: "", Title: summarize(daemonBrief(task, "Not/Valid", runD))},
			}
			for i, w := range want {
				got := found[i]
				if got.Harness != s.name || got.ID != w.ID || got.Dir != w.Dir || got.Run != w.Run || got.Phase != w.Phase ||
					got.Title != w.Title || got.DispatchToken != "" || got.Summary == "" {
					t.Errorf("conversation %d = %+v, want %+v", i, got, w)
				}
			}
			// The roots of another project find none of them.
			found, err = Find(t.Context(), []Source{s.source}, Query{Task: task, Dirs: []string{"/work/repo"}, RunRoots: []string{filepath.Join(data, "workspaces", "third")}})
			ok(t, err)
			if len(found) != 0 {
				t.Fatalf("another project's roots found %+v", found)
			}
			// Without roots a run checkout is no place for conversations.
			found, err = Find(t.Context(), []Source{s.source}, Query{Task: task, Dirs: []string{"/work/repo"}})
			ok(t, err)
			if len(found) != 0 {
				t.Fatalf("no roots found %+v", found)
			}
		})
	}
}

func TestTask74DaemonPromptInAProjectWorktreeIsListedWithItsRun(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, s := range autopilotStores(t) {
		t.Run(s.name, func(t *testing.T) {
			work := "/work/repo"
			s.add(sessionID(1), work, "/shipit-build "+daemonBrief(task, "build", runA), now)
			s.add(sessionID(2), work, "Shipit task "+task+" in project p (build, revision 4, session "+idA+"): Fix login", now.Add(-time.Minute))
			found, err := Find(t.Context(), []Source{s.source}, Query{Task: task, Dirs: []string{work}})
			ok(t, err)
			if len(found) != 2 || found[0].Run != runA || found[0].Phase != "build" || found[0].Title != "shipit-build" || found[0].Dir != work ||
				found[1].Run != "" || found[1].DispatchToken != idA || found[1].Phase != "build" {
				t.Fatalf("found %+v", found)
			}
		})
	}
}

func TestTask74ClaudeReadsRunCheckoutSlugsWithinTheStoreBounds(t *testing.T) {
	store, outside, data := t.TempDir(), t.TempDir(), t.TempDir()
	root := filepath.Join(data, "workspaces", "project")
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	prompt := func(run string) string { return "/shipit-delegate " + daemonBrief(task, "build", run) }
	claudeFile(t, store, checkout(root, runA), idA, now, claudeUser(t, checkout(root, runA), prompt(runA), nil))
	// A slug directory that is a symlink out of the store is never read,
	write(t, filepath.Join(outside, idB+".jsonl"), claudeUser(t, checkout(root, runB), prompt(runB), nil), now)
	ok(t, os.Symlink(outside, filepath.Join(store, "projects", claudeSlug(checkout(root, runB)))))
	// nor a symlinked transcript, nor a name that is no session ID,
	slug := filepath.Join(store, "projects", claudeSlug(checkout(root, runC)))
	ok(t, os.MkdirAll(slug, 0o700))
	ok(t, os.Symlink(filepath.Join(outside, idB+".jsonl"), filepath.Join(slug, idB+".jsonl")))
	write(t, filepath.Join(slug, "notes.jsonl"), claudeUser(t, checkout(root, runC), prompt(runC), nil), now)
	// nor a slug whose two runs differ, nor a regular file named as a slug.
	claudeFile(t, store, filepath.Join(root, runA, "checkout-"+runB), idC, now, claudeUser(t, checkout(root, runA), prompt(runA), nil))
	write(t, filepath.Join(store, "projects", claudeSlug(checkout(root, runD))), "file", now)

	source := NewClaude(store)
	q := Query{Task: task, RunRoots: []string{root}}
	found, err := source.Find(t.Context(), q)
	ok(t, err)
	if len(found) != 1 || found[0].ID != idA || found[0].Run != runA {
		t.Fatalf("found %+v", found)
	}
	if len(source.store.cache) != 1 {
		t.Fatalf("opened %d transcripts", len(source.store.cache))
	}
	// A checkout also given as a directory is read once.
	found, err = source.Find(t.Context(), Query{Task: task, Dirs: []string{checkout(root, runA)}, RunRoots: []string{root, root}})
	ok(t, err)
	if len(found) != 1 {
		t.Fatalf("a directory listed twice found %+v", found)
	}
	// An unchanged transcript is not opened again.
	path := filepath.Join(store, "projects", claudeSlug(checkout(root, runA)), idA+".jsonl")
	ok(t, os.Chmod(path, 0))
	found, err = source.Find(t.Context(), q)
	ok(t, err)
	if len(found) != 1 || found[0].ID != idA {
		t.Fatalf("cached find %+v", found)
	}
	ok(t, os.Chmod(path, 0o600))

	// More run transcripts than one find opens are reported as partial,
	// newest first.
	for i := range maxFiles + 1 {
		run := fmt.Sprintf("run_%032x", i+16)
		claudeFile(t, store, checkout(root, run), sessionID(i+100), now.Add(time.Duration(i+1)*time.Second),
			claudeUser(t, checkout(root, run), prompt(run), nil))
	}
	found, err = source.Find(t.Context(), q)
	if !errors.Is(err, ErrPartial) || len(found) != maxFiles || found[0].ID != sessionID(maxFiles+100) {
		t.Fatalf("bounded find: %d found, %v", len(found), err)
	}
	// A transcript whose head holds no first message within the window
	// makes its run checkout's results partial.
	small := t.TempDir()
	claudeFile(t, small, checkout(root, runA), idA, now, jsonLine(t, map[string]any{"type": "summary", "cwd": checkout(root, runA)})+strings.Repeat("x", headLimit))
	if found, err := NewClaude(small).Find(t.Context(), q); !errors.Is(err, ErrPartial) || len(found) != 0 {
		t.Fatalf("unread head: %+v %v", found, err)
	}
}
