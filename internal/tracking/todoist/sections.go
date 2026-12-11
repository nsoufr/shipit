package todoist

import (
	"context"
	"slices"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const sectionCreateKind = "section_add"

var defaultPhases = func() []tracking.Phase {
	var phases []tracking.Phase
	for _, name := range flow.Default().Names() {
		phases = append(phases, tracking.Phase(name))
	}
	return phases
}()

func (row connection) phases() []tracking.Phase {
	if len(row.Phases) == 0 {
		return defaultPhases
	}
	return row.Phases
}

func (row connection) firstPhase() tracking.Phase { return row.phases()[0] }

func (row connection) hasPhase(phase tracking.Phase) bool {
	return slices.Contains(row.phases(), phase)
}

func (row connection) sectionAttempts() string { return row.bindingNamespace("section-attempt") }

// prepareSections verifies existing identities before it adopts any matching
// names. Keep inactive phase mappings reserved for when those phases return.
func (b *Backend) prepareSections(ctx context.Context, c *Client, row *connection) (tracking.Phase, error) {
	remote, err := c.currentProject(ctx, row.RemoteProject)
	if err != nil {
		return "", err
	}
	if remote.Archived || remote.Deleted {
		return "", GapBinding
	}
	sections, err := c.ListSections(ctx, row.RemoteProject)
	if err != nil {
		return "", err
	}
	active := make(map[tracking.Phase]ResourceID)
	for phase, id := range row.Sections {
		if row.hasPhase(phase) {
			active[phase] = id
		}
	}
	if len(active) != 0 {
		if _, err := BindSections(row.RemoteProject, active, sections); err != nil {
			return "", err
		}
	}

	var missing tracking.Phase
	for _, phase := range row.phases() {
		if row.Sections[phase] != "" {
			continue
		}
		// Never infer the outcome of a previously attempted creation by name.
		attempt, err := b.db.Get(row.sectionAttempts(), string(phase))
		if err != nil {
			return "", err
		}
		var id ResourceID
		if attempt == nil {
			id, err = matchingSection(sections, phase)
			if err != nil {
				return "", err
			}
		}
		if id != "" {
			if !row.bindSection(phase, id) {
				return "", GapBinding
			}
		} else if missing == "" {
			missing = phase
		}
	}
	return missing, nil
}

func matchingSection(sections []Section, phase tracking.Phase) (ResourceID, error) {
	var id ResourceID
	for _, section := range sections {
		if section.Name == PhaseSectionName(phase) && !section.Archived && !section.Deleted {
			if id != "" {
				return "", GapBinding
			}
			id = section.ID
		}
	}
	return id, nil
}

func (b *Backend) planSection(row connection, raw []byte, phase tracking.Phase) error {
	attempt, err := b.db.Get(row.sectionAttempts(), string(phase))
	if err != nil {
		return err
	}
	if attempt != nil || row.Blocked != "" {
		return GapBinding
	}
	// Phase and project are already verified, and both IDs are generated UUIDs.
	cmd, _ := AddSection(OperationID(newUUID()), TempID(newUUID()), Existing(row.RemoteProject), PhaseSectionName(phase))
	return b.plan(row, raw, operation{Section: phase},
		[]store.Condition{{Namespace: row.sectionAttempts(), Key: string(phase)}}, cmd)
}

func (row *connection) bindSection(phase tracking.Phase, id ResourceID) bool {
	for other, used := range row.Sections {
		if other != phase && used == id || other == phase && used != id {
			return false
		}
	}
	if row.Sections == nil {
		row.Sections = make(map[tracking.Phase]ResourceID)
	}
	row.Sections[phase] = id
	return true
}
