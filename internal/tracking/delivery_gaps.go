package tracking

import "slices"

const (
	maxProbeGaps            = 12
	ProbeGapRuntimeUntested = "runtime_untested"
	ProbeGapRequiredTarget  = "required_target"
)

// ProbeGapRequirement classifies one exact gap in the reviewed candidate.
type ProbeGapRequirement struct {
	Index       int    `json:"index"`
	Gap         string `json:"gap"`
	Kind        string `json:"kind"`
	Service     string `json:"service,omitempty"`
	Environment string `json:"environment,omitempty"`
}

// DeliveryGapResolution supplies the runtime evidence for a required target.
type DeliveryGapResolution struct {
	Index       int      `json:"index"`
	Service     string   `json:"service"`
	Environment string   `json:"environment"`
	Revision    string   `json:"deployed_revision"`
	Evidence    []string `json:"evidence"`
}

func validProbeGapRequirements(requirements []ProbeGapRequirement) bool {
	seen := make(map[int]bool)
	for _, requirement := range requirements {
		i := requirement.Index
		if i < 1 || i > maxProbeGaps || seen[i] || !ValidProbeText(requirement.Gap) {
			return false
		}
		seen[i] = true
		switch requirement.Kind {
		case ProbeGapRuntimeUntested:
			if requirement.Service != "" || requirement.Environment != "" {
				return false
			}
		case ProbeGapRequiredTarget:
			if !ValidProbeText(requirement.Service) || !ValidProbeText(requirement.Environment) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// GapRequirement returns the classification only when it matches the current
// text at that position. Absent or stale classifications leave the gap unresolved.
func (c ProbeCandidate) GapRequirement(index int, gap string) ProbeGapRequirement {
	i := slices.IndexFunc(c.GapRequirements, func(r ProbeGapRequirement) bool {
		return r.Index == index && r.Gap == gap
	})
	if i == -1 {
		return ProbeGapRequirement{}
	}
	return c.GapRequirements[i]
}

func validDeliveryGapResolutions(resolutions []DeliveryGapResolution) bool {
	seen := make(map[int]bool)
	for _, resolution := range resolutions {
		i := resolution.Index
		if i < 1 || i > maxProbeGaps || seen[i] || !ValidProbeText(resolution.Service) ||
			!ValidProbeText(resolution.Environment) || !validBuildOID(resolution.Revision) ||
			len(resolution.Evidence) == 0 || !validDeliveryEvidence(resolution.Evidence) {
			return false
		}
		seen[i] = true
	}
	return true
}

func (r DeliveryResult) confirmsGaps(candidate ProbeCandidate) bool {
	resolved := 0
	for i, gap := range candidate.Gaps {
		requirement := candidate.GapRequirement(i+1, gap)
		switch requirement.Kind {
		case ProbeGapRuntimeUntested:
			continue
		case ProbeGapRequiredTarget:
			if !slices.ContainsFunc(r.GapResolutions, func(result DeliveryGapResolution) bool {
				return result.Index == requirement.Index && result.Service == requirement.Service &&
					result.Environment == requirement.Environment && result.Revision == r.Revision
			}) {
				return false
			}
			if slices.ContainsFunc(r.Targets, func(target DeliveryTarget) bool {
				return target.Service == requirement.Service && target.Environment == requirement.Environment &&
					target.State != DeliveryDeployed
			}) {
				return false
			}
			resolved++
		default:
			return false
		}
	}
	return resolved == len(r.GapResolutions)
}
