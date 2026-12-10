package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/skills"
)

const skillsHelp = `Usage: shipit [global options] skills <command>

Commands
  sync    Install or update Shipit's bundled skills for Codex and Claude

Run shipit skills sync --help for its options.
`

const skillsSyncHelp = `Usage: shipit [global options] skills sync [--target codex|claude ...] [--skill-backup-dir DIR]
       [--codex-executable PATH] [--codex-skills-dir DIR --codex-legacy-dir DIR]
       [--claude-executable PATH] [--claude-skills-dir DIR --claude-legacy-dir DIR]

Install or update Shipit's bundled skills in personal Codex and Claude skills
with the same installer as init, without registering a repository or
contacting the daemon. Without --target both harnesses are synchronized.
Updated skills are backed up first, by default to skill-backups in the Shipit
data directory. Edited, unmanaged and unrecognized skills are left unchanged
and reported as conflicts. Rerunning is safe.
`

var (
	skillsSyncOptions = problem{"skills_options", "Check the requested skill targets, executable and root overrides, and backup directory.", 2}
	skillsSyncProblem = problem{"skills_sync", "One or more requested skill installations need attention. Inspect the target results and rerun shipit skills sync after resolving them.", 1}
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
	overrides := skillFlags(f, &opts, "target")
	if err := f.Parse(args[1:]); errors.Is(err, flag.ErrHelp) {
		return helpText(skillsSyncHelp), nil
	} else if err != nil || f.NArg() != 0 {
		return nil, argumentError
	}
	opts.Overrides = overrides()
	if opts.BackupDir == "" {
		paths, err := config.ResolvePaths(global.configDir, global.dataDir)
		if err != nil {
			return nil, err
		}
		opts.BackupDir = paths.DataDir + "/skill-backups"
	}
	targets, err := skills.Install(ctx, opts)
	if err != nil {
		return nil, skillsSyncOptions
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

// skillFlags reads the installer options init and skills sync share. The
// returned function yields the executable and root overrides once parsed.
func skillFlags(f flags, opts *skills.Options, targetFlag string) func() map[skills.Target]skills.Override {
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
	return func() map[skills.Target]skills.Override {
		return map[skills.Target]skills.Override{skills.Codex: codex, skills.Claude: claude}
	}
}

func formatSkillsSync(result skillsSyncResult) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Skills sync %s\n", result.Status)
	formatSkillTargets(&out, result.Skills)
	return out.String()
}

// formatSkillTargets lists each target and skill outcome with conflicts and
// backups.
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
			if skill.ConflictPath != "" {
				fmt.Fprintf(out, " at %q", skill.ConflictPath)
			}
			if skill.BackupPath != "" {
				fmt.Fprintf(out, " (backup %q)", skill.BackupPath)
			}
			fmt.Fprintln(out)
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
