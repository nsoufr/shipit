package daemon

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

var errProbeEvidence = errors.New("invalid deployment probe evidence")

func probePrompt(commit string) string {
	return skills.DeploymentProbeGuide() + "\nAssigned revision: " + commit + "\n"
}

type probeAnswer struct {
	Revision        string                         `json:"revision"`
	Script          string                         `json:"script"`
	Sources         []string                       `json:"sources"`
	Services        []string                       `json:"services"`
	Environments    []string                       `json:"environments"`
	Observations    []string                       `json:"observations"`
	Gaps            []string                       `json:"gaps"`
	GapRequirements []tracking.ProbeGapRequirement `json:"gap_requirements"`
}

func (w *probeWorker) checkCandidate(ctx context.Context, identity project.Identity, run tracking.ProbeRun, answer string) (tracking.ProbeCandidate, error) {
	var input probeAnswer
	if len(answer) > 7000 || json.Unmarshal([]byte(answer), &input, json.RejectUnknownMembers(true)) != nil ||
		input.Revision != run.Commit || len(input.Sources) == 0 || len(input.Sources) > 12 {
		return tracking.ProbeCandidate{}, errProbeEvidence
	}
	candidate := tracking.ProbeCandidate{Script: input.Script, Services: input.Services, Environments: input.Environments,
		Observations: input.Observations, Gaps: input.Gaps, GapRequirements: input.GapRequirements, Syntax: "unavailable", Protocol: tracking.ProbeProtocol}
	git := resourceGit{commonDir: identity.CommonDir}
	var seen []string
	for _, source := range input.Sources {
		if path.Clean(source) != source || path.IsAbs(source) || source == "." || source == ".." ||
			strings.HasPrefix(source, "../") || !tracking.ValidProbeText(source) || slices.Contains(seen, source) {
			return tracking.ProbeCandidate{}, errProbeEvidence
		}
		record, err := git.run(ctx, "", "--literal-pathspecs", "ls-tree", "-z", run.Commit, "--", source)
		header, file, found := strings.Cut(string(record), "\t")
		mode, object, separated := strings.Cut(header, " blob ")
		if err != nil || !found || !separated || file != source+"\x00" ||
			(mode != "100644" && mode != "100755") || !tracking.ValidResourceCommit(object) {
			return tracking.ProbeCandidate{}, errProbeEvidence
		}
		seen = append(seen, source)
		candidate.Sources = append(candidate.Sources, tracking.ProbeSource{Path: source, Blob: object})
	}
	if !candidate.Valid() || w.containsProbeSecret(run.ProjectID, candidate) {
		return tracking.ProbeCandidate{}, errProbeEvidence
	}
	candidate.Syntax = probeSyntax(ctx, candidate.Script)
	return candidate, nil
}

func (w *probeWorker) containsProbeSecret(owner project.ID, candidate tracking.ProbeCandidate) bool {
	settings, err := config.Load(w.cfg.ConfigFile)
	if err != nil {
		// Preserve no model content when the token binding cannot be checked.
		return true
	}
	binding, _ := settings.BuildBinding(owner)
	token := os.Getenv(binding.TokenEnv)
	if token == "" {
		return false
	}
	if strings.Contains(candidate.Script, token) {
		return true
	}
	for _, source := range candidate.Sources {
		if strings.Contains(source.Path, token) {
			return true
		}
	}
	for _, group := range [][]string{candidate.Services, candidate.Environments, candidate.Observations, candidate.Gaps} {
		for _, item := range group {
			if strings.Contains(item, token) {
				return true
			}
		}
	}
	for _, requirement := range candidate.GapRequirements {
		if strings.Contains(requirement.Gap, token) || strings.Contains(requirement.Service, token) ||
			strings.Contains(requirement.Environment, token) {
			return true
		}
	}
	return false
}

func probeSyntax(ctx context.Context, script string) string {
	// Feed bytes only as parser input. Never add a script path, a command
	// string, startup configuration or the daemon's environment.
	cmd := exec.CommandContext(ctx, "/bin/sh", "-n", "-s")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	cmd.Dir = "/"
	cmd.Stdin = strings.NewReader(script)
	err := cmd.Run()
	if err == nil {
		return "passed"
	}
	var exit *exec.ExitError
	if ctx.Err() == nil && errors.As(err, &exit) {
		return "failed"
	}
	return "unavailable"
}
