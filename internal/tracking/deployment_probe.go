package tracking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	probeRuns              = "deployment.probe.runs."
	probeHeads             = "deployment.probe.heads"
	probeActiveCount       = "deployment.probe.capacity"
	probeCountKey          = "global"
	probeVersions          = "deployment.probe.versions."
	MaxProbeCandidateBytes = 8 << 10
	ProbeProtocol          = "deployment-probe/v1 (runtime behavior unverified)"
)

type ProbeState string

const (
	ProbePrepared    ProbeState = "prepared"
	ProbeLaunching   ProbeState = "launching"
	ProbeReady       ProbeState = "reviewable"
	ProbeFailed      ProbeState = "failed"
	ProbeInterrupted ProbeState = "interrupted"
	ProbeCanceled    ProbeState = "canceled"
	ProbeUncertain   ProbeState = "uncertain"
)

type ProbeSource struct {
	Path string `json:"path"`
	Blob string `json:"blob"`
}

type ProbeCandidate struct {
	Script          string                `json:"script"`
	Sources         []ProbeSource         `json:"sources"`
	Services        []string              `json:"services"`
	Environments    []string              `json:"environments"`
	Observations    []string              `json:"observations"`
	Gaps            []string              `json:"gaps"`
	GapRequirements []ProbeGapRequirement `json:"gap_requirements,omitempty"`
	Syntax          string                `json:"syntax"`
	Protocol        string                `json:"protocol"`
}

