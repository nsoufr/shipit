package daemon

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

var qaVerdictStageNames = [...]string{"Baseline", "Correctness and security", "Applicability", "UI plan", "UI execution", "API", "Background"}

type qaVerdictSummary struct {
	stages   []string
	findings []string
	gaps     []string
}

func (w qaBaselineWorker) finalizeQA(ctx context.Context) error {
	settings, err := config.Load(w.cfg.ConfigFile)
	if err != nil {
		return nil // The baseline scheduler reports this configuration outage.
	}
	local := w.runner.resources.local
	for cursor := ""; ctx.Err() == nil; {
		projects, err := local.ListProjects(tracking.PageRequest{Cursor: cursor})
		if err != nil {
			return err
		}
		for _, owner := range projects.Items {
			selection, _ := settings.Project(owner.ID)
			if selection.Backend != config.Local {
				continue
			}
			for after := ""; ctx.Err() == nil; {
				tasks, err := local.ListTasks(owner.ID, tracking.PageRequest{Cursor: after})
				if err != nil {
					return err
				}
				for _, task := range tasks.Items {
					if task.Phase != tracking.PhaseQA || task.Status != tracking.StatusRunning && task.Status != tracking.StatusFailed {
						continue
					}
					if err := w.finalizeQATask(ctx, settings, task); err != nil &&
						!errors.Is(err, tracking.ErrConflict) && !errors.Is(err, store.ErrConflict) {
						return err
					}
				}
				if after = tasks.NextCursor; after == "" {
					break
				}
			}
		}
		if cursor = projects.NextCursor; cursor == "" {
			break
		}
	}
	return w.deliverQAVerdicts(ctx, settings)
}

