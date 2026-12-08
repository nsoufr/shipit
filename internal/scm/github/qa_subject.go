package github

import (
	"context"
	"strconv"

	"github.com/contribyard/shipit/internal/scm"
)

// OpenPull reads the exact open PR revisions from the bound upstream.
// It does not use a branch tip as a substitute for the pull head or base.
func (p *Publisher) OpenPull(ctx context.Context, pull scm.PullRequest) (scm.Observation, error) {
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	r, endpoint, err := p.openPullReader(ctx, pull)
	if err != nil {
		return scm.Observation{}, err
	}
	return r.openPull(pull, endpoint)
}

func (p *Publisher) openPullReader(ctx context.Context, pull scm.PullRequest) (*read, route, error) {
	if !pull.Repository.ValidPublicationRepository() || pull.Number <= 0 {
		return nil, route{}, failure(scm.InvalidInput, "open pull")
	}
	r, err := p.authenticatedRead(ctx)
	if err != nil {
		return nil, route{}, err
	}
	if err := r.verifyRepository(pull.Repository); err != nil {
		return nil, route{}, err
	}
	endpoint := route{prefix: p.client.endpoint.Path, repo: pull.Repository, suffix: "/pulls/" + strconv.Itoa(pull.Number)}
	return r, endpoint, nil
}

func (r *read) openPull(pull scm.PullRequest, endpoint route) (scm.Observation, error) {
	observed, err := r.metadata(pull, endpoint, true)
	if err != nil {
		return scm.Observation{}, err
	}
	if observed.State == nil || *observed.State != "open" || observed.ClosedAt != nil ||
		observed.Merged != nil && *observed.Merged || observed.Head.Repository == nil ||
		!scm.ValidBranch(observed.Head.Ref) || !scm.ValidBranch(observed.Base.Ref) {
		return scm.Observation{}, failure(scm.Incoherent, "open pull")
	}
	return observed, nil
}
