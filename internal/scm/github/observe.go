package github

import (
	"context"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/scm"
)

var _ scm.Observer = (*Client)(nil)

type gitHubRepository struct {
	FullName string `json:"full_name"`
	ID       int64  `json:"id"`
}

type gitHubRevision struct {
	Repo *gitHubRepository `json:"repo"`
	Ref  string            `json:"ref"`
	SHA  string            `json:"sha"`
}

type pullMetadata struct {
	ID             int64          `json:"id"`
	Number         int            `json:"number"`
	Head           gitHubRevision `json:"head"`
	Base           gitHubRevision `json:"base"`
	Title          *string        `json:"title"`
	Body           *string        `json:"body"`
	URL            *string        `json:"html_url"`
	APIURL         *string        `json:"url"`
	Actor          *scm.Actor     `json:"user"`
	State          *string        `json:"state"`
	Draft          *bool          `json:"draft"`
	Mergeable      *bool          `json:"mergeable"`
	MergeState     *string        `json:"mergeable_state"`
	Merged         *bool          `json:"merged"`
	UpdatedAt      *time.Time     `json:"updated_at"`
	ClosedAt       *time.Time     `json:"closed_at"`
	MergedAt       *time.Time     `json:"merged_at"`
	MergedBy       *scm.Actor     `json:"merged_by"`
	MergeCommitSHA *string        `json:"merge_commit_sha"`
}

func validComponent(value string) bool {
	return repoComponent.MatchString(value) && value != "." && value != ".."
}

func normalized(repo scm.Repository) scm.Repository {
	repo.Owner = strings.ToLower(repo.Owner)
	repo.Name = strings.ToLower(repo.Name)
	return repo
}

func parseRevision(wire gitHubRevision) (scm.Revision, bool) {
	rev := scm.Revision{Ref: wire.Ref, SHA: wire.SHA}
	if wire.Ref == "" || !commitSHA.MatchString(wire.SHA) {
		return scm.Revision{}, false
	}
	if wire.Repo == nil {
		return rev, true
	}
	repo, ok := parseRepository(*wire.Repo)
	rev.Repository = &repo
	return rev, ok
}

func parseRepository(wire gitHubRepository) (scm.Repository, bool) {
	owner, name, found := strings.Cut(wire.FullName, "/")
	if !found || !validComponent(owner) || !validComponent(name) || wire.ID <= 0 {
		return scm.Repository{}, false
	}
	return normalized(scm.Repository{Owner: owner, Name: name, ID: wire.ID}), true
}

func (r *read) metadata(subject scm.PullRequest, pull route, currentDraft bool) (scm.Observation, error) {
	const op = "pull request"
	var wire pullMetadata
	headers, err := r.get(op, pull.path(), nil, &wire)
	if err != nil {
		return scm.Observation{}, err
	}
	if len(headers.Values("Link")) != 0 || wire.ID <= 0 {
		return scm.Observation{}, failure(scm.Protocol, op)
	}
	if (currentDraft || wire.Merged == nil) && (wire.MergedAt != nil || wire.MergedBy != nil) {
		return scm.Observation{}, failure(scm.Incoherent, op)
	}
	head, headOK := parseRevision(wire.Head)
	base, baseOK := parseRevision(wire.Base)
	if !headOK || !baseOK || base.Repository == nil || !validOptionalSHA(wire.MergeCommitSHA) {
		return scm.Observation{}, failure(scm.Protocol, op)
	}
	repo := *base.Repository
	if wire.Number != subject.Number || repo.Owner != subject.Repository.Owner || repo.Name != subject.Repository.Name ||
		(subject.Repository.ID != 0 && subject.Repository.ID != repo.ID) {
		return scm.Observation{}, failure(scm.Incoherent, op)
	}
	pull.repo = repo
	if wire.APIURL != nil && !r.sameResource(*wire.APIURL, pull) {
		return scm.Observation{}, failure(scm.Incoherent, op)
	}
	if head.Repository != nil {
		h := *head.Repository
		sameName := h.Owner == repo.Owner && h.Name == repo.Name
		if sameName != (h.ID == repo.ID) {
			return scm.Observation{}, failure(scm.Incoherent, op)
		}
	}
	observation := scm.Observation{
		PullRequest:              scm.PullRequest{Repository: repo, Number: wire.Number},
		CommitEvidenceRepository: repo,
		ID:                       wire.ID, Head: head, Base: base, Title: wire.Title, Body: wire.Body, URL: wire.URL,
		Actor: wire.Actor, State: wire.State, Draft: wire.Draft, Mergeable: wire.Mergeable,
		MergeState: wire.MergeState, Merged: wire.Merged, UpdatedAt: wire.UpdatedAt, ClosedAt: wire.ClosedAt,
	}
	if wire.Merged != nil {
		if *wire.Merged {
			if wire.State != nil && *wire.State == "open" {
				return scm.Observation{}, failure(scm.Incoherent, op)
			}
			observation.Merge = &scm.Merge{SHA: wire.MergeCommitSHA, At: wire.MergedAt, Actor: wire.MergedBy}
		} else {
			if wire.MergedAt != nil || wire.MergedBy != nil {
				return scm.Observation{}, failure(scm.Incoherent, op)
			}
			observation.TestMergeSHA = wire.MergeCommitSHA
		}
	}
	return observation, nil
}

