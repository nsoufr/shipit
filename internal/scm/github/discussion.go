package github

import (
	"net/url"
	"time"

	"github.com/contribyard/shipit/internal/scm"
)

type reviewRecord struct {
	ID          int64      `json:"id"`
	CommitSHA   *string    `json:"commit_id"`
	State       string     `json:"state"`
	Actor       *scm.Actor `json:"user"`
	Body        *string    `json:"body"`
	SubmittedAt *time.Time `json:"submitted_at"`
	URL         *string    `json:"html_url"`
	PullURL     *string    `json:"pull_request_url"`
	Links       struct {
		PullRequest struct {
			Href *string `json:"href"`
		} `json:"pull_request"`
	} `json:"_links"`
}

type commentRecord struct {
	ID                int64      `json:"id"`
	Actor             *scm.Actor `json:"user"`
	Body              *string    `json:"body"`
	CreatedAt         *time.Time `json:"created_at"`
	UpdatedAt         *time.Time `json:"updated_at"`
	URL               *string    `json:"html_url"`
	CommitSHA         *string    `json:"commit_id"`
	OriginalCommitSHA *string    `json:"original_commit_id"`
	ReviewID          *int64     `json:"pull_request_review_id"`
	ReplyToID         *int64     `json:"in_reply_to_id"`
	Path              *string    `json:"path"`
	Line              *int       `json:"line"`
	OriginalLine      *int       `json:"original_line"`
	IssueURL          *string    `json:"issue_url"`
	PullURL           *string    `json:"pull_request_url"`
}

func (r *read) discussion(observed *scm.Observation, pull route, number string) error {
	var err error
	observed.Reviews, err = r.reviews(pull)
	if err != nil {
		return err
	}
	issue := pull
	issue.suffix = "/issues/" + number
	observed.Comments, err = r.comments("issue comments", issue)
	if err != nil {
		return err
	}
	observed.InlineComments, err = r.comments("inline review comments", pull)
	return err
}

func (r *read) reviews(pull route) (scm.Listing[scm.Review], error) {
	const op = "pull request reviews"
	endpoint := pull
	endpoint.suffix += "/reviews"
	return collect(r, op, endpoint, url.Values{}, func(query url.Values) (page[scm.Review], error) {
		var wire []reviewRecord
		header, err := r.get(op, endpoint.path(), query, &wire)
		if err != nil {
			return page[scm.Review]{}, err
		}
		items := make([]scm.Review, 0, len(wire))
		for _, review := range wire {
			if review.ID <= 0 || !validOptionalSHA(review.CommitSHA) {
				return page[scm.Review]{}, failure(scm.Protocol, op)
			}
			linkedPull := review.Links.PullRequest.Href
			if (review.PullURL != nil && !r.sameResource(*review.PullURL, pull)) ||
				(linkedPull != nil && !r.sameResource(*linkedPull, pull)) {
				return page[scm.Review]{}, failure(scm.Incoherent, op)
			}
			items = append(items, scm.Review{
				ID: review.ID, CommitSHA: review.CommitSHA, State: review.State, Actor: review.Actor,
				Body: review.Body, SubmittedAt: review.SubmittedAt, URL: review.URL,
			})
		}
		return page[scm.Review]{items: items, link: header}, nil
	}, func(item scm.Review) int64 { return item.ID })
}

func (r *read) comments(op string, parent route) (scm.Listing[scm.Comment], error) {
	endpoint := parent
	endpoint.suffix += "/comments"
	return collect(r, op, endpoint, url.Values{}, func(query url.Values) (page[scm.Comment], error) {
		var wire []commentRecord
		header, err := r.get(op, endpoint.path(), query, &wire)
		if err != nil {
			return page[scm.Comment]{}, err
		}
		items := make([]scm.Comment, 0, len(wire))
		for _, comment := range wire {
			if comment.ID <= 0 || !validOptionalSHA(comment.CommitSHA) || !validOptionalSHA(comment.OriginalCommitSHA) {
				return page[scm.Comment]{}, failure(scm.Protocol, op)
			}
			if (comment.IssueURL != nil && !r.sameResource(*comment.IssueURL, parent)) ||
				(comment.PullURL != nil && !r.sameResource(*comment.PullURL, parent)) {
				return page[scm.Comment]{}, failure(scm.Incoherent, op)
			}
			items = append(items, scm.Comment{
				ID: comment.ID, Actor: comment.Actor, Body: comment.Body, CreatedAt: comment.CreatedAt,
				UpdatedAt: comment.UpdatedAt, URL: comment.URL, CommitSHA: comment.CommitSHA,
				OriginalCommitSHA: comment.OriginalCommitSHA, ReviewID: comment.ReviewID, ReplyToID: comment.ReplyToID,
				Path: comment.Path, Line: comment.Line, OriginalLine: comment.OriginalLine,
			})
		}
		return page[scm.Comment]{items: items, link: header}, nil
	}, func(item scm.Comment) int64 { return item.ID })
}
