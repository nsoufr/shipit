package daemon

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"math/big"
	"slices"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	inboxCreate  = "inbox.create"
	inboxGet     = "inbox.get"
	inboxList    = "inbox.list"
	inboxRead    = "inbox.read"
	inboxResolve = "inbox.resolve"

	// A page of 100 maximal entries can require 8,009,975 bytes after
	// JSON escaping, including both receipts, all refs and the cursor.
	maxInboxListResponse = 8 << 20
	lastInboxID          = tracking.InboxID("ffffffffffffffffffffffffffffffff")
)

type inboxDraftParams struct {
	projectScope
	tracking.InboxDraft
}

type inboxScope struct {
	projectScope
	EntryID tracking.InboxID `json:"entry_id"`
}

type inboxPageParams struct {
	projectScope
	tracking.InboxFilter
	tracking.PageRequest
}

type inboxRevision struct {
	inboxScope
	Revision uint64 `json:"revision"`
}

type inboxReadParams struct {
	inboxRevision
	Actor string `json:"actor"`
}

type inboxResolveParams struct {
	inboxRevision
	tracking.InboxResolutionInput
}

func isInboxMethod(method string) bool {
	switch method {
	case inboxCreate, inboxGet, inboxList, inboxRead, inboxResolve:
		return true
	default:
		return false
	}
}

func inboxErrorAllowed(code errorCode, mutates bool) bool {
	switch code {
	case codeInvalidRequest, codeRequestTooLarge, codeResponseTooLarge, codeUnsupportedVersion, codeUnknownMethod,
		codeInvalidInput, codeNotFound, codeCorruptStore, codeInternal:
		return true
	case codeConflict:
		return mutates
	default:
		return false
	}
}

func dispatchInbox(ctx context.Context, local *tracking.Local, req request) (any, errorCode) {
	if !inboxObject(req.Params) {
		return nil, codeInvalidRequest
	}
	switch req.Method {
	case inboxCreate:
		return track(ctx, req.Params, func(p inboxDraftParams) (tracking.InboxEntry, error) {
			return local.CreateInboxEntry(p.ProjectID, p.InboxDraft)
		})
	case inboxGet:
		return track(ctx, req.Params, func(p inboxScope) (tracking.InboxEntry, error) {
			return local.GetInboxEntry(p.ProjectID, p.EntryID)
		})
	case inboxList:
		return track(ctx, req.Params, func(p inboxPageParams) (tracking.Page[tracking.InboxEntry], error) {
			return local.ListInboxEntries(p.ProjectID, p.InboxFilter, p.PageRequest)
		})
	case inboxRead:
		return track(ctx, req.Params, func(p inboxReadParams) (tracking.InboxEntry, error) {
			return local.AcknowledgeInboxEntry(p.ProjectID, p.EntryID, p.Revision, p.Actor)
		})
	default: // inboxResolve
		return track(ctx, req.Params, func(p inboxResolveParams) (tracking.InboxEntry, error) {
			return local.ResolveInboxEntry(p.ProjectID, p.EntryID, p.Revision, p.InboxResolutionInput)
		})
	}
}

// Inbox frames use omission for optional fields. Reject explicit nulls,
// including nested values that would otherwise decode as legitimate zero values.
func inboxObject(raw jsontext.Value) bool {
	if raw.Kind() != '{' {
		return false
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(raw))
	for decoder.PeekKind() != 0 {
		token, err := decoder.ReadToken()
		if err != nil || token.Kind() == 'n' {
			return false
		}
	}
	return true
}

func decodeInboxEntryResult(data []byte, entry *tracking.InboxEntry) error {
	if !inboxObject(data) {
		return ErrProtocol
	}
	result, err := tracking.DecodeInboxEntry(data)
	if err != nil {
		return ErrProtocol
	}
	*entry = result
	return nil
}

// CreateInboxEntry creates local inbox metadata, regardless of tracking vendor.
func (c Client) CreateInboxEntry(ctx context.Context, owner project.ID, draft tracking.InboxDraft) (tracking.InboxEntry, error) {
	draft.Provenance = draft.Provenance.Normalized()
	if !owner.Valid() || !draft.Valid() {
		return tracking.InboxEntry{}, tracking.ErrInvalid
	}
	draft.Artifacts = slices.Clone(draft.Artifacts)
	return callTracking(ctx, c, inboxCreate, inboxDraftParams{projectScope{owner}, draft}, func(entry tracking.InboxEntry) bool {
		got := entry.InboxDraft
		return entry.ProjectID == owner && entry.Revision == 1 &&
			got.Kind == draft.Kind && got.Message == draft.Message && got.TaskID == draft.TaskID &&
			got.ActionHint == draft.ActionHint && got.Provenance == draft.Provenance && slices.Equal(got.Artifacts, draft.Artifacts)
	}, true)
}

