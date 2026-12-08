package scm

import (
	"context"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/project"
)

type PublicationKind string

const (
	PublishDraft  PublicationKind = "draft"
	PublishReport PublicationKind = "report"
	PublishReview PublicationKind = "review"
)

type Disposition string

const (
	ReviewComment  Disposition = "COMMENT"
	Approve        Disposition = "APPROVE"
	RequestChanges Disposition = "REQUEST_CHANGES"
)

type PublicationRevision struct {
	Repository Repository
	Branch     string
	SHA        string
}

type Publication struct {
	ID      string
	Project project.ID
	Kind    PublicationKind
	Pull    PullRequest
	PullID  int64
	Head    PublicationRevision
	Base    PublicationRevision
	Title   string
	Body    string
	Review  Disposition
	QA      bool
}

type PublicationScope struct {
	Provider string
	Endpoint string
	AuthorID int64
}

type PublicationEvidence string

const (
	CreatedPublication PublicationEvidence = "create response"
	ListedPublication  PublicationEvidence = "reconciled observation"
)

type PublicationReceipt struct {
	Pull     PullRequest
	PullID   int64
	ObjectID int64
	AuthorID int64
	Head     PublicationRevision
	Base     PublicationRevision
	Review   string
	Evidence PublicationEvidence
}

// PublicationProvider prepares authorized writes and locates durable publication
// evidence. The returned dispatch function is for use after the local journal
// commits its fence. Preparation and finding a publication must only read.
type PublicationProvider interface {
	Scope() PublicationScope
	PreparePublication(context.Context, Publication, string) (func(context.Context) (PublicationReceipt, error), error)
	FindPublication(context.Context, Publication, string) (PublicationReceipt, error)
}

var (
	operationID         = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	repositoryComponent = regexp.MustCompile(`^[a-z0-9_.-]{1,100}$`)
	fullSHA             = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

// Valid requires a canonical project and stable provider subjects before a
// publication can be recorded. Branch names are unqualified Git branch names.
func (p Publication) Valid() bool {
	if !operationID.MatchString(p.ID) || !p.Project.Valid() || !p.Pull.Repository.ValidPublicationRepository() ||
		!p.Head.validPublicationRevision() || !validPublicationText(p.Body, 48<<10) {
		return false
	}
	sameName := p.Head.Repository.Owner == p.Pull.Repository.Owner && p.Head.Repository.Name == p.Pull.Repository.Name
	sameID := p.Head.Repository.ID == p.Pull.Repository.ID
	if sameName != sameID {
		return false
	}
	switch p.Kind {
	case PublishDraft:
		return !p.QA && p.Pull.Number == 0 && p.PullID == 0 && p.Review == "" && p.Base.validPublicationRevision() &&
			p.Base.Repository == p.Pull.Repository && !(sameID && p.Head.Branch == p.Base.Branch) &&
			validPublicationText(p.Title, 256) && strings.TrimSpace(p.Title) != "" && !strings.ContainsAny(p.Title, "\n\r")
	case PublishReport, PublishReview:
		if p.Pull.Number <= 0 || p.PullID <= 0 || p.Title != "" || strings.TrimSpace(p.Body) == "" ||
			p.QA != (p.Base != (PublicationRevision{})) ||
			p.QA && (!p.Base.validPublicationRevision() || p.Base.Repository != p.Pull.Repository) {
			return false
		}
		if p.Kind == PublishReport {
			return p.Review == ""
		}
		return p.Review == ReviewComment || p.Review == Approve || p.Review == RequestChanges
	default:
		return false
	}
}

func (r Repository) ValidPublicationRepository() bool {
	return r.ID > 0 && repositoryComponent.MatchString(r.Owner) && repositoryComponent.MatchString(r.Name) &&
		r.Owner != "." && r.Owner != ".." && r.Name != "." && r.Name != ".."
}

func (r PublicationRevision) validPublicationRevision() bool {
	return r.Repository.ValidPublicationRepository() && fullSHA.MatchString(r.SHA) && ValidBranch(r.Branch)
}

func ValidBranch(name string) bool {
	if name == "" || name == "@" || len(name) > 255 || !utf8.ValidString(name) || strings.HasPrefix(name, "-") ||
		strings.HasPrefix(name, "refs/") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.ContainsAny(name, " ~^:?*[\\") || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}
	for component := range strings.SplitSeq(name, "/") {
		if component == "" || strings.HasPrefix(component, ".") || strings.HasSuffix(component, ".lock") {
			return false
		}
	}
	return true
}

func validPublicationText(value string, maxBytes int) bool {
	return len(value) <= maxBytes && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}
