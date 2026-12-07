package github

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	"github.com/contribyard/shipit/internal/scm"
)

func (x publication) draftReceipt(wire pullMetadata) (scm.PublicationReceipt, error) {
	const op = "draft pull request receipt"
	head, headOK := parseRevision(wire.Head)
	base, baseOK := parseRevision(wire.Base)
	if wire.Number <= 0 || wire.ID <= 0 || !baseOK || base.Repository == nil || *base.Repository != x.intent.Pull.Repository {
		return scm.PublicationReceipt{}, failure(scm.Incoherent, op)
	}
	pull := x.pull
	pull.suffix += "/" + strconv.Itoa(wire.Number)
	if wire.APIURL != nil && !x.r.sameResource(*wire.APIURL, pull) {
		return scm.PublicationReceipt{}, failure(scm.Incoherent, op)
	}
	receipt := scm.PublicationReceipt{
		Pull:   scm.PullRequest{Repository: x.intent.Pull.Repository, Number: wire.Number},
		PullID: wire.ID, ObjectID: wire.ID, AuthorID: actorID(wire.Actor),
		Head: x.receiptRevision(head), Base: x.receiptRevision(base),
	}
	if !headOK || receipt.Head != x.intent.Head || receipt.Base != x.intent.Base ||
		receipt.AuthorID != x.author || !textIs(wire.Body, x.body) || !textIs(wire.Title, x.intent.Title) ||
		!textIs(wire.State, "open") || wire.Draft == nil || !*wire.Draft ||
		(wire.Merged != nil && *wire.Merged) || wire.MergedAt != nil {
		return receipt, failure(scm.Incoherent, op)
	}
	return receipt, nil
}

func (x publication) receiptRevision(rev scm.Revision) scm.PublicationRevision {
	result := publicationRevision(rev)
	result.Branch = x.receiptText(result.Branch, 255)
	result.SHA = x.receiptText(result.SHA, 40)
	// parseRepository canonicalizes names before they reach the receipt.
	token := strings.ToLower(x.r.token)
	if strings.Contains(result.Repository.Owner, token) {
		result.Repository.Owner = ""
	}
	if strings.Contains(result.Repository.Name, token) {
		result.Repository.Name = ""
	}
	return result
}

func (x publication) receiptText(value string, limit int) string {
	if len(value) > limit || strings.Contains(value, x.r.token) {
		return ""
	}
	return value
}

func (x publication) reportReceipt(wire commentRecord) (scm.PublicationReceipt, error) {
	if wire.IssueURL == nil || !x.r.sameResource(*wire.IssueURL, x.issue) ||
		(wire.PullURL != nil && !x.r.sameResource(*wire.PullURL, x.pull)) {
		return scm.PublicationReceipt{}, failure(scm.Incoherent, "report parent")
	}
	return x.reportEvidence(scm.Comment{ID: wire.ID, Actor: wire.Actor, Body: wire.Body})
}

func (x publication) reportEvidence(comment scm.Comment) (scm.PublicationReceipt, error) {
	receipt := x.discussionReceipt(comment.ID, comment.Actor)
	if receipt.ObjectID <= 0 || receipt.AuthorID != x.author || !textIs(comment.Body, x.body) {
		return receipt, failure(scm.Incoherent, "report receipt")
	}
	// The exact report body carries this scope; GitHub's issue comment does
	// not natively bind a commit.
	receipt.Head = x.intent.Head
	return receipt, nil
}

func (x publication) reviewReceipt(wire reviewRecord) (scm.PublicationReceipt, error) {
	linked := wire.Links.PullRequest.Href
	if (wire.PullURL == nil && linked == nil) ||
		(wire.PullURL != nil && !x.r.sameResource(*wire.PullURL, x.pull)) ||
		(linked != nil && !x.r.sameResource(*linked, x.pull)) {
		return scm.PublicationReceipt{}, failure(scm.Incoherent, "review parent")
	}
	return x.reviewEvidence(scm.Review{ID: wire.ID, Actor: wire.Actor, Body: wire.Body, CommitSHA: wire.CommitSHA, State: wire.State})
}

