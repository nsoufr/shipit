package todoist

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	connectionRecords = "todoist.connection"
	projectOwners     = "todoist.project.owner"
	syncEvents        = "todoist"
	pollInterval      = 30 * time.Second
)

const (
	pending   = "pending"
	confirmed = "confirmed"
	failed    = "failed"
	uncertain = "uncertain"
)

type Setup struct {
	RemoteProject ResourceID                    `json:"remote_project"`
	Sections      map[tracking.Phase]ResourceID `json:"sections"`
	// Origin is an optional loopback-only synthetic provider override.
	Origin string `json:"origin,omitempty"`
}

type SyncStatus struct {
	Project       project.ID      `json:"project_id"`
	Source        string          `json:"selection_source"`
	Settings      *config.Project `json:"settings,omitempty"`
	Configured    string          `json:"configured_backend"`
	Selected      string          `json:"selected_backend"`
	Effective     string          `json:"effective_backend"`
	Generation    string          `json:"generation,omitempty"`
	Account       ResourceID      `json:"account,omitempty"`
	RemoteProject ResourceID      `json:"remote_project,omitempty"`
	Setup         string          `json:"setup"`
	Sync          string          `json:"sync"`
	Problem       string          `json:"problem,omitempty"`
	NextAt        time.Time       `json:"next_at,omitzero"`
	LastRead      time.Time       `json:"last_read,omitzero"`
}

type connection struct {
	Setup
	Project       project.ID
	Generation    string
	Account       ResourceID
	Ready         bool
	State         string
	Problem       string
	NextAt        time.Time
	LastRead      time.Time
	Token         string
	Pending       string
	Active        string
	Blocked       string
	Mapping       *recoveryRequest
	Invalid       bool
	Reading       bool
	ScanCursor    string
	CommentCursor string
	Retry         bool
}

type Backend struct {
	db     *store.Store
	local  *tracking.Local
	client func(context.Context, string) (*Client, error)
	proofs map[string]accountProof
	now    func() time.Time
}

func NewBackend(db *store.Store, local *tracking.Local, client func(context.Context, string) (*Client, error), now func() time.Time) *Backend {
	return &Backend{db: db, local: local, client: client, proofs: make(map[string]accountProof), now: now}
}

func (b *Backend) readConnection(owner project.ID) (connection, []byte, error) {
	return readRow[connection](b.db, connectionRecords, string(owner))
}

func (b *Backend) Status(owner project.ID, configured string) (SyncStatus, error) {
	if _, err := b.local.GetProject(owner); err != nil {
		return SyncStatus{}, err
	}
	row, _, err := b.readConnection(owner)
	result := row.status(owner, configured)
	active := row.Active
	if active == "" {
		active = row.Blocked
	}
	if err == nil && active != "" {
		var op operation
		op, _, err = readRow[operation](b.db, row.journalNamespace(), active)
		if op.State == uncertain {
			result.Sync = uncertain
		}
	}
	if err == nil {
		result.Effective = string(b.local.EffectiveTrackingBackend(owner, config.Backend(configured)))
	}
	return result, err
}

func (row connection) status(owner project.ID, configured string) SyncStatus {
	result := SyncStatus{Project: owner, Source: "configuration", Configured: configured, Selected: configured, Effective: "local", Setup: "unbound", Sync: "idle"}
	if row.Generation == "" {
		if configured == "todoist" {
			result.Effective, result.Setup, result.Sync = "", pending, pending
		}
		return result
	}
	result.Selected, result.Source = "todoist", "project-binding"
	if configured == "todoist" {
		result.Effective = ""
	}
	result.Generation, result.Account, result.RemoteProject = row.Generation, row.Account, row.RemoteProject
	result.Setup, result.Sync, result.Problem = row.State, row.State, row.Problem
	result.NextAt, result.LastRead = row.NextAt, row.LastRead
	if row.Ready {
		result.Effective, result.Setup = "todoist", confirmed
	}
	return result
}

func (setup Setup) valid() bool {
	if !setup.RemoteProject.valid() || len(setup.Sections) != len(phaseNames) || !fixtureOrigin(setup.Origin) {
		return false
	}
	seen := make(map[ResourceID]bool)
	for phase, section := range setup.Sections {
		if PhaseSectionName(phase) == "" || !section.valid() || seen[section] {
			return false
		}
		seen[section] = true
	}
	return true
}

func fixtureOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback() && u.User == nil &&
		u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.Path == ""
}

func (b *Backend) Bind(owner project.ID, setup Setup) error {
	if !setup.valid() {
		return tracking.ErrInvalid
	}
	if _, err := b.local.GetProject(owner); err != nil {
		return err
	}
	prior, raw, err := b.readConnection(owner)
	if err != nil {
		return err
	}
	if prior.Generation != "" {
		return tracking.ErrConflict
	}
	next := connection{Setup: setup, Project: owner, Generation: newUUID(), State: pending}
	return b.saveConnection(raw, next, "setup-requested")
}

