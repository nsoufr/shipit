package tracking

import (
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
	return v, head, nil
}