func (x publication) reviewEvidence(review scm.Review) (scm.PublicationReceipt, error) {
	receipt := x.discussionReceipt(review.ID, review.Actor)
	switch review.State {
	case "APPROVED", "CHANGES_REQUESTED", "COMMENTED", "DISMISSED", "PENDING":
		receipt.Review = x.receiptText(review.State, len("CHANGES_REQUESTED"))
	}
	if validOptionalSHA(review.CommitSHA) && review.CommitSHA != nil {
		receipt.Head.SHA = x.receiptText(*review.CommitSHA, 40)
	}
	if receipt.ObjectID <= 0 || receipt.AuthorID != x.author || !textIs(review.Body, x.body) ||
		receipt.Head.SHA != x.intent.Head.SHA || receipt.Review != reviewState(x.intent.Review) {
		return receipt, failure(scm.Incoherent, "review receipt")
	}
	receipt.Head = x.intent.Head
	return receipt, nil
}

func (x publication) discussionReceipt(id int64, actor *scm.Actor) scm.PublicationReceipt {
	if id <= 0 {
		return scm.PublicationReceipt{}
	}
	return scm.PublicationReceipt{
		Pull: x.intent.Pull, PullID: x.intent.PullID, ObjectID: id, AuthorID: actorID(actor),
	}
}

func actorID(actor *scm.Actor) int64 {
	if actor == nil {
		return 0
	}
	return actor.ID
}

func textIs(field *string, expected string) bool {
	return field != nil && *field == expected
}

func reviewState(event scm.Disposition) string {
	switch event {
	case scm.Approve:
		return "APPROVED"
	case scm.RequestChanges:
		return "CHANGES_REQUESTED"
	default:
		return "COMMENTED"
	}
}

// FindPublication performs bounded reads. A provider cannot attest to a
// draft's creation-time revisions through a later list response.
func (p *Publisher) FindPublication(ctx context.Context, intent scm.Publication, marker string) (scm.PublicationReceipt, error) {
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	x, err := p.publication(ctx, intent, marker)
	if err != nil {
		return scm.PublicationReceipt{}, err
	}
	if intent.Kind == scm.PublishDraft {
		return x.findDraft()
	}
	if _, err := x.pullHead(); err != nil {
		return scm.PublicationReceipt{}, err
	}
	receipt, err := x.findDiscussion()
	return x.confirmDiscussionParent(receipt, err)
}

func (x publication) findDraft() (scm.PublicationReceipt, error) {
	const op = "find draft pull request"
	if err := x.r.verifyRepository(x.intent.Pull.Repository); err != nil {
		return scm.PublicationReceipt{}, err
	}
	filters := url.Values{"state": {"all"}, "head": {x.intent.Head.Repository.Owner + ":" + x.intent.Head.Branch}}
	list, err := collect(x.r, op, x.pull, filters, func(q url.Values) (page[pullMetadata], error) {
		var wire []pullMetadata
		header, err := x.r.get(op, x.pull.path(), q, &wire)
		if err != nil {
			return page[pullMetadata]{}, err
		}
		for _, item := range wire {
			if item.ID <= 0 || item.Number <= 0 {
				return page[pullMetadata]{}, failure(scm.Protocol, op)
			}
		}
		return page[pullMetadata]{items: wire, link: header}, nil
	}, func(item pullMetadata) int64 { return item.ID })
	if err != nil {
		return scm.PublicationReceipt{}, err
	}
	return findMarked(list.Items, x, func(item pullMetadata) (*string, *scm.Actor) {
		return item.Body, item.Actor
	}, x.draftReceipt)
}

func (x publication) findDiscussion() (scm.PublicationReceipt, error) {
	if x.intent.Kind == scm.PublishReport {
		list, err := x.r.comments("find pull request report", x.issue)
		if err != nil {
			return scm.PublicationReceipt{}, err
		}
		return findMarked(list.Items, x, func(item scm.Comment) (*string, *scm.Actor) {
			return item.Body, item.Actor
		}, x.reportEvidence)
	}
	list, err := x.r.reviews(x.pull)
	if err != nil {
		return scm.PublicationReceipt{}, err
	}
	return findMarked(list.Items, x, func(item scm.Review) (*string, *scm.Actor) {
		return item.Body, item.Actor
	}, x.reviewEvidence)
}

func findMarked[T any](items []T, x publication, metadata func(T) (*string, *scm.Actor), verify func(T) (scm.PublicationReceipt, error)) (scm.PublicationReceipt, error) {
	var matched *T
	for _, item := range items {
		body, actor := metadata(item)
		if body == nil || !strings.HasPrefix(*body, x.marker) || (actor != nil && actor.ID > 0 && actor.ID != x.author) {
			continue
		}
		if matched != nil {
			return scm.PublicationReceipt{}, failure(scm.Incoherent, "multiple publication matches")
		}
		matched = &item
	}
	if matched == nil {
		return scm.PublicationReceipt{}, failure(scm.Unavailable, "publication evidence")
	}
	return verify(*matched)
}