type ProbeRun struct {
	ProjectID  project.ID      `json:"project_id"`
	ID         RunID           `json:"id"`
	Route      config.Route    `json:"route"`
	Commit     string          `json:"commit"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
	State      ProbeState      `json:"state"`
	Reason     string          `json:"reason,omitempty"`
	Candidate  *ProbeCandidate `json:"candidate,omitempty"`
	Digest     string          `json:"digest,omitempty"`
	NativeStop string          `json:"native_stop_proof,omitempty"`
}

type ProbeVersion struct {
	Version    uint64    `json:"version"`
	RunID      RunID     `json:"run_id"`
	Digest     string    `json:"digest"`
	AcceptedAt time.Time `json:"accepted_at"`
}

type ProbeView struct {
	ProbeRun
	Token    string        `json:"acceptance_token,omitempty"`
	Current  *ProbeVersion `json:"current_accepted,omitempty"`
	Accepted *ProbeVersion `json:"accepted,omitempty"`
}

type probeHead struct {
	Latest  RunID  `json:"latest"`
	Active  bool   `json:"active"`
	Version uint64 `json:"version"`
}

func (run ProbeRun) active() bool {
	return run.State == ProbePrepared || run.State == ProbeLaunching || run.State == ProbeUncertain
}

func (run ProbeRun) Valid() bool {
	if !run.ProjectID.Valid() || !run.ID.Valid() || !ValidResourceCommit(run.Commit) || !validInboxTime(run.CreatedAt) ||
		!validInboxTime(run.UpdatedAt) || run.UpdatedAt.Before(run.CreatedAt) ||
		!(config.Project{Backend: config.Local, Concurrency: 1, Roles: map[string]config.Route{"deployment-probe": run.Route}}).ValidLocal() {
		return false
	}
	if run.Candidate != nil && (!run.Candidate.Valid() || run.Digest != run.candidateDigest()) || run.Candidate == nil && run.Digest != "" {
		return false
	}
	if run.Reason != "" && !ValidProbeText(run.Reason) {
		return false
	}
	switch run.State {
	case ProbePrepared, ProbeLaunching:
		return run.Reason == "" && run.Candidate == nil && run.NativeStop == ""
	case ProbeReady:
		return run.Reason == "" && run.Candidate != nil && run.Candidate.Syntax == "passed" && run.NativeStop == "child-reaped-group-absent"
	case ProbeFailed:
		return run.Reason != ""
	case ProbeInterrupted, ProbeCanceled, ProbeUncertain:
		return run.Reason != "" && run.Candidate == nil
	}
	return false
}

func (c ProbeCandidate) Valid() bool {
	raw, err := json.Marshal(c)
	if err != nil || len(raw) > MaxProbeCandidateBytes || !strings.HasPrefix(c.Script, "#!/bin/sh\n") ||
		!utf8.ValidString(c.Script) || strings.IndexFunc(c.Script, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t' || unicode.In(r, unicode.Cf)
	}) >= 0 || c.Protocol != ProbeProtocol ||
		(c.Syntax != "passed" && c.Syntax != "failed" && c.Syntax != "unavailable") ||
		len(c.Sources) == 0 || len(c.Sources) > 12 || len(c.Observations) == 0 || len(c.Gaps) == 0 || !validProbeGapRequirements(c.GapRequirements) {
		return false
	}
	for _, source := range c.Sources {
		if !ValidResourceCommit(source.Blob) || !ValidProbeText(source.Path) {
			return false
		}
	}
	for _, entries := range [][]string{c.Services, c.Environments, c.Observations, c.Gaps} {
		if entries == nil || len(entries) > 12 {
			return false
		}
		for _, entry := range entries {
			if !ValidProbeText(entry) {
				return false
			}
		}
	}
	return true
}

func ValidProbeText(value string) bool {
	return len(value) <= 512 && strings.TrimSpace(value) != "" && utf8.ValidString(value) &&
		strings.IndexFunc(value, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf) }) < 0
}

func (run ProbeRun) candidateDigest() string {
	raw, _ := json.Marshal(run.Candidate)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func probeToken(run ProbeRun, version uint64) string {
	// Identical candidate evidence can come from independent native runs.
	// Bind the decision to the run and its pinned provenance as well as the bytes.
	raw, _ := json.Marshal([]string{
		string(run.ProjectID), string(run.ID), run.Commit,
		string(run.Route.Harness), run.Route.Model, run.Digest,
	})
	sum := sha256.Sum256(raw)
	return strconv.FormatUint(version, 10) + ":" + hex.EncodeToString(sum[:])
}

func readProbeRun(db recordGetter, owner project.ID, id RunID) (ProbeRun, []byte, error) {
	return read(db, probeRuns+string(owner), string(id), func(_, _ string, data []byte) (ProbeRun, error) {
		var row ProbeRun
		if json.Unmarshal(data, &row, json.RejectUnknownMembers(true)) != nil || row.ProjectID != owner || row.ID != id || !row.Valid() {
			return ProbeRun{}, store.ErrCorrupt
		}
		return row, nil
	})
}

func readProbeHead(db recordGetter, owner project.ID) (probeHead, error) {
	var head probeHead
	raw, err := db.Get(probeHeads, string(owner))
	if err != nil || raw == nil {
		return head, err
	}
	if json.Unmarshal(raw, &head, json.RejectUnknownMembers(true)) != nil || !head.Latest.Valid() {
		return probeHead{}, store.ErrCorrupt
	}
	return head, nil
}

// The single global key fences both kinds of admission without altering task
// claim parity. The exact project head ensures at most one project probe.
func readProbeCount(db recordGetter) (uint64, error) {
	raw, err := db.Get(probeActiveCount, probeCountKey)
	if err != nil || raw == nil {
		return 0, err
	}
	count, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil || strconv.FormatUint(count, 10) != string(raw) {
		return 0, store.ErrCorrupt
	}
	return count, nil
}

func probeCountChange(count uint64) store.Change {
	return store.Change{Namespace: probeActiveCount, Key: probeCountKey, Value: []byte(strconv.FormatUint(count, 10))}
}

func (r *Reservations) BeginProbe(owner project.ID, route config.Route, commit string) (ProbeRun, bool, error) {
	limits, err := r.limits(owner)
	if err != nil {
		return ProbeRun{}, false, err
	}
	id := RunID("run_" + newID())
	var run ProbeRun
	err = r.local.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if _, _, err := readProject(view, owner); err != nil {
			return nil, nil, err
		}
		head, err := readProbeHead(view, owner)
		if err != nil {
			return nil, nil, err
		}
		if head.Active {
			run, _, err = readProbeRun(view, owner, head.Latest)
			if err == nil && !run.active() {
				err = store.ErrCorrupt
			}
			return nil, nil, err
		}
		count, slots, _, err := probeCapacity(view, owner)
		if err != nil {
			return nil, nil, err
		}
		if slots != 0 {
			return nil, nil, ErrReservationCapacity
		}
		tasks, _, err := readReservationHead(view)
		if err != nil {
			return nil, nil, err
		}
		usage, err := readReservationUsage(view, tasks, owner, "", time.Time{})
		if err != nil {
			return nil, nil, err
		}
		if usage.project >= limits.project || count == ^uint64(0) ||
			limits.global > 0 && (count >= limits.global || tasks.Active >= limits.global-count) {
			return nil, nil, ErrReservationCapacity
		}
		at, err := r.local.executionMutationTime()
		if err != nil {
			return nil, nil, err
		}
		run = ProbeRun{ProjectID: owner, ID: id, Route: route, Commit: commit, State: ProbePrepared, CreatedAt: at, UpdatedAt: at}
		head.Latest, head.Active = run.ID, true
		return probeBatch(run, head, probeCountChange(count+1))
	})
	return run, err == nil && run.ID == id, err
}

func probeBatch(run ProbeRun, head probeHead, extra ...store.Change) ([]store.Change, []store.NewEvent, error) {
	body, err := json.Marshal(run)
	if err != nil || !run.Valid() {
		return nil, nil, ErrInvalid
	}
	headBody, _ := json.Marshal(head)
	changes := append(extra, store.Change{Namespace: probeRuns + string(run.ProjectID), Key: string(run.ID), Value: body},
		store.Change{Namespace: probeHeads, Key: string(run.ProjectID), Value: headBody})
	event, _ := json.Marshal(struct {
		ProjectID project.ID `json:"project_id"`
		RunID     RunID      `json:"run_id"`
		State     ProbeState `json:"state"`
		At        time.Time  `json:"at"`
	}{run.ProjectID, run.ID, run.State, run.UpdatedAt})
	events := []store.NewEvent{{Namespace: "deployment.probe", Data: event}}
	if run.State != ProbePrepared && run.State != ProbeLaunching {
		entry := probeInbox(run)
		change, notice, err := inboxWrite(entry, "inbox.created")
		changes, events = append(changes, change), append(events, notice)
		return changes, events, err
	}
	return changes, events, nil
}

func probeInbox(run ProbeRun) InboxEntry {
	kind, message, action := InboxIntegrationFailure, run.Reason,
		"Inspect the failed deployment-probe run with shipit project probe show."
	switch run.State {
	case ProbeReady:
		kind, message, action = InboxDecision, "Deployment-probe candidate is ready for review.",
			"Review the exact candidate and validation with shipit project probe show before making an explicit decision."
	case ProbeCanceled, ProbeInterrupted, ProbeUncertain:
		kind, action = InboxInterruptedRun, "Inspect the precise run and ownership with shipit project probe show."
	}
	digest := sha256.Sum256([]byte("deployment.probe/inbox:" + run.ID))
	return InboxEntry{ID: InboxID(hex.EncodeToString(digest[:16])), ProjectID: run.ProjectID,
		InboxDraft: InboxDraft{Kind: kind, Message: message, ActionHint: action,
			Provenance: Provenance{Source: SourceUnknown, Author: "Shipit", Reference: string(run.ID)}},
		Revision: 1, CreatedAt: run.UpdatedAt, UpdatedAt: run.UpdatedAt}
}

func (l *Local) UpdateProbe(owner project.ID, id RunID, from, next ProbeState, reason string, candidate *ProbeCandidate, stopProof string) (ProbeRun, error) {
	if !owner.Valid() || !id.Valid() {
		return ProbeRun{}, ErrInvalid
	}
	var run ProbeRun
	err := l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		head, err := readProbeHead(view, owner)
		if err != nil {
			return nil, nil, err
		}
		run, _, err = readProbeRun(view, owner, id)
		if err != nil {
			return nil, nil, err
		}
		if !validProbeTransition(from, next) || !head.Active || head.Latest != id || run.State != from ||
			from == ProbeLaunching && next != ProbeUncertain && stopProof != "start-failed" && stopProof != "child-reaped-group-absent" {
			return nil, nil, ErrConflict
		}
		at, err := l.executionMutationTime(run.UpdatedAt)
		if err != nil {
			return nil, nil, err
		}
		run.State, run.UpdatedAt, run.Reason, run.Candidate, run.NativeStop = next, at, reason, candidate, stopProof
		if candidate != nil {
			run.Digest = run.candidateDigest()
		}
		if run.active() {
			return probeBatch(run, head)
		}
		count, err := readProbeCount(view)
		if err != nil || count == 0 {
			return nil, nil, store.ErrCorrupt
		}
		head.Active = false
		return probeBatch(run, head, probeCountChange(count-1))
	})
	return run, err
}

func validProbeTransition(from, next ProbeState) bool {
	switch from {
	case ProbePrepared:
		return next == ProbeLaunching || next == ProbeCanceled || next == ProbeFailed || next == ProbeInterrupted
	case ProbeLaunching:
		return next == ProbeReady || next == ProbeFailed || next == ProbeCanceled || next == ProbeInterrupted || next == ProbeUncertain
	}
	return false
}

func (l *Local) RecoverProbes(ctx context.Context, cleanup func(ProbeRun)) error {
	for after := ""; ctx.Err() == nil; {
		rows, err := l.db.Scan(probeHeads, after, MaxPageSize)
		if err != nil {
			return err
		}
		for _, row := range rows {
			owner := project.ID(row.Key)
			view, err := l.ShowProbe(owner, "")
			if err != nil {
				return err
			}
			switch view.State {
			case ProbePrepared:
				_, err = l.UpdateProbe(owner, view.ID, ProbePrepared, ProbeInterrupted, "Daemon restarted before a launch was authorized. Request another investigation explicitly.", nil, "")
			case ProbeLaunching:
				_, err = l.UpdateProbe(owner, view.ID, ProbeLaunching, ProbeUncertain, "Daemon restarted without positive native process-stop proof. Capacity and ownership are held.", nil, "")
			}
			if err != nil {
				return err
			}
			if err := l.recoverProbeCheckouts(ctx, owner, cleanup); err != nil {
				return err
			}
		}
		if len(rows) < MaxPageSize {
			return nil
		}
		after = rows[len(rows)-1].Key
	}
	return ctx.Err()
}

func (l *Local) recoverProbeCheckouts(ctx context.Context, owner project.ID, cleanup func(ProbeRun)) error {
	for after := ""; ctx.Err() == nil; {
		rows, err := l.db.Scan(probeRuns+string(owner), after, MaxPageSize)
		if err != nil {
			return err
		}
		for _, row := range rows {
			run, _, err := readProbeRun(l.db, owner, RunID(row.Key))
			if err != nil {
				return err
			}
			if !run.active() {
				cleanup(run)
			}
		}
		if len(rows) < MaxPageSize {
			return nil
		}
		after = rows[len(rows)-1].Key
	}
	return ctx.Err()
}

func readProbeVersion(db recordGetter, owner project.ID, key string) (*ProbeVersion, error) {
	version, _, err := readProbeVersionRun(db, owner, key)
	return version, err
}

func readProbeVersionRun(db recordGetter, owner project.ID, key string) (*ProbeVersion, ProbeRun, error) {
	raw, err := db.Get(probeVersions+string(owner), key)
	if raw == nil || err != nil {
		return nil, ProbeRun{}, err
	}
	var version ProbeVersion
	if json.Unmarshal(raw, &version, json.RejectUnknownMembers(true)) != nil || version.Version == 0 ||
		!version.RunID.Valid() || !validInboxTime(version.AcceptedAt) ||
		key != string(version.RunID) && key != strconv.FormatUint(version.Version, 10) {
		return nil, ProbeRun{}, store.ErrCorrupt
	}
	run, _, err := readProbeRun(db, owner, version.RunID)
	if err != nil || run.Digest != version.Digest || run.State != ProbeReady || version.AcceptedAt.Before(run.UpdatedAt) {
		return nil, ProbeRun{}, store.ErrCorrupt
	}
	return &version, run, nil
}

func (l *Local) ShowProbe(owner project.ID, id RunID) (ProbeView, error) {
	if !owner.Valid() || id != "" && !id.Valid() {
		return ProbeView{}, ErrInvalid
	}
	var result ProbeView
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		result, _, err = readProbeView(view, owner, id)
		return err
	})
	return result, err
}

func readProbeView(db recordGetter, owner project.ID, id RunID) (ProbeView, probeHead, error) {
	if _, _, err := readProject(db, owner); err != nil {
		return ProbeView{}, probeHead{}, err
	}
	head, err := readProbeHead(db, owner)
	if err != nil {
		return ProbeView{}, head, err
	}
	if id == "" {
		id = head.Latest
	}
	if id == "" {
		return ProbeView{}, head, ErrNotFound
	}
	run, _, err := readProbeRun(db, owner, id)
	if err != nil {
		return ProbeView{}, head, err
	}
	if id == head.Latest && run.active() != head.Active || id != head.Latest && run.active() {
		return ProbeView{}, head, store.ErrCorrupt
	}
	v := ProbeView{ProbeRun: run}
	if head.Version != 0 {
		v.Current, err = readProbeVersion(db, owner, strconv.FormatUint(head.Version, 10))
		if err != nil || v.Current == nil {
			return ProbeView{}, head, store.ErrCorrupt
		}
	}
	v.Accepted, err = readProbeVersion(db, owner, string(id))
	if err != nil || v.Accepted != nil && v.Accepted.Version > head.Version {
		return ProbeView{}, head, store.ErrCorrupt
	}
	if head.Latest == id && run.State == ProbeReady && v.Accepted == nil {
		v.Token = probeToken(run, head.Version)
	}
	return v, head, nil
}

func (l *Local) AcceptProbe(owner project.ID, id RunID, token string) (ProbeView, error) {
	if !owner.Valid() || !id.Valid() || token == "" {
		return ProbeView{}, ErrInvalid
	}
	var view ProbeView
	err := l.db.WriteFromView(func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		current, head, err := readProbeView(db, owner, id)
		if err != nil {
			return nil, nil, err
		}
		if current.Accepted != nil && head.Latest == id && token == probeToken(current.ProbeRun, current.Accepted.Version-1) {
			view = current
			return nil, nil, nil
		}
		if token != current.Token || head.Version == ^uint64(0) {
			return nil, nil, ErrConflict
		}
		at, err := l.executionMutationTime(current.UpdatedAt)
		if err != nil {
			return nil, nil, err
		}
		head.Version++
		version := ProbeVersion{head.Version, id, current.Digest, at}
		versionRaw, err := json.Marshal(version)
		if err != nil {
			return nil, nil, ErrInvalid
		}
		headRaw, _ := json.Marshal(head)
		versionKey, namespace := strconv.FormatUint(head.Version, 10), probeVersions+string(owner)
		if raw, err := db.Get(namespace, versionKey); err != nil || raw != nil {
			return nil, nil, store.ErrCorrupt
		}
		changes := []store.Change{
			{Namespace: probeHeads, Key: string(owner), Value: headRaw},
			{Namespace: namespace, Key: versionKey, Value: versionRaw},
			{Namespace: namespace, Key: string(id), Value: versionRaw},
		}
		event, _ := json.Marshal(struct {
			ProjectID project.ID `json:"project_id"`
			ProbeVersion
		}{owner, version})
		current.Current, current.Accepted, current.Token = &version, &version, ""
		view = current
		return changes, []store.NewEvent{{Namespace: "deployment.probe.accepted", Data: event}}, nil
	})
	return view, err
}
