package tracking

func (b QABaseline) usesBaseline(baseline QABaseline) bool {
	return baseline.Outcome == QABaselineSucceeded && baseline.TaskID == b.TaskID &&
		baseline.RunID == b.BaselineRun && baseline.Report == b.BaselineReport &&
		baseline.Repository == b.Repository && baseline.Subject == b.Subject &&
		baseline.Plan == b.Plan && baseline.Split == b.Split && baseline.DecisionVersion == b.DecisionVersion &&
		baseline.PRHeadRevision == b.PRHeadRevision
}
