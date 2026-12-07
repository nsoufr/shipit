package github

import (
	"context"
	"strconv"

	"github.com/contribyard/shipit/internal/scm"
)

// BuildBase reads a branch tip only after verifying the configured actor and
// the repository's stable identity.
func (p *Publisher) BuildBase(ctx context.Context, repo scm.Repository, branch string) (string, error) {
	if !repo.ValidPublicationRepository() || !scm.ValidBranch(branch) {
		return "", failure(scm.InvalidInput, "build base")
	}
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	r, err := p.authenticatedRead(ctx)
	if err != nil {
		return "", err
	}
	if err := r.verifyRepository(repo); err != nil {
		return "", err
	}
	return r.branchTip(repo, branch)
}

// VerifyBuildDraft observes a currently open, authored draft with the exact
// repository, branches and revisions. It reads no QA or approval evidence.
func (p *Publisher) VerifyBuildDraft(ctx context.Context, pull scm.PullRequest, id int64, head, base scm.PublicationRevision) error {
	intent := scm.Publication{ID: "build-observation", Kind: scm.PublishDraft,
		Pull: scm.PullRequest{Repository: pull.Repository}, Head: head, Base: base, Title: "Build draft"}
	if !pull.Repository.ValidPublicationRepository() || pull.Number <= 0 || id <= 0 ||
		head.Repository != pull.Repository || !scm.ValidBranch(head.Branch) || !scm.ValidBranch(base.Branch) ||
		base.Repository != pull.Repository || head.Branch == base.Branch ||
		!commitSHA.MatchString(head.SHA) || !commitSHA.MatchString(base.SHA) {
		return failure(scm.InvalidInput, "build draft")
	}
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	r, err := p.authenticatedRead(ctx)
	if err != nil {
		return err
	}
	x := publication{r: r, intent: intent}
	if err := x.preflightDraft(); err != nil {
		return err
	}
	endpoint := route{prefix: p.client.endpoint.Path, repo: pull.Repository, suffix: "/pulls/" + strconv.Itoa(pull.Number)}
	observed, err := r.metadata(pull, endpoint, true)
	if err != nil {
		return err
	}
	if observed.ID != id || observed.Actor == nil || observed.Actor.ID != p.author ||
		observed.State == nil || *observed.State != "open" || observed.Draft == nil || !*observed.Draft || observed.ClosedAt != nil ||
		observed.Merged != nil && *observed.Merged || publicationRevision(observed.Head) != head || publicationRevision(observed.Base) != base {
		return failure(scm.Incoherent, "build draft")
	}
	return nil
}
