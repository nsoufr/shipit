package github

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/contribyard/shipit/internal/scm"
)

var _ scm.PublicationProvider = (*Publisher)(nil)

type Publisher struct {
	client *Client
	author int64
}

// NewPublisher authorizes only the expected stable GitHub user ID. The
// supplied in-memory token must support the authenticated-user endpoint.
func NewPublisher(endpoint string, author int64, credential func() string) (*Publisher, error) {
	if author <= 0 || credential == nil {
		return nil, failure(scm.InvalidInput, "publication credentials")
	}
	client, err := New(endpoint, credential)
	if err != nil {
		return nil, err
	}
	return &Publisher{client: client, author: author}, nil
}

func (p *Publisher) Scope() scm.PublicationScope {
	return scm.PublicationScope{Provider: "github", Endpoint: p.client.endpoint.String(), AuthorID: p.author}
}

func (p *Publisher) authenticatedRead(ctx context.Context) (*read, error) {
	r := &read{client: p.client, ctx: ctx, remaining: maxReadSize, token: p.client.credential()}
	if r.token == "" || len(r.token) > 4096 || !bearerToken.MatchString(r.token) {
		return nil, failure(scm.Authentication, "publication credentials")
	}
	var actor scm.Actor
	if _, err := r.get("publication author", p.client.endpoint.Path+"/user", nil, &actor); err != nil {
		return nil, err
	}
	if actor.ID != p.author {
		return nil, failure(scm.Permission, "publication author")
	}
	return r, nil
}

func (p *Publisher) PreparePublication(ctx context.Context, intent scm.Publication, marker string) (func(context.Context) (scm.PublicationReceipt, error), error) {
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	x, err := p.publication(ctx, intent, marker)
	if err != nil {
		return nil, err
	}
	if intent.Kind == scm.PublishDraft {
		if err := x.preflightDraft(); err != nil {
			return nil, err
		}
	} else if intent.QA {
		if err := x.preflightQA(); err != nil {
			return nil, err
		}
	} else {
		head, err := x.pullHead()
		if err != nil {
			return nil, err
		}
		if head != intent.Head {
			return nil, failure(scm.Incoherent, "publication requested head")
		}
	}
	return func(ctx context.Context) (scm.PublicationReceipt, error) {
		ctx, cancel := context.WithTimeout(ctx, observeTimeout)
		defer cancel()
		// The authenticated token is pinned across preflight and dispatch.
		dispatch := x
		dispatch.r = &read{client: x.r.client, ctx: ctx, token: x.r.token, remaining: maxReadSize}
		return dispatch.send()
	}, nil
}

type publication struct {
	r      *read
	intent scm.Publication
	author int64
	body   string
	marker string
	pull   route
	issue  route
}

func (p *Publisher) publication(ctx context.Context, intent scm.Publication, marker string) (publication, error) {
	if !intent.Valid() || !validMarker(marker) {
		return publication{}, failure(scm.InvalidInput, "publication correlation")
	}
	r, err := p.authenticatedRead(ctx)
	if err != nil {
		return publication{}, err
	}
	base := route{prefix: p.client.endpoint.Path, repo: intent.Pull.Repository}
	x := publication{r: r, intent: intent, author: p.author, pull: base, issue: base}
	x.pull.suffix = "/pulls"
	if intent.Pull.Number != 0 {
		number := strconv.Itoa(intent.Pull.Number)
		x.pull.suffix += "/" + number
		x.issue.suffix = "/issues/" + number
	}
	x.marker = "<!-- Shipit publication " + marker + " -->"
	x.body = x.marker + "\n\n"
	if intent.Kind == scm.PublishReport {
		x.body += "Reviewed revision: `" + intent.Head.SHA + "`\n\n"
	}
	x.body += intent.Body
	return x, nil
}

