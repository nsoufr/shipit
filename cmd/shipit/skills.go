package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/term"
)

const skillsHelp = `Usage: shipit [global options] skills <command>

Commands
  sync    Install or update the project's flow skills for Codex and Claude

Run shipit skills sync --help for its options.
`

const skillsSyncHelp = `Usage: shipit [global options] skills sync [--target codex|claude ...] [--skill-backup-dir DIR]
       [--replace-conflicts | --keep-conflicts]
       [--codex-executable PATH] [--claude-executable PATH]

Install or update flow skills in the current repository's main worktree.
Repository flows require daemon-recorded acceptance. Without --target both
harnesses are synchronized.
Updated skills are backed up first, by default to skill-backups in the Shipit
data directory. Rerunning is safe.

An edited, unmanaged or unrecognized skill, or a legacy duplicate, is a
conflict. On a terminal without --json, sync asks for each one whether to
replace it or keep it. Replacing first backs up the whole existing entry to
the backup directory. A kept skill is reported as kept and counts as
synchronized; the choice is remembered until its content or the source
changes. --replace-conflicts and --keep-conflicts answer every
conflict without asking. Otherwise conflicts are left unchanged and
reported, and the exit status is 1.
`

var (
	skillsSyncOptions = problem{"skills_options", "Check the skill targets, executable overrides and backup directory.", 2}
	skillsSyncProblem = problem{"skills_sync", "One or more requested skill installations need attention. Inspect the target results, then rerun shipit skills sync on a terminal to choose, or with --replace-conflicts or --keep-conflicts.", 1}
)

// skillsSyncResult is complete when every requested target is, else partial.
type skillsSyncResult struct {
	Version int                   `json:"version"`
	Status  string                `json:"status"`
	Skills  []skills.TargetResult `json:"skills"`
}

func skillsCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-help" || args[0] == "-h" {
		if len(args) > 1 {
			return nil, argumentError
		}
		return helpText(skillsHelp), nil
	}
	if args[0] != "sync" {
		return nil, argumentError
	}
	var opts skills.Options
	f := newFlags()
	finish := skillFlags(f, &opts, "target")
	if err := f.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		return helpText(skillsSyncHelp), nil
	} else if err != nil || f.NArg() != 0 || finish(global.json) != nil {
		return nil, argumentError
	}
	paths, runtime, err := global.directories()
	if err != nil {
		return nil, err
	}
	tree, err := project.DiscoverWorktree(ctx, "")
	if err != nil {
		return nil, err
	}
	main, err := project.MainWorktree(ctx, tree.Identity)
	if err != nil {
		return nil, skillSourceProblem("The project's main worktree must be available before syncing skills.")
	}
	if opts.BackupDir == "" {
		opts.BackupDir = filepath.Join(paths.DataDir, "skill-backups")
	}
	opts.ProtectedDirs = append(tree.ProtectedDirectories(), main.Root)
	opts.Project = &skills.ProjectInstall{Tree: main}
	if err := skills.ValidateOptions(opts); err != nil {
		return nil, skillsSyncOptions
	}
	if err := selectInstallFlow(ctx, daemon.Client{RuntimeDir: runtime}, paths.ConfigFile, opts.Project); err != nil {
		return nil, err
	}
	targets, err := skills.Install(ctx, opts)
	if err != nil {
		return nil, skillSourceProblem(err.Error())
	}
	result := skillsSyncResult{Version: 1, Status: "complete", Skills: targets}
	for _, target := range targets {
		if target.Status != skills.Complete {
			result.Status = "partial"
			return result, skillsSyncProblem
		}
	}
	return result, nil
}

func skillSourceProblem(message string) problem {
	return problem{"skill_source", message, 1}
}

// User and default flows can be installed without registering the project.
// An on-disk repository declaration always requires an exact acceptance.
func selectInstallFlow(ctx context.Context, client daemon.Client, configFile string, p *skills.ProjectInstall) error {
	manifest, err := flow.ReadRepository(p.Tree.Root)
	if err != nil {
		return skillSourceProblem(err.Error())
	}
	view, err := client.Flow(ctx, p.Tree.ID, "")
	switch {
	case err == nil:
		if view.Problem != "" {
			return skillSourceProblem(view.Problem)
		}
		if manifest != nil || view.Source == "repository" {
			if manifest == nil || manifest.Digest != view.AcceptedDigest || len(view.Paused) != 0 {
				return skillSourceProblem("Accept the current repository flow with shipit flow accept before syncing skills.")
			}
			p.Source = skills.Source{Directory: p.Tree.Root, Digests: manifest.Files}
			p.Definition = manifest.Definition
			return nil
		}
	case manifest != nil:
		return skillSourceProblem("Run the daemon and accept the repository flow with shipit flow accept before syncing skills.")
	case errors.Is(err, daemon.ErrUnavailable), errors.Is(err, tracking.ErrNotFound), errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ECONNREFUSED):
		// Offline or unregistered. Only configured user bytes can be selected.
	default:
		return err
	}
	cfg, err := config.Load(configFile)
	if err != nil {
		return err
	}
	name, definition := cfg.Flow(p.Tree.ID)
	p.Definition = definition
	if name != "default" {
		p.Source.Directory = filepath.Dir(configFile)
	}
	return nil
}

