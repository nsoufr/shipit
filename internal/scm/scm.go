// Package scm keeps the pull request identities and publication receipts that
// stored records contain. Shipit no longer observes or writes pull requests.
package scm

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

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

type PublicationRevision struct {
	Repository Repository
	Branch     string
	SHA        string
}

// PublicationResult is the outcome a Build record kept of its draft PR.
type PublicationResult struct {
	ID      string
	Status  string
	Receipt PublicationReceipt
}

type PublicationReceipt struct {
	Pull     PullRequest
	PullID   int64
	ObjectID int64
	AuthorID int64
	Head     PublicationRevision
	Base     PublicationRevision
	Review   string
	Evidence string
}

var repositoryComponent = regexp.MustCompile(`^[a-z0-9_.-]{1,100}$`)

func (r Repository) ValidPublicationRepository() bool {
	return r.ID > 0 && repositoryComponent.MatchString(r.Owner) && repositoryComponent.MatchString(r.Name) &&
		r.Owner != "." && r.Owner != ".." && r.Name != "." && r.Name != ".."
}

// ValidBranch accepts unqualified Git branch names.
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