func validMarker(marker string) bool {
	// crypto/rand.Text yields an unpadded base32 string of at least 128 bits.
	if len(marker) < 26 || len(marker) > 64 {
		return false
	}
	for _, c := range marker {
		if (c < 'A' || c > 'Z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
}

func (x publication) pullHead() (scm.PublicationRevision, error) {
	observed, err := x.r.metadata(x.intent.Pull, x.pull, false)
	if err != nil {
		return scm.PublicationRevision{}, err
	}
	if observed.ID != x.intent.PullID {
		return scm.PublicationRevision{}, failure(scm.Incoherent, "publication pull request identity")
	}
	return publicationRevision(observed.Head), nil
}

func publicationRevision(rev scm.Revision) scm.PublicationRevision {
	result := scm.PublicationRevision{Branch: rev.Ref, SHA: rev.SHA}
	if rev.Repository != nil {
		result.Repository = *rev.Repository
	}
	return result
}

func (x publication) preflightQA() error {
	if err := x.r.verifyRepository(x.intent.Pull.Repository); err != nil {
		return err
	}
	pull, err := x.r.openPull(x.intent.Pull, x.pull)
	if err != nil {
		return err
	}
	if pull.ID != x.intent.PullID || publicationRevision(pull.Head) != x.intent.Head ||
		publicationRevision(pull.Base) != x.intent.Base {
		return failure(scm.Incoherent, "QA publication subject")
	}
	if x.intent.Review == scm.Approve && (actorID(pull.Actor) <= 0 || actorID(pull.Actor) == x.author) {
		return failure(scm.Permission, "QA peer approval eligibility")
	}
	return nil
}

func (x publication) preflightDraft() error {
	if err := x.r.verifyRepository(x.intent.Base.Repository); err != nil {
		return err
	}
	if x.intent.Head.Repository != x.intent.Base.Repository {
		if err := x.r.verifyRepository(x.intent.Head.Repository); err != nil {
			return err
		}
	}
	if err := x.r.verifyBranch(x.intent.Base); err != nil {
		return err
	}
	return x.r.verifyBranch(x.intent.Head)
}

func (r *read) verifyRepository(repo scm.Repository) error {
	const op = "publication repository identity"
	endpoint := route{prefix: r.client.endpoint.Path, repo: repo}
	var wire gitHubRepository
	header, err := r.get(op, endpoint.path(), nil, &wire)
	if err != nil {
		return err
	}
	observed, ok := parseRepository(wire)
	if len(header.Values("Link")) != 0 || !ok {
		return failure(scm.Protocol, op)
	}
	if observed != repo {
		return failure(scm.Incoherent, op)
	}
	return nil
}

func (r *read) verifyBranch(branch scm.PublicationRevision) error {
	sha, err := r.branchTip(branch.Repository, branch.Branch)
	if err != nil {
		return err
	}
	if sha != branch.SHA {
		return failure(scm.Incoherent, "publication branch")
	}
	return nil
}

func (r *read) branchTip(repo scm.Repository, branch string) (string, error) {
	const op = "publication branch"
	endpoint := route{prefix: r.client.endpoint.Path, repo: repo, suffix: "/git/ref/heads/" + branch}
	var wire struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA  string `json:"sha"`
			Type string `json:"type"`
		} `json:"object"`
	}
	header, err := r.get(op, endpoint.path(), nil, &wire)
	if err != nil {
		return "", err
	}
	if len(header.Values("Link")) != 0 || !commitSHA.MatchString(wire.Object.SHA) {
		return "", failure(scm.Protocol, op)
	}
	if wire.Ref != "refs/heads/"+branch || wire.Object.Type != "commit" {
		return "", failure(scm.Incoherent, op)
	}
	return wire.Object.SHA, nil
}

type draftRequest struct {
	Title               string `json:"title"`
	Body                string `json:"body"`
	Head                string `json:"head"`
	HeadRepo            string `json:"head_repo,omitempty"`
	Base                string `json:"base"`
	Draft               bool   `json:"draft"`
	MaintainerCanModify bool   `json:"maintainer_can_modify"`
}

type reportRequest struct {
	Body string `json:"body"`
}

type reviewRequest struct {
	Body  string          `json:"body"`
	SHA   string          `json:"commit_id"`
	Event scm.Disposition `json:"event"`
}

func (x publication) send() (scm.PublicationReceipt, error) {
	switch x.intent.Kind {
	case scm.PublishDraft:
		input := draftRequest{
			Title: x.intent.Title, Body: x.body, Head: x.intent.Head.Branch,
			Base: x.intent.Base.Branch, Draft: true,
		}
		if x.intent.Head.Repository != x.intent.Base.Repository {
			input.Head = x.intent.Head.Repository.Owner + ":" + input.Head
			if x.intent.Head.Repository.Owner == x.intent.Base.Repository.Owner {
				input.HeadRepo = x.intent.Head.Repository.Name
			}
		}
		var wire pullMetadata
		if err := x.post("create draft pull request", x.pull.path(), input, http.StatusCreated, &wire); err != nil {
			return scm.PublicationReceipt{}, err
		}
		return x.draftReceipt(wire)
	case scm.PublishReport:
		var wire commentRecord
		if err := x.post("create pull request report", x.issue.path()+"/comments", reportRequest{x.body}, http.StatusCreated, &wire); err != nil {
			return scm.PublicationReceipt{}, err
		}
		receipt, err := x.reportReceipt(wire)
		return x.confirmDiscussionParent(receipt, err)
	default:
		input := reviewRequest{Body: x.body, SHA: x.intent.Head.SHA, Event: x.intent.Review}
		var wire reviewRecord
		if err := x.post("create pull request review", x.pull.path()+"/reviews", input, http.StatusOK, &wire); err != nil {
			return scm.PublicationReceipt{}, err
		}
		receipt, err := x.reviewReceipt(wire)
		return x.confirmDiscussionParent(receipt, err)
	}
}

func (x publication) post(op, path string, input any, status int, result any) error {
	// Only the fixed concrete request structures above reach this method.
	payload, _ := json.Marshal(input)
	header, err := x.r.request(op, http.MethodPost, path, nil, payload, status, result)
	if err != nil {
		return err
	}
	if len(header.Values("Link")) != 0 {
		return failure(scm.Protocol, op)
	}
	return nil
}

func (x publication) confirmDiscussionParent(receipt scm.PublicationReceipt, err error) (scm.PublicationReceipt, error) {
	if err != nil {
		return receipt, err
	}
	_, err = x.pullHead()
	return receipt, err
}
