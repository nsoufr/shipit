// Package scm defines vendor-neutral source-control primitives.
package scm

import (
	"context"
	"time"
)

// Observer collects evidence for a pull request. Callers must check the error,
// coherence and relevant listing completeness before relying on the evidence.
type Observer interface {
	Observe(context.Context, PullRequest) (Observation, error)
}

// Repository names a repository on the configured provider. ID is the
// provider's stable identifier, when known.
type Repository struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
	ID    int64  `json:"id"`
}

type PullRequest struct {
	Repository Repository
	Number     int
}

type Revision struct {
	Repository *Repository
	Ref        string
	SHA        string
}

// Listing records evidence from a bounded provider endpoint. Complete means
// all accessible pages of that endpoint were observed. It does not establish
// historical exhaustiveness or coverage of provider branch rules.
type Listing[T any] struct {
	Items    []T
	Complete bool
}

type Actor struct {
	ID    int64
	Login string
}

type Check struct {
	ID         int64
	Name       string
	SHA        string
	State      string
	Conclusion *string
	AppID      *int64
	SuiteID    *int64
	StartedAt  *time.Time
	FinishedAt *time.Time
	URL        *string
}

type CommitStatus struct {
	ID          int64
	Context     string
	State       string
	Description *string
	TargetURL   *string
	CreatedAt   *time.Time
	Actor       *Actor
}

type Review struct {
	ID          int64
	CommitSHA   *string
	State       string
	Actor       *Actor
	Body        *string
	SubmittedAt *time.Time
	URL         *string
}

type Comment struct {
	ID                int64
	Actor             *Actor
	Body              *string
	CreatedAt         *time.Time
	UpdatedAt         *time.Time
	URL               *string
	CommitSHA         *string
	OriginalCommitSHA *string
	ReviewID          *int64
	ReplyToID         *int64
	Path              *string
	Line              *int
	OriginalLine      *int
}

type Merge struct {
	SHA   *string
	At    *time.Time
	Actor *Actor
}

// Observation binds Checks and Statuses to Head.SHA in
// CommitEvidenceRepository. Discussion belongs to PullRequest.
// Coherent means the opening and closing metadata reads matched on identity,
// revisions and lifecycle. Individual reads are independent.
type Observation struct {
	PullRequest              PullRequest
	CommitEvidenceRepository Repository
	ID                       int64
	Head                     Revision
	Base                     Revision
	Title                    *string
	Body                     *string
	URL                      *string
	Actor                    *Actor
	State                    *string
	Draft                    *bool
	Mergeable                *bool
	MergeState               *string
	Merged                   *bool
	UpdatedAt                *time.Time
	ClosedAt                 *time.Time
	TestMergeSHA             *string
	Merge                    *Merge
	Coherent                 bool
	Checks                   Listing[Check]
	Statuses                 Listing[CommitStatus]
	StatusState              *string
	Reviews                  Listing[Review]
	Comments                 Listing[Comment]
	InlineComments           Listing[Comment]
}

type ErrorKind string

const (
	InvalidInput   ErrorKind = "invalid input"
	Authentication ErrorKind = "authentication"
	Permission     ErrorKind = "permission"
	Unavailable    ErrorKind = "absent or inaccessible"
	RateLimited    ErrorKind = "rate limited"
	Protocol       ErrorKind = "protocol"
	Limit          ErrorKind = "limit"
	Incoherent     ErrorKind = "incoherent"
	Transport      ErrorKind = "transport"
	Rejected       ErrorKind = "rejected"
)

// Error contains safe diagnostic metadata. Operation names are fixed by the
// adapter, and never include credentials, provider data or request URLs.
type Error struct {
	Kind       ErrorKind
	Operation  string
	HTTPStatus int
	RetryAt    *time.Time
}

func (e *Error) Error() string {
	return "SCM " + e.Operation + ": " + string(e.Kind)
}

// MergeGate captures one local readiness conclusion from provider or Shipit evidence.
type MergeGate struct {
	Name     string `json:"name"`
	Context  string `json:"context,omitempty"`
	AppID    int64  `json:"app_id,omitempty"`
	State    string `json:"state"`
	Bypassed bool   `json:"bypassed,omitempty"`
}

const (
	MergePassed  = "passed"
	MergeMissing = "missing"
	MergeBlocked = "blocked"
	MergeUnknown = "unknown"
)