func (b *Backend) Request(owner project.ID, retry bool) error {
	row, raw, err := b.readConnection(owner)
	if err != nil {
		return err
	}
	if row.Generation == "" {
		return tracking.ErrNotFound
	}
	if row.Problem != "rate-limit" || !row.NextAt.After(b.now()) {
		row.NextAt = time.Time{}
	}
	if retry && row.Blocked != "" {
		op, _, err := readRow[operation](b.db, row.journalNamespace(), row.Blocked)
		if err != nil {
			return err
		}
		if row.sameOrigin(op) && op.State == failed {
			row.Active, row.Blocked = op.ID, ""
		}
	}
	row.Retry = row.Retry || retry
	row.Reading = true
	if row.State == confirmed {
		row.State = pending
	}
	return b.saveConnection(raw, row, "sync-requested")
}

func (b *Backend) Unbind(owner project.ID, generation string) error {
	row, raw, err := b.readConnection(owner)
	if err != nil {
		return err
	}
	if generation == "" || row.Generation != generation {
		return tracking.ErrConflict
	}
	return b.commit(row, "unbound", tracking.TodoistReplicaChange{
		Conditions: []store.Condition{connectionCheck(owner, raw)},
		Changes: []store.Change{{Namespace: connectionRecords, Key: string(owner), Delete: true},
			{Namespace: tracking.TodoistReadyNamespace, Key: string(owner), Delete: true}},
	})
}

func (b *Backend) saveConnection(raw []byte, row connection, kind string) error {
	write := tracking.TodoistReplicaChange{Conditions: []store.Condition{connectionCheck(row.Project, raw)}}
	write.Put(connectionRecords, string(row.Project), row)
	return b.commit(row, kind, write)
}

func connectionCheck(owner project.ID, raw []byte) store.Condition {
	return store.Condition{Namespace: connectionRecords, Key: string(owner), Expected: raw}
}

func readRow[T any](db interface {
	Get(string, string) ([]byte, error)
}, namespace, key string) (T, []byte, error) {
	var result T
	raw, err := db.Get(namespace, key)
	if err == nil && raw != nil && json.Unmarshal(raw, &result, json.RejectUnknownMembers(true)) != nil {
		err = store.ErrCorrupt
	}
	return result, raw, err
}

func (b *Backend) setup(ctx context.Context, c *Client, row connection, raw []byte, account ResourceID) error {
	if err := validateProject(ctx, c, row); err != nil {
		return err
	}

	key := providerKey(row.Origin, row.RemoteProject)
	owner, previous, err := readRow[projectOwner](b.db, projectOwners, key)
	if err != nil {
		return err
	}
	if previous != nil && (owner.Local != row.Project || owner.Account != account) {
		return GapBinding
	}
	row.Account, row.Ready, row.Problem = account, true, ""
	row.State = pending
	write := tracking.TodoistReplicaChange{
		Conditions: []store.Condition{connectionCheck(row.Project, raw), {Namespace: projectOwners, Key: key, Expected: previous}},
		Changes:    []store.Change{{Namespace: tracking.TodoistReadyNamespace, Key: string(row.Project), Value: []byte(strings.ReplaceAll(row.Generation, "-", ""))}},
	}
	write.Put(connectionRecords, string(row.Project), row)
	write.Put(projectOwners, key, projectOwner{row.Project, account})
	return b.commit(row, "setup-verified", write)
}

func providerKey(origin string, id ResourceID) string {
	digest := sha256.Sum256([]byte(origin + "\x00" + string(id)))
	return hex.EncodeToString(digest[:])
}

func newUUID() string {
	var entropy [16]byte
	rand.Read(entropy[:])
	entropy[6] = entropy[6]&0x0f | 0x40
	entropy[8] = entropy[8]&0x3f | 0x80
	raw := hex.EncodeToString(entropy[:])
	return raw[:8] + "-" + raw[8:12] + "-" + raw[12:16] + "-" + raw[16:20] + "-" + raw[20:]
}

var ErrCredential = errors.New("Todoist credential unavailable")
var errAccount = errors.New("Todoist account differs from the verified binding")

