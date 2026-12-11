package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const defaultWatcherTimeout = 30 * time.Second

type watcherKey struct {
	phaseScriptKey
	number int
	task   tracking.TaskID
}

func (key watcherKey) logDirectory() string {
	return filepath.Join("phase-watchers", string(key.project), key.phase, strconv.Itoa(key.number), string(key.task))
}

type watcherSpec struct {
	script     phaseScript
	definition flow.Watcher
	digest     [32]byte
	control    uint64
	interval   time.Duration
	timeout    time.Duration
}

func (spec watcherSpec) same(other watcherSpec) bool {
	return spec.digest == other.digest && spec.control == other.control &&
		spec.script.dir == other.script.dir && spec.script.source == other.script.source &&
		reflect.DeepEqual(spec.definition, other.definition)
}

type watcherAttempt struct {
	spec   watcherSpec
	next   time.Time
	cancel context.CancelFunc
	done   <-chan struct{}
}

func (w autopilotWorker) loopWatchers(ctx context.Context, host scriptHost) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var processes sync.WaitGroup
	defer processes.Wait()
	states := make(map[watcherKey]watcherAttempt)
	start := func(child context.Context, key watcherKey, spec watcherSpec) <-chan struct{} {
		done := make(chan struct{})
		processes.Go(func() {
			defer close(done)
			w.runWatcher(child, key, spec, host)
		})
		return done
	}
	for ctx.Err() == nil {
		desired := w.desiredWatchers(ctx)
		reconcileWatchers(ctx, time.Now(), states, desired, start)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func reconcileWatchers(ctx context.Context, now time.Time, states map[watcherKey]watcherAttempt,
	desired map[watcherKey]watcherSpec, start func(context.Context, watcherKey, watcherSpec) <-chan struct{}) {
	for key, state := range states {
		spec, wanted := desired[key]
		if !wanted || !state.spec.same(spec) {
			state.cancel()
			state.next = time.Time{}
			states[key] = state
		}
		select {
		case <-state.done:
			state.cancel()
			if !wanted {
				delete(states, key)
			}
		default:
			// Keep ownership until teardown finishes, even if the card
			// returns to this phase or the watcher changes in the meantime.
			delete(desired, key)
		}
	}
	for key, spec := range desired {
		if now.Before(states[key].next) || ctx.Err() != nil {
			continue
		}
		child, cancel := context.WithCancel(ctx)
		states[key] = watcherAttempt{spec, now.Add(spec.interval), cancel, start(child, key, spec)}
	}
}

func (w autopilotWorker) desiredWatchers(ctx context.Context) map[watcherKey]watcherSpec {
	local := w.runner.resources.local
	result := make(map[watcherKey]watcherSpec)
	settings, err := config.Load(w.cfg.ConfigFile)
	if err != nil {
		return result
	}
	for page := (tracking.PageRequest{}); ctx.Err() == nil; {
		projects, err := local.ListProjects(page)
		if err != nil {
			break
		}
		for _, p := range projects.Items {
			control, err := local.GetProjectExecution(p.ID)
			if err != nil || control.State != tracking.ExecutionEnabled {
				continue
			}
			name, definition := settings.Flow(p.ID)
			current, err := local.CurrentFlow(tracking.FlowView{ProjectID: p.ID, Name: name, Definition: definition})
			if err != nil || !slices.ContainsFunc(current.Definition.Phases, func(phase flow.Phase) bool { return len(phase.Watchers) > 0 }) {
				continue
			}
			w.projectWatchers(ctx, p.ID, control.Revision, result)
		}
		if projects.NextCursor == "" {
			break
		}
		page.Cursor = projects.NextCursor
	}
	return result
}

func (w autopilotWorker) projectWatchers(ctx context.Context, owner project.ID, control uint64, result map[watcherKey]watcherSpec) {
	local := w.runner.resources.local
	view, err := resolveFlow(ctx, local, w.cfg.ConfigFile, owner, "")
	if err != nil {
		return
	}
	repo, err := local.GetProjectRepository(owner)
	if err != nil {
		return
	}
	tree, err := project.MainWorktree(ctx, project.Identity{ID: owner, CommonDir: repo.CommonDir})
	if err != nil {
		return
	}
	byPhase := make(map[tracking.Phase]map[int]watcherSpec)
	for _, phase := range view.Definition.Phases {
		if !view.PhaseTrusted(phase.Name) {
			continue
		}
		for index, watcher := range phase.Watchers {
			source, content, err := w.readPhaseExecutable(view, watcher.Script)
			if err != nil {
				continue
			}
			interval, _ := time.ParseDuration(watcher.Interval)
			timeout := defaultWatcherTimeout
			if watcher.Timeout != "" {
				timeout, _ = time.ParseDuration(watcher.Timeout)
			}
			name := tracking.Phase(phase.Name)
			if byPhase[name] == nil {
				byPhase[name] = make(map[int]watcherSpec)
			}
			byPhase[name][index+1] = watcherSpec{phaseScript{phaseScriptKey{owner, phase.Name}, tree.Root, source, content},
				watcher, sha256.Sum256(content), control, interval, timeout}
		}
	}
	for page := (tracking.PageRequest{}); len(byPhase) != 0 && ctx.Err() == nil; {
		tasks, err := local.ListTasks(owner, page)
		if err != nil {
			return
		}
		for _, task := range tasks.Items {
			for index, spec := range byPhase[task.Phase] {
				statuses := spec.definition.Statuses
				if len(statuses) == 0 || slices.Contains(statuses, string(task.Status)) {
					result[watcherKey{spec.script.key, index, task.ID}] = spec
				}
			}
		}
		if tasks.NextCursor == "" {
			return
		}
		page.Cursor = tasks.NextCursor
	}
}

func (w autopilotWorker) runWatcher(ctx context.Context, key watcherKey, spec watcherSpec, host scriptHost) {
	timeout, cancel := context.WithTimeout(ctx, spec.timeout)
	defer cancel()
	substitute := strings.NewReplacer("$task_id", string(key.task), "$phase", key.phase, "$project_id", string(key.project))
	args := make([]string, len(spec.definition.Args))
	for i, arg := range spec.definition.Args {
		args[i] = substitute.Replace(arg)
	}
	dir := key.logDirectory()
	err := w.runPhaseProcess(timeout, spec.script, host, filepath.Join(w.runner.resources.dataDir, dir), key.task, args)
	if ctx.Err() != nil || err == nil {
		return
	}
	message := fmt.Sprintf("Watcher %d in phase %s failed.", key.number, key.phase)
	if errors.Is(timeout.Err(), context.DeadlineExceeded) {
		message = fmt.Sprintf("Watcher %d in phase %s timed out.", key.number, key.phase)
	}
	if err := w.runner.resources.local.EnsureWatcherFailure(key.project, key.task, dir, message); err != nil {
		log.Printf("shipit: watcher inbox notice needs attention for project %s phase %s", key.project, key.phase)
	}
}