// GetInboxEntry fetches a scoped entry without acknowledging it.
func (c Client) GetInboxEntry(ctx context.Context, owner project.ID, id tracking.InboxID) (tracking.InboxEntry, error) {
	scope := inboxScope{projectScope{owner}, id}
	if !scope.valid() {
		return tracking.InboxEntry{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, inboxGet, scope, scope.matches, false)
}

// ListInboxEntries reads one bounded page. Filtered pages may return a cursor
// even when they contain fewer than the requested number of entries.
func (c Client) ListInboxEntries(ctx context.Context, owner project.ID, filter tracking.InboxFilter, request tracking.PageRequest) (tracking.Page[tracking.InboxEntry], error) {
	after, limit, err := tracking.InboxPageBounds(owner, filter, request)
	if err != nil {
		return tracking.Page[tracking.InboxEntry]{}, err
	}
	params := inboxPageParams{projectScope{owner}, filter, request}
	return callTracking(ctx, c, inboxList, params, func(page tracking.Page[tracking.InboxEntry]) bool {
		return params.validPage(page, after, limit)
	}, false)
}

func (p inboxPageParams) validPage(page tracking.Page[tracking.InboxEntry], after tracking.InboxID, limit int) bool {
	if len(page.Items) > limit {
		return false
	}
	previous := after
	for _, entry := range page.Items {
		if entry.ProjectID != p.ProjectID || entry.ID <= previous || !p.InboxFilter.Matches(entry) {
			return false
		}
		previous = entry.ID
	}
	if page.NextCursor == "" {
		return true
	}
	next, _, err := tracking.InboxPageBounds(p.ProjectID, p.InboxFilter, tracking.PageRequest{Cursor: page.NextCursor})
	if err != nil || next <= after || next < previous || next == lastInboxID {
		return false
	}
	// Without filtering, a continuation ends a full page at its last
	// match. With filtering, the cursor may account for skipped rows,
	// except when every row in the scan matched.
	if p.InboxFilter == (tracking.InboxFilter{}) {
		return len(page.Items) == limit && next == previous
	}
	if len(page.Items) < limit {
		// An underfilled continuation requires MaxPageSize examined rows.
		// An initial scan includes ID zero. A supplied cursor is exclusive.
		// InboxPageBounds already validated the nonempty IDs as hexadecimal.
		minimumNext := big.NewInt(tracking.MaxPageSize - 1)
		if after != "" {
			minimumNext.SetString(string(after), 16)
			minimumNext.Add(minimumNext, big.NewInt(tracking.MaxPageSize))
		}
		end, _ := new(big.Int).SetString(string(next), 16)
		return end.Cmp(minimumNext) >= 0
	}
	return len(page.Items) < tracking.MaxPageSize || next == previous
}

// AcknowledgeInboxEntry records the first reader at the expected revision.
func (c Client) AcknowledgeInboxEntry(ctx context.Context, owner project.ID, id tracking.InboxID, revision uint64, actor string) (tracking.InboxEntry, error) {
	params := inboxReadParams{inboxRevision{inboxScope{projectScope{owner}, id}, revision}, actor}
	if !params.valid() || !tracking.ValidInboxActor(actor) {
		return tracking.InboxEntry{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, inboxRead, params, func(entry tracking.InboxEntry) bool {
		if !params.matches(entry) || entry.Read == nil {
			return false
		}
		// A replay can return the first reader even if this actor differs.
		return entry.Revision == revision || (updatedRevision(revision, entry.Revision) &&
			entry.Read.Revision == entry.Revision && entry.Read.Actor == actor)
	}, true)
}

// ResolveInboxEntry records a disposition at the expected revision.
func (c Client) ResolveInboxEntry(ctx context.Context, owner project.ID, id tracking.InboxID, revision uint64, resolution tracking.InboxResolutionInput) (tracking.InboxEntry, error) {
	params := inboxResolveParams{inboxRevision{inboxScope{projectScope{owner}, id}, revision}, resolution}
	if !params.valid() || !resolution.Valid() {
		return tracking.InboxEntry{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, inboxResolve, params, func(entry tracking.InboxEntry) bool {
		if !params.matches(entry) || entry.Resolution == nil || entry.Resolution.InboxResolutionInput != resolution {
			return false
		}
		return entry.Revision == revision || (updatedRevision(revision, entry.Revision) &&
			entry.Resolution.Revision == entry.Revision)
	}, true)
}

func (p inboxScope) valid() bool {
	return p.ProjectID.Valid() && p.EntryID.Valid()
}

func (p inboxScope) matches(entry tracking.InboxEntry) bool {
	return entry.ProjectID == p.ProjectID && entry.ID == p.EntryID
}

func (p inboxRevision) valid() bool {
	return p.inboxScope.valid() && p.Revision != 0
}
