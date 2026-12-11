package tracking

import "testing"

func TestFlowReadabilityRechecksConcurrentNoticeAndUsesReadFastPath(t *testing.T) {
	local, _ := backendFixture(t)
	owner := createProject(t, local, projectID(94)).ID
	const path = "/synthetic/flow"
	noWriter := metricsContextHook{Context: t.Context(), onDone: func() {
		t.Fatal("unchanged readability observation attempted to acquire the writer")
	}}
	require(t, local.ObserveFlowReadability(noWriter, owner, ""))
	require(t, local.ObserveFlowReadability(t.Context(), owner, path))
	require(t, local.ObserveFlowReadability(t.Context(), owner, path))
	concurrentThird := metricsContextHook{Context: t.Context(), onDone: func() {
		require(t, local.ObserveFlowReadability(t.Context(), owner, path))
	}}
	require(t, local.ObserveFlowReadability(concurrentThird, owner, path))
	require(t, local.ObserveFlowReadability(noWriter, owner, path))
	page, err := local.ListInboxEntries(owner, InboxFilter{}, PageRequest{})
	require(t, err)
	assertEqual(t, len(page.Items), 1)
	require(t, local.ObserveFlowReadability(t.Context(), owner, ""))
	require(t, local.ObserveFlowReadability(noWriter, owner, ""))
}
