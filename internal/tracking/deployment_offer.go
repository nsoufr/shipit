package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"

	"github.com/contribyard/shipit/internal/project"
)

var deploymentProbeOffer = InboxDraft{
	Kind:    InboxNotification,
	Message: "Investigate how this project deploys and review a deployment probe when probe setup is available.",
	Provenance: Provenance{
		Source: SourceUnknown, Author: "Shipit", Reference: "shipit.init/deployment-probe",
	},
	ActionHint: "Review the project's delivery evidence before accepting a deployment probe.",
}

func DeploymentProbeOfferID(owner project.ID) InboxID {
	digest := sha256.Sum256([]byte("shipit.init/deployment-probe:" + owner))
	return InboxID(hex.EncodeToString(digest[:16]))
}

// EnsureDeploymentProbeOffer records one notification per project. A repeat
// preserves the existing read and resolution receipts.
func (l *Local) EnsureDeploymentProbeOffer(owner project.ID) (InboxEntry, error) {
	id := DeploymentProbeOfferID(owner)
	entry, err := l.GetInboxEntry(owner, id)
	if errors.Is(err, ErrNotFound) {
		entry, err = l.createInboxEntry(owner, id, deploymentProbeOffer)
		if errors.Is(err, ErrConflict) {
			entry, err = l.GetInboxEntry(owner, id)
		}
	}
	if err != nil {
		return InboxEntry{}, err
	}
	draft := entry.InboxDraft
	if draft.Kind != deploymentProbeOffer.Kind || draft.Message != deploymentProbeOffer.Message ||
		draft.Provenance != deploymentProbeOffer.Provenance || draft.ActionHint != deploymentProbeOffer.ActionHint ||
		draft.TaskID != "" || len(draft.Artifacts) != 0 {
		return InboxEntry{}, ErrConflict
	}
	return entry, nil
}