// skillFlags reads the installer options init and skills sync share. Once
// parsed, the returned function sets the executable and root overrides and
// the conflict policy: a flag answers every conflict, and a terminal
// without --json asks for each one.
func skillFlags(f flags, opts *skills.Options, targetFlag string) func(structured bool) error {
	text := func(name string, target *string) {
		f.Func(name, "", f.once(name, func(value string) error {
			if value == "" {
				return argumentError
			}
			*target = value
			return nil
		}))
	}
	text("skill-backup-dir", &opts.BackupDir)
	f.Func(targetFlag, "", func(value string) error {
		opts.Targets = append(opts.Targets, skills.Target(value))
		return nil
	})
	var codex, claude skills.Override
	for target, override := range map[skills.Target]*skills.Override{skills.Codex: &codex, skills.Claude: &claude} {
		text(string(target)+"-executable", &override.Executable)
		text(string(target)+"-skills-dir", &override.SkillsDir)
		text(string(target)+"-legacy-dir", &override.LegacyDir)
	}
	var replace, keep bool
	f.boolean("replace-conflicts", &replace)
	f.boolean("keep-conflicts", &keep)
	return func(structured bool) error {
		opts.Overrides = map[skills.Target]skills.Override{skills.Codex: codex, skills.Claude: claude}
		switch {
		case replace && keep:
			return argumentError
		case replace:
			opts.Conflicts = skills.ReplaceConflicts
		case keep:
			opts.Conflicts = skills.KeepConflicts
		case !structured && term.IsTerminal(int(terminal.In.Fd())) && term.IsTerminal(int(terminal.Out.Fd())):
			opts.Conflicts, opts.Ask = skills.AskConflicts, (&conflictPrompt{in: terminal.In, out: terminal.Out}).ask
		}
		return nil
	}
}

var conflictReasons = map[skills.Reason]string{
	skills.ReasonEdited:       "edited managed skill",
	skills.ReasonUnmanaged:    "unmanaged skill with the same name",
	skills.ReasonUnrecognized: "unrecognized directory",
	skills.ReasonDuplicate:    "legacy or duplicate skill with the same name",
}

// conflictPrompt asks on the terminal. Replace all and keep all answer the
// remaining questions of the run. End of input or an interrupt decides
// nothing, so the conflict stays reported.
type conflictPrompt struct {
	in    io.Reader
	out   io.Writer
	lines chan string
	all   skills.Decision
}

func (p *conflictPrompt) ask(ctx context.Context, c skills.SkillConflict) skills.Decision {
	if p.all != skills.Undecided {
		return p.all
	}
	if p.lines == nil {
		p.lines = make(chan string)
		go func() {
			defer close(p.lines)
			for scanner := bufio.NewScanner(p.in); scanner.Scan(); {
				p.lines <- scanner.Text()
			}
		}()
	}
	reason := conflictReasons[c.Reason]
	article := "a"
	if strings.ContainsRune("aeiou", rune(reason[0])) {
		article = "an"
	}
	fmt.Fprintf(p.out, "%s skill %s conflicts with %s %s.\n  Project destination %q\n  Existing %q\n"+
		"Replacing backs up the existing entry first.\n", c.Target, c.Skill, article, reason, c.Destination, c.Path)
	for {
		fmt.Fprint(p.out, "Replace it? r = replace, k = keep, ra = replace all, ka = keep all [k]: ")
		var line string
		var open bool
		select {
		case <-ctx.Done():
		case line, open = <-p.lines:
		}
		if !open {
			fmt.Fprintln(p.out)
			return skills.Undecided
		}
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "", "k", "keep":
			return skills.Keep
		case "r", "replace":
			return skills.Replace
		case "ka", "keep all":
			p.all = skills.Keep
			return skills.Keep
		case "ra", "replace all":
			p.all = skills.Replace
			return skills.Replace
		}
		fmt.Fprintln(p.out, "Answer r, k, ra or ka.")
	}
}

func formatSkillsSync(result skillsSyncResult) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Skills sync %s\n", result.Status)
	formatSkillTargets(&out, result.Skills)
	return out.String()
}

// formatSkillTargets lists each target and skill outcome with conflicts,
// kept and replaced entries, and backups.
func formatSkillTargets(out *strings.Builder, targets []skills.TargetResult) {
	for _, target := range targets {
		fmt.Fprintf(out, "%s skills %s", target.Target, target.Status)
		if target.Version != "" {
			fmt.Fprintf(out, " (%s, bundle version %d)", target.Version, target.BundleVersion)
		}
		fmt.Fprintln(out)
		if target.Error != "" {
			fmt.Fprintf(out, "  %q\n", target.Error)
		}
		for _, skill := range target.Skills {
			fmt.Fprintf(out, "  %s %s", skill.Name, skill.Status)
			for _, path := range []string{skill.ConflictPath, skill.KeptPath} {
				if path != "" {
					fmt.Fprintf(out, " at %q", path)
				}
			}
			if skill.Reason != "" {
				fmt.Fprintf(out, " (%s)", conflictReasons[skill.Reason])
			}
			if skill.BackupPath != "" {
				fmt.Fprintf(out, " (backup %q)", skill.BackupPath)
			}
			fmt.Fprintln(out)
			for _, replaced := range skill.Replaced {
				fmt.Fprintf(out, "    %q (%s) backed up to %q\n", replaced.Path, conflictReasons[replaced.Reason], replaced.BackupPath)
			}
		}
	}
}

func writeSkillsSyncProblem(w io.Writer, p problem, structured bool, result skillsSyncResult) error {
	if structured {
		return writeJSON(w, struct {
			Error problem          `json:"error"`
			Sync  skillsSyncResult `json:"sync"`
		}{p, result})
	}
	_, err := fmt.Fprintf(w, "%s\nshipit: %s\n", formatSkillsSync(result), p.Message)
	return err
}