func (w qaBaselineWorker) finalizeQATask(ctx context.Context, settings config.Config, task tracking.Task) error {
	local := w.runner.resources.local
	attempt, err := local.QAAttemptForVerdict(task)
	if err != nil || attempt.Baseline.RunID == "" {
		return err
	}
	summary, err := w.summarizeQA(ctx, task, attempt)
	if err != nil {
		return err
	}
	verdict := tracking.QAVerdict{Attempt: attempt}
	binding, bound := settings.BuildBinding(task.ProjectID)
	var token string
	if bound && binding.Repository == attempt.Baseline.Subject.Pull.Repository {
		token = os.Getenv(binding.TokenEnv)
		upstream, connectionErr := w.buildPublisher(binding, token)
		if connectionErr == nil {
			verdict.Scope, verdict.TokenEnv = upstream.Scope(), binding.TokenEnv
			observed, err := observeQASubject(ctx, upstream, attempt.Baseline.Subject.Pull)
			if err == nil {
				verdict.Observed = &observed
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if verdict.Observed == nil {
		summary.gaps = append(summary.gaps, "The current open upstream PR subject could not be verified.")
	} else if *verdict.Observed != attempt.Baseline.Subject {
		summary.gaps = append(summary.gaps, "The current upstream PR subject differs from this attempt's head, base or stable identity.")
	}
	verdict.Outcome = summary.outcome(attempt.Complete())
	verdict.Body = summary.render(verdict)
	if token != "" && strings.Contains(verdict.Body, token) {
		return errQAEvidence
	}
	return local.RecordQAVerdict(task, verdict)
}

func (w qaBaselineWorker) summarizeQA(ctx context.Context, task tracking.Task, attempt tracking.QAAttempt) (qaVerdictSummary, error) {
	var summary qaVerdictSummary
	var applicability *qaFacetDecisions
	for i, stage := range attempt.Stages() {
		name := qaVerdictStageNames[i]
		if stage.RunID == "" {
			if i >= 3 && applicability != nil && applicability.all()[max(i-4, 0)].Disposition == "not_applicable" {
				summary.stages = append(summary.stages, name+" — source-backed not applicable")
			} else {
				summary.gaps = append(summary.gaps, name+" did not produce applicable terminal evidence.")
			}
			continue
		}
		summary.stages = append(summary.stages, fmt.Sprintf("%s — %s, run %s", name, stage.Outcome, stage.RunID))
		facets, err := w.summarizeQAStage(ctx, task, stage, name, &summary)
		if err != nil {
			return qaVerdictSummary{}, err
		}
		if i == 2 {
			applicability = facets
		}
	}
	return summary, nil
}

func (w qaBaselineWorker) summarizeQAStage(ctx context.Context, task tracking.Task, row tracking.QABaseline,
	name string, summary *qaVerdictSummary) (*qaFacetDecisions, error) {
	if row.Report.ID == "" {
		summary.gaps = append(summary.gaps, name+" has no normalized report.")
		return nil, nil
	}
	run, err := w.runner.resources.local.GetRun(task.ProjectID, row.RunID)
	if err != nil {
		return nil, err
	}
	content, err := w.runner.artifacts.OpenQABaselineEvidence(ctx, run)
	if err != nil && !errors.Is(err, tracking.ErrArtifactContent) && !errors.Is(err, tracking.ErrUnsafeArtifact) {
		return nil, err
	}
	if err == nil {
		body, err := boundedArtifactText(content, harness.MaxCaptureBytes)
		if err == nil {
			facets, ok := summary.readStage(row, name, body)
			if ok {
				return facets, nil
			}
		}
	}
	summary.gaps = append(summary.gaps, name+" normalized evidence could not be verified.")
	return nil, ctx.Err()
}

func (s *qaVerdictSummary) readStage(row tracking.QABaseline, name, body string) (*qaFacetDecisions, bool) {
	switch {
	case row.Specialized.Kind != "":
		evidence, err := parseSpecializedEvidence(row, body)
		if err != nil || !qaVerdictStageOutcome(row, evidence.Outcome) {
			return nil, false
		}
		s.addGaps(name, evidence.Gaps)
		if evidence.Report != nil && evidence.Report.Review != nil &&
			!s.addReview(name, *evidence.Report.Review, evidence.SupportedFindingIndices, len(evidence.Gaps) == 0) {
			return nil, false
		}
		if row.Specialized.Kind == tracking.QAApplicability && evidence.Report != nil {
			facets := evidence.Report.Facets
			if row.Outcome == tracking.QACorrectnessPass && (facets == nil || facets.required() != row.RequiredFacets) {
				return nil, false
			}
			if facets != nil {
				for i, decision := range facets.all() {
					if decision.Disposition == "unknown" {
						s.gaps = append(s.gaps, [...]string{"UI", "API", "Background"}[i]+" applicability remains unknown.")
					}
					if row.Outcome == tracking.QACorrectnessPass {
						s.stages = append(s.stages, fmt.Sprintf("%s applicability — %s at %s", [...]string{"UI", "API", "Background"}[i],
							decision.Disposition, qaVerdictSource(decision.Sources[0])))
					}
				}
			}
			if row.Outcome == tracking.QACorrectnessPass {
				return facets, true
			}
		}
	case row.BaselineRun != "":
		var evidence correctnessEvidence
		if json.Unmarshal([]byte(body), &evidence, json.RejectUnknownMembers(true)) != nil ||
			evidence.Subject != row.Subject || evidence.BaselineRun != row.BaselineRun || evidence.BaselineReport != row.BaselineReport ||
			evidence.Outcome != evidence.observedOutcome() || !qaVerdictStageOutcome(row, evidence.Outcome) {
			return nil, false
		}
		s.addGaps(name, evidence.Gaps)
		if evidence.Report != nil && (validateCorrectnessReport(*evidence.Report, row.QABaselineSpec) != nil ||
			!s.addReview(name, *evidence.Report, evidence.SupportedFindingIndices, len(evidence.Gaps) == 0)) {
			return nil, false
		}
	default:
		var evidence qaBaselineEvidence
		if json.Unmarshal([]byte(body), &evidence, json.RejectUnknownMembers(true)) != nil || evidence.Subject != row.Subject ||
			evidence.Outcome != evidence.observedOutcome() || !qaVerdictStageOutcome(row, evidence.Outcome) {
			return nil, false
		}
		s.addGaps(name, evidence.Gaps)
		for _, omission := range evidence.Omissions {
			s.addGaps(name, []string{omission.Reason})
		}
		for _, check := range evidence.Checks {
			cite := fmt.Sprintf("head %s:%d", qaVerdictText(check.Path), check.Line)
			if check.ExitCode == nil {
				s.gaps = append(s.gaps, name+" required check has no verified command result at "+cite)
				continue
			}
			observed := fmt.Sprintf("%s — %s returned %d (%s)", name, qaVerdictText(check.Command), *check.ExitCode, cite)
			if *check.ExitCode != 0 {
				s.findings = append(s.findings, observed)
			} else {
				s.stages = append(s.stages, observed)
			}
		}
	}
	return nil, true
}

func qaVerdictStageOutcome(row tracking.QABaseline, outcome tracking.QABaselineOutcome) bool {
	return row.Outcome == outcome || row.Outcome == tracking.QABaselineIncomplete || row.Outcome == tracking.QABaselineSuperseded
}

func (s *qaVerdictSummary) addReview(name string, report correctnessReport, indices []int, verified bool) bool {
	for _, index := range indices {
		if index < 0 || index >= len(report.Findings) {
			return false
		}
	}
	s.addGaps(name, report.Gaps)
	if verified && len(report.Gaps) == 0 {
		s.stages = append(s.stages, name+" inspected "+qaVerdictSource(report.Inspected[0]))
	}
	for _, index := range indices {
		finding := report.Findings[index]
		s.findings = append(s.findings, fmt.Sprintf("%s — %s (%s). Trigger %s. Expected %s. Observed %s. Impact %s.",
			name, qaVerdictSource(finding.Location), finding.Basis,
			qaVerdictSnippet(finding.Trigger, 65), qaVerdictSnippet(finding.Expected, 65),
			qaVerdictSnippet(finding.Observed, 65), qaVerdictSnippet(finding.Impact, 65)))
	}
	return true
}

func (s *qaVerdictSummary) addGaps(name string, gaps []string) {
	for _, gap := range gaps {
		s.gaps = append(s.gaps, name+" — "+qaVerdictText(gap))
	}
}

func (s qaVerdictSummary) outcome(complete bool) tracking.QAVerdictOutcome {
	if len(s.findings) != 0 {
		return tracking.QAVerdictFindings
	}
	if !complete || len(s.gaps) != 0 {
		return tracking.QAVerdictIncomplete
	}
	return tracking.QAVerdictPass
}

func (s qaVerdictSummary) render(v tracking.QAVerdict) string {
	baseline := v.Attempt.Baseline
	var out strings.Builder
	fmt.Fprintf(&out, "## Shipit QA — %s\n\nHead: `%s`\n\nBase: `%s`\n\nBaseline run: `%s`\n\n",
		v.Outcome, baseline.Subject.Head.SHA, baseline.Subject.Base.SHA, baseline.RunID)
	for _, group := range []struct {
		title string
		lines []string
	}{{"Stage evidence", s.stages}, {"Findings", s.findings}, {"Verification gaps", s.gaps}} {
		if len(group.lines) == 0 {
			continue
		}
		fmt.Fprintln(&out, "### "+group.title)
		start, written := out.Len(), 0
		for _, line := range group.lines {
			if written == 24 || out.Len()-start+len(line) > 8<<10 {
				break
			}
			fmt.Fprintln(&out, "- "+line)
			written++
		}
		if written != len(group.lines) {
			fmt.Fprintf(&out, "- %d additional entries retained in the pinned stage reports.\n", len(group.lines)-written)
		}
		fmt.Fprintln(&out)
	}
	out.WriteString("This report covers the stated revisions. GitHub may change the pull request between preflight and publication.")
	return out.String()
}

func qaVerdictSource(source correctnessSource) string {
	return fmt.Sprintf("%s %s:%d", source.Revision, qaVerdictText(source.Path), source.Line)
}

func qaVerdictText(value string) string {
	return qaVerdictSnippet(value, 140)
}

func qaVerdictSnippet(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > limit {
		value = string(runes[:limit]) + "…"
	}
	return "`" + strings.NewReplacer("`", "′", "@", "＠").Replace(value) + "`"
}
