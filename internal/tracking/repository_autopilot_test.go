package tracking

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
)

func TestRepositoryAutopilotDefaults(t *testing.T) {
	for _, tc := range []struct {
		name     string
		migrated bool
	}{
		{name: "new"},
		{name: "migrated", migrated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := projectID(95)
			dir := t.TempDir()
			require(t, os.Mkdir(filepath.Join(dir, "inspect"), 0700))
			require(t, os.WriteFile(filepath.Join(dir, "inspect", "SKILL.md"), []byte("Fixture skill."), 0600))
			manifest := func(phases string) *flow.Manifest {
				t.Helper()
				body := `{"done":"existing","phases":[` + phases + `]}`
				require(t, os.WriteFile(filepath.Join(dir, flow.RepositoryFile), []byte(body), 0600))
				result, err := flow.ReadRepository(dir)
				require(t, err)
				return result
			}
			const autoOn = `,"skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on"}}`
			const autoOff = `,"skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"off"}}`
			firstPhases := `{"name":"existing"` + autoOff + `,{"name":"new"` + autoOn + `,{"name":"off"` + autoOff
			first := manifest(firstPhases)
			definition := flow.Definition{Phases: append([]flow.Phase(nil), first.Definition.Phases[:1]...), Done: "existing"}
			// A previously configured on state must survive the repository's off default.
			initial := *definition.Phases[0].Autopilot
			initial.Default = "on"
			definition.Phases[0].Autopilot = &initial
			p, err := local.CreateProjectWithFlow(owner, ProjectDraft{Name: "Repository defaults"}, definition)
			require(t, err)
			existing := AutopilotState{Enabled: true, Revision: 1}
			if tc.migrated {
				change, event := deliveryWrite(projectNamespace, string(owner), p)
				require(t, db.Write([]store.Change{change}, []store.NewEvent{event}))
				damageDeliveryFixture(t, db, autopilotNamespace, autopilotKey(owner, "existing"), nil)
				existing.Enabled = false
			}

			base := FlowView{ProjectID: owner, Source: "user", Definition: definition, Repository: first}
			_, err = local.ReviewFlow(base, first, "")
			require(t, err)
			before, err := readAutopilot(db, owner, "new")
			require(t, err)
			assertEqual(t, before, AutopilotState{})
			if !tc.migrated {
				damageDeliveryFixture(t, db, autopilotNamespace, autopilotKey(owner, "new"), []byte("invalid"))
				_, err = local.ReviewFlow(base, first, first.Digest)
				assertError(t, err, store.ErrCorrupt)
				current, err := local.CurrentFlow(base)
				require(t, err)
				assertEqual(t, current.AcceptedDigest, "")
				damageDeliveryFixture(t, db, autopilotNamespace, autopilotKey(owner, "new"), nil)
			}
			accepted, err := local.ReviewFlow(base, first, first.Digest)
			require(t, err)
			// Acceptance publishes the initial control records in the same write.
			if !tc.migrated {
				state, err := readAutopilot(db, owner, "new")
				require(t, err)
				assertEqual(t, state, AutopilotState{Enabled: true, Revision: 1})
			}
			view, err := local.ObserveAutopilots(t.Context(), accepted, "", 0)
			require(t, err)
			assertEqual(t, view.Autopilots["existing"], existing)
			assertEqual(t, view.Autopilots["new"], AutopilotState{Enabled: !tc.migrated, Revision: 1})
			assertEqual(t, view.Autopilots["off"], AutopilotState{Revision: 1})
			assertEqual(t, view.ExecutionPaused, true)

			second := manifest(firstPhases + `,{"name":"later"` + autoOn)
			view.Repository = second
			accepted, err = local.ReviewFlow(view, second, second.Digest)
			require(t, err)
			view, err = local.ObserveAutopilots(t.Context(), accepted, "", 0)
			require(t, err)
			assertEqual(t, view.Autopilots["later"], AutopilotState{Revision: 1})
			assertEqual(t, view.Autopilots["new"], AutopilotState{Enabled: !tc.migrated, Revision: 1})
		})
	}
}

func TestRepositoryAutopilotDefaultsAfterFirstAcceptanceWithoutAutopilots(t *testing.T) {
	local, _ := backendFixture(t)
	owner := createProject(t, local, projectID(96)).ID
	dir := t.TempDir()
	require(t, os.Mkdir(filepath.Join(dir, "inspect"), 0700))
	require(t, os.WriteFile(filepath.Join(dir, "inspect", "SKILL.md"), []byte("Fixture skill."), 0600))
	path := filepath.Join(dir, flow.RepositoryFile)
	require(t, os.WriteFile(path, []byte(`{"done":"queue","phases":[{"name":"queue"}]}`), 0600))
	first, err := flow.ReadRepository(dir)
	require(t, err)
	base := FlowView{ProjectID: owner, Source: "default", Definition: flow.Default(), Repository: first}
	view, err := local.ReviewFlow(base, first, first.Digest)
	require(t, err)

	require(t, os.WriteFile(path, []byte(`{"done":"queue","phases":[{"name":"queue","skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on"}}]}`), 0600))
	second, err := flow.ReadRepository(dir)
	require(t, err)
	view.Repository = second
	view, err = local.ReviewFlow(view, second, second.Digest)
	require(t, err)
	view, err = local.ObserveAutopilots(t.Context(), view, "", 0)
	require(t, err)
	assertEqual(t, view.Autopilots["queue"], AutopilotState{Revision: 1})
}
