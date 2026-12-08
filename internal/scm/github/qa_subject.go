package github

import (
	"context"
	"reflect"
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
	if !validOpenPull(observed) {
		return scm.Observation{}, failure(scm.Incoherent, "open pull")
	}
	return observed, nil
}

func validOpenPull(observed scm.Observation) bool {
	return observed.State != nil && *observed.State == "open" && observed.ClosedAt == nil &&
		(observed.Merged == nil || !*observed.Merged) && observed.Head.Repository != nil &&
		scm.ValidBranch(observed.Head.Ref) && scm.ValidBranch(observed.Base.Ref)
}

// ObservePullLifecycle reads authenticated pull metadata without check or
// discussion listings. Context is collected only for an open external pull.
func (p *Publisher) ObservePullLifecycle(ctx context.Context, pull scm.PullRequest, external bool) (scm.Observation, scm.PullContext, error) {
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	r, endpoint, err := p.openPullReader(ctx, pull)
	if err != nil {
		return scm.Observation{}, scm.PullContext{}, err
	}
	first, err := r.metadata(pull, endpoint, false)
	if err != nil {
		return scm.Observation{}, scm.PullContext{}, err
	}
	if !validOpenPull(first) && (first.State == nil || *first.State != "closed" || first.Merged == nil ||
		*first.Merged && (first.Merge.SHA == nil || first.Merge.At != nil && first.Merge.At.IsZero())) {
		return scm.Observation{}, scm.PullContext{}, failure(scm.Incoherent, "pull lifecycle")
	}
	var evidence scm.PullContext
	if external && *first.State == "open" {
		evidence = r.pullContext(first, endpoint)
	}
	last, err := r.metadata(pull, endpoint, false)
	if err != nil {
		return scm.Observation{}, scm.PullContext{}, err
	}
	if !reflect.DeepEqual(first, last) {
		return scm.Observation{}, scm.PullContext{}, failure(scm.Incoherent, "pull request changed")
	}
	return first, evidence, nil
}
