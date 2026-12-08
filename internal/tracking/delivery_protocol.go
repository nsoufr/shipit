package tracking

import (
	json "encoding/json/v2"
	"slices"
	"time"
)

const MaxDeliveryOutput = 16 << 10

type DeliveryState string

const (
	DeliveryPending  DeliveryState = "pending"
	DeliveryDeployed DeliveryState = "deployed"
	DeliveryFailed   DeliveryState = "failed"
	DeliveryUnknown  DeliveryState = "unknown"
)

type DeliveryTarget struct {
	Service     string        `json:"service"`
	Environment string        `json:"environment"`
	State       DeliveryState `json:"state"`
	Revision    string        `json:"deployed_revision,omitempty"`
	Evidence    []string      `json:"evidence"`
}

type DeliveryResult struct {
	State          DeliveryState           `json:"state"`
	DeploymentID   string                  `json:"deployment_id,omitempty"`
	Revision       string                  `json:"deployed_revision,omitempty"`
	ActualAt       time.Time               `json:"deployed_at,omitzero"`
	Evidence       []string                `json:"evidence,omitempty"`
	Targets        []DeliveryTarget        `json:"targets,omitempty"`
	GapResolutions []DeliveryGapResolution `json:"gap_resolutions,omitempty"`
}

func DecodeDeliveryResult(raw []byte) (DeliveryResult, error) {
	var result DeliveryResult
	if len(raw) > MaxDeliveryOutput || json.Unmarshal(raw, &result, json.RejectUnknownMembers(true)) != nil || !result.valid() {
		return DeliveryResult{}, ErrInvalid
	}
	result.ActualAt = result.ActualAt.UTC()
	return result, nil
}

func (r DeliveryResult) valid() bool {
	switch r.State {
	case DeliveryPending, DeliveryDeployed, DeliveryFailed, DeliveryUnknown:
	default:
		return false
	}
	if r.Revision != "" && !validBuildOID(r.Revision) || r.DeploymentID != "" && !ValidProbeText(r.DeploymentID) ||
		!r.ActualAt.IsZero() && !validInboxTime(r.ActualAt.UTC()) ||
		!validDeliveryEvidence(r.Evidence) || len(r.Targets) > 144 || !validDeliveryGapResolutions(r.GapResolutions) {
		return false
	}
	if r.State == DeliveryDeployed && (r.DeploymentID == "" || r.Revision == "" || len(r.Evidence) == 0) {
		return false
	}
	for _, target := range r.Targets {
		if !ValidProbeText(target.Service) || !ValidProbeText(target.Environment) || !validDeliveryEvidence(target.Evidence) ||
			len(target.Evidence) == 0 || target.Revision != "" && !validBuildOID(target.Revision) {
			return false
		}
		switch target.State {
		case DeliveryPending, DeliveryDeployed, DeliveryFailed, DeliveryUnknown, "not_applicable":
		default:
			return false
		}
	}
	return true
}

func validDeliveryEvidence(values []string) bool {
	if len(values) > 12 {
		return false
	}
	for _, value := range values {
		if !ValidProbeText(value) {
			return false
		}
	}
	return true
}

func (r DeliveryResult) confirmsScope(services, environments []string) bool {
	if len(services) == 0 || len(environments) == 0 {
		return false
	}
	if len(services) == 1 && len(environments) == 1 && len(r.Targets) == 0 {
		return true
	}
	type coordinate struct{ service, environment string }
	covered := make(map[coordinate]bool)
	deployedServices := make(map[string]bool)
	deployedEnvironments := make(map[string]bool)
	for _, target := range r.Targets {
		pair := coordinate{target.Service, target.Environment}
		if covered[pair] || !slices.Contains(services, target.Service) || !slices.Contains(environments, target.Environment) {
			return false
		}
		switch {
		case target.State == DeliveryDeployed && target.Revision == r.Revision:
			deployedServices[target.Service], deployedEnvironments[target.Environment] = true, true
		case target.State == "not_applicable" && target.Revision == "":
		default:
			return false
		}
		covered[pair] = true
	}
	return len(covered) == len(services)*len(environments) &&
		len(deployedServices) == len(services) && len(deployedEnvironments) == len(environments)
}
