package tracking

import (
	"strings"
	"testing"
)

func TestDeliveryRejectsMalformedGapEvidence(t *testing.T) {
	valid := DeliveryGapResolution{Index: 1, Service: "worker", Environment: "prod",
		Revision: strings.Repeat("e", 40), Evidence: []string{"verified worker rollout"}}
	for _, malformed := range [][]DeliveryGapResolution{
		{valid, valid}, {{Index: 0}}, {{Index: 13}}, {{Index: 1, Service: "worker", Environment: "prod", Revision: valid.Revision}},
		{{Index: 1, Service: "worker", Environment: "prod", Revision: valid.Revision, Evidence: []string{"\t"}}},
	} {
		result := DeliveryResult{State: DeliveryUnknown, GapResolutions: malformed}
		if result.valid() {
			t.Fatalf("malformed archived gap evidence was accepted: %+v", malformed)
		}
	}

	candidate := fixtureProbeCandidate("#!/bin/sh\nexit 0\n")
	caveat := ProbeGapRequirement{Index: 1, Gap: candidate.Gaps[0], Kind: ProbeGapRuntimeUntested}
	for _, malformed := range [][]ProbeGapRequirement{
		{caveat, caveat},
		{{Index: 0}}, {{Index: 13}}, {{Index: 1, Kind: ProbeGapRuntimeUntested}},
		{{Index: 1, Gap: caveat.Gap, Kind: "invented"}},
		{{Index: 1, Gap: caveat.Gap, Kind: ProbeGapRuntimeUntested, Service: "worker"}},
		{{Index: 1, Gap: caveat.Gap, Kind: ProbeGapRequiredTarget, Service: "worker"}},
	} {
		candidate.GapRequirements = malformed
		if candidate.Valid() {
			t.Fatalf("malformed gap requirement was accepted: %+v", malformed)
		}
	}
}

func TestArchivedDeliveryRechecksRecordedGapResolution(t *testing.T) {
	revision := strings.Repeat("c", 40)
	candidate := fixtureProbeCandidate("#!/bin/sh\nexit 0\n")
	required := ProbeGapRequirement{Index: 1, Gap: candidate.Gaps[0], Kind: ProbeGapRequiredTarget, Service: "worker", Environment: "prod"}
	candidate.GapRequirements = []ProbeGapRequirement{required}
	assertEqual(t, candidate.Valid(), true)
	result := DeliveryResult{Revision: revision, GapResolutions: []DeliveryGapResolution{
		{Index: 1, Service: "worker", Environment: "prod", Revision: revision, Evidence: []string{"recorded"}},
	}}
	assertEqual(t, result.confirmsGaps(*candidate), true)
	result.Targets = []DeliveryTarget{{Service: "worker", Environment: "prod", State: DeliveryPending}}
	assertEqual(t, result.confirmsGaps(*candidate), false)
	result.Targets = nil
	result.GapResolutions[0].Revision = strings.Repeat("d", 40)
	assertEqual(t, result.confirmsGaps(*candidate), false)
	candidate.GapRequirements = nil
	assertEqual(t, result.confirmsGaps(*candidate), false)
	assertEqual(t, result.confirmsScope(nil, nil), false)
}
