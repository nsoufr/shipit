package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

const (
	deliveryRuns   = "deployment.attempts"
	deliveryLatest = "deployment.latest"
)

type DeliveryAttempt struct {
	ID         RunID           `json:"id"`
	Subject    DeliverySubject `json:"subject"`
	Version    ProbeVersion    `json:"accepted_probe"`
	ScriptSHA  string          `json:"script_sha256"`
	Control    uint64          `json:"execution_revision"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt time.Time       `json:"finished_at,omitzero"`
	Lifecycle  string          `json:"lifecycle"`
	StopProof  string          `json:"stop_proof,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Result     *DeliveryResult `json:"result,omitempty"`
}

func deliveryScriptSHA(script string) string {
	digest := sha256.Sum256([]byte(script))
	return hex.EncodeToString(digest[:])
}

func readDeliveryAttempt(view recordGetter, id RunID) (DeliveryAttempt, error) {
	run, _, err := read(view, deliveryRuns, string(id), func(_, key string, raw []byte) (DeliveryAttempt, error) {
		var run DeliveryAttempt
		if json.Unmarshal(raw, &run, json.RejectUnknownMembers(true)) != nil || string(run.ID) != key || !run.ID.Valid() ||
			!run.Subject.valid() || run.Version.Version == 0 || !run.Version.RunID.Valid() || run.Control == 0 ||
			len(run.ScriptSHA) != 64 || !validInboxTime(run.StartedAt) ||
			run.Result != nil && !run.Result.valid() {
			return DeliveryAttempt{}, store.ErrCorrupt
		}
		return run, nil
	})
	return run, err
}

func readLatestDelivery(view recordGetter, key string) (DeliveryAttempt, error) {
	raw, err := view.Get(deliveryLatest, key)
	if err != nil || raw == nil {
		return DeliveryAttempt{}, err
	}
	run, err := readDeliveryAttempt(view, RunID(raw))
	if errors.Is(err, ErrNotFound) {
		return DeliveryAttempt{}, store.ErrCorrupt
	}
	if err == nil && buildIndexKey(run.Subject.Owner, run.Subject.Task) != key {
		return DeliveryAttempt{}, store.ErrCorrupt
	}
	return run, err
}