// Observe issues bounded GETs using the PR's base repository for metadata and
// discussion. Commit evidence comes from the PR repository at the exact head SHA.
func (c *Client) Observe(ctx context.Context, subject scm.PullRequest) (scm.Observation, error) {
	repo := subject.Repository
	if !validComponent(repo.Owner) || !validComponent(repo.Name) || repo.ID < 0 || subject.Number <= 0 {
		return scm.Observation{}, failure(scm.InvalidInput, "pull request")
	}
	if err := ctx.Err(); err != nil {
		return scm.Observation{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	r := read{client: c, ctx: ctx, remaining: maxReadSize}
	if c.credential != nil {
		r.token = c.credential()
		if r.token != "" && (len(r.token) > 4096 || !bearerToken.MatchString(r.token)) {
			return scm.Observation{}, failure(scm.InvalidInput, "credential")
		}
	}
	subject.Repository = normalized(repo)
	number := strconv.Itoa(subject.Number)
	pull := route{prefix: c.endpoint.Path, repo: subject.Repository, suffix: "/pulls/" + number}
	first, err := r.metadata(subject, pull, false)
	if err != nil {
		return first, err
	}
	observed := first
	pull.repo = first.PullRequest.Repository
	if err := r.discussion(&observed, pull, number); err != nil {
		return observed, err
	}
	checkRoute := route{
		prefix: c.endpoint.Path, repo: first.CommitEvidenceRepository,
		suffix: "/commits/" + first.Head.SHA + "/check-runs",
	}
	observed.Checks, err = r.checks(checkRoute, first.Head.SHA)
	if err != nil {
		return observed, err
	}
	statusRoute := checkRoute
	statusRoute.suffix = "/commits/" + first.Head.SHA + "/status"
	observed.Statuses, observed.StatusState, err = r.statuses(statusRoute, first.Head.SHA)
	if err != nil {
		return observed, err
	}
	last, err := r.metadata(first.PullRequest, pull, false)
	if err != nil {
		return observed, err
	}
	if !reflect.DeepEqual(first, last) {
		return observed, failure(scm.Incoherent, "pull request changed")
	}
	observed.Coherent = true
	return observed, nil
}

func validOptionalSHA(sha *string) bool {
	return sha == nil || commitSHA.MatchString(*sha)
}

func (r *read) sameResource(value string, endpoint route) bool {
	u, err := url.Parse(value)
	return err == nil && u.IsAbs() && r.trustedURL(u, endpoint) && u.RawQuery == "" && !u.ForceQuery
}