func providerProblem(err error, now time.Time) (string, time.Time) {
	var status *HTTPError
	switch {
	case errors.Is(err, store.ErrCorrupt):
		return "local-integrity", now.Add(pollInterval)
	case errors.Is(err, store.ErrInvalid), errors.Is(err, tracking.ErrInvalid), errors.Is(err, ErrInvalid):
		return "invalid-sync-plan", now.Add(pollInterval)
	case errors.Is(err, ErrCredential):
		return "credential", now.Add(pollInterval)
	case errors.Is(err, errAccount):
		return "account-mismatch", now.Add(pollInterval)
	case errors.As(err, &status):
		switch status.Status {
		case http.StatusTooManyRequests:
			return "rate-limit", maxTime(now.Add(max(status.RetryAfter, pollInterval)), status.RetryAt)
		case http.StatusUnauthorized, http.StatusForbidden:
			return "authentication", now.Add(pollInterval)
		default:
			return "provider-http", now.Add(pollInterval)
		}
	case errors.Is(err, GapBinding):
		return "binding", now.Add(pollInterval)
	case errors.Is(err, ErrLimit):
		return "provider-limit", now.Add(pollInterval)
	case errors.Is(err, ErrProtocol):
		return "provider-response", now.Add(pollInterval)
	default:
		return "provider-unavailable", now.Add(pollInterval)
	}
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// Sweep advances a bounded page of configured projects. The daemon invokes it
// from one worker; socket requests only modify durable scheduling records.
func (b *Backend) Sweep(ctx context.Context, after string) (string, error) {
	const batchSize = 16
	records, err := b.db.Scan(connectionRecords, after, batchSize+1)
	if err != nil {
		return "", err
	}
	next := ""
	if len(records) > batchSize {
		records, next = records[:batchSize], records[batchSize-1].Key
	}
	for _, item := range records {
		if err := ctx.Err(); err != nil {
			return next, err
		}
		row, raw, err := b.readConnection(project.ID(item.Key))
		if err != nil {
			return next, err
		}
		if row.Generation == "" || row.NextAt.After(b.now()) {
			continue
		}
		if err := b.advance(ctx, row, raw); err != nil && !errors.Is(err, tracking.ErrConflict) {
			return next, err
		}
	}
	return next, nil
}

func (b *Backend) advance(ctx context.Context, row connection, raw []byte) error {
	var err error
	if row.Ready && row.Pending != "" && row.Active == "" && row.Mapping == nil && !row.Invalid {
		// This batch was already read under this binding's proven actor.
		err = b.applyPending(row, raw)
	} else {
		var c *Client
		var account ResourceID
		c, account, err = b.authorizedClient(ctx, row.Origin)
		if err == nil {
			switch {
			case !row.Ready:
				err = b.setup(ctx, c, row, raw, account)
			case account != row.Account:
				err = errAccount
			default:
				err = b.reconcile(ctx, c, row, raw)
			}
		}
	}
	b.forgetAuthentication(row.Origin, err)

	if err == nil || errors.Is(err, tracking.ErrConflict) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	row.State = failed
	row.Problem, row.NextAt = providerProblem(err, b.now().UTC())
	return b.saveConnection(raw, row, "sync-failed")
}

func (b *Backend) recheckBinding(ctx context.Context, client *Client, row connection, raw []byte) error {
	if err := validateProject(ctx, client, row); err != nil {
		return err
	}

	row.Invalid = false
	return b.saveConnection(raw, row, "binding-reverified")
}

type projectOwner struct {
	Local   project.ID
	Account ResourceID
}

func validateProject(ctx context.Context, c *Client, row connection) error {
	remote, err := c.currentProject(ctx, row.RemoteProject)
	if err != nil {
		return err
	}
	if remote.Archived || remote.Deleted {
		return GapBinding
	}
	sections, err := c.ListSections(ctx, row.RemoteProject)
	if err != nil {
		return err
	}
	_, err = BindSections(row.RemoteProject, row.Sections, sections)
	return err
}

const accountProofTTL = 2 * time.Minute

type accountProof struct {
	Client  *Client
	Account ResourceID
	At      time.Time
}

// Only the worker uses this cache. Reopen the protected credential before
// trusting a proof and use the same proved client throughout each cycle.
func (b *Backend) authorizedClient(ctx context.Context, origin string) (*Client, ResourceID, error) {
	c, err := b.client(ctx, origin)
	if err != nil {
		delete(b.proofs, origin)
		return nil, "", err
	}
	proof, ok := b.proofs[origin]
	now := b.now().UTC()
	if ok && proof.Client.origin == c.origin && proof.Client.authKey == c.authKey && proof.Client.lease == c.lease && !now.Before(proof.At) && now.Before(proof.At.Add(accountProofTTL)) {
		return proof.Client, proof.Account, nil
	}
	account, err := c.Account(ctx)
	if err != nil {
		delete(b.proofs, origin)
		return nil, "", err
	}
	b.proofs[origin] = accountProof{c, account, now}
	return c, account, nil
}

func (b *Backend) forgetAuthentication(origin string, err error) {
	var status *HTTPError
	if errors.As(err, &status) && (status.Status == http.StatusUnauthorized || status.Status == http.StatusForbidden) {
		delete(b.proofs, origin)
	}
}
