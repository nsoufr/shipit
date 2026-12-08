package github

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"github.com/contribyard/shipit/internal/scm"
)

// PrepareMerge reads the exact pull and its readiness, pinning the credential
// used by the eventual one-shot dispatch. A closed pull can only be observed.
func (p *Publisher) PrepareMerge(ctx context.Context, pull scm.PullRequest, external bool) (scm.Observation, *scm.PullContext, []scm.MergeGate, func(context.Context) (string, error), error) {
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	r, path, err := p.openPullReader(ctx, pull)
	if err != nil {
		return scm.Observation{}, nil, nil, nil, err
	}
	first, err := r.metadata(pull, path, false)
	if err != nil {
		return scm.Observation{}, nil, nil, nil, err
	}
	for _, derived := range []string{first.Head.SHA, first.Base.SHA, first.Base.Ref} {
		if strings.Contains(derived, r.token) {
			return scm.Observation{}, nil, nil, nil, failure(scm.Incoherent, "merge pull")
		}
	}
	if first.TestMergeSHA != nil && strings.Contains(*first.TestMergeSHA, r.token) {
		return scm.Observation{}, nil, nil, nil, failure(scm.Incoherent, "merge pull")
	}
	var source *scm.PullContext
	var gates []scm.MergeGate
	open := validOpenPull(first)
	if open {
		gates = r.mergeGates(first, path)
		if external {
			evidence := r.pullContext(first, path)
			source = &evidence
		}
	} else if first.State == nil || *first.State != "closed" || first.Merged == nil ||
		*first.Merged && (first.Merge.SHA == nil || first.Merge.At != nil && first.Merge.At.IsZero()) {
		return scm.Observation{}, nil, nil, nil, failure(scm.Incoherent, "merge pull")
	}
	last, err := r.metadata(pull, path, false)
	if err != nil {
		return scm.Observation{}, nil, nil, nil, err
	}
	if !reflect.DeepEqual(first, last) {
		return scm.Observation{}, nil, nil, nil, failure(scm.Incoherent, "merge pull changed")
	}
	if !open {
		return first, nil, nil, nil, nil
	}
	return first, source, gates, func(ctx context.Context) (string, error) {
		dispatch := read{client: r.client, ctx: ctx, token: r.token, remaining: maxReadSize}
		return dispatch.merge(path, first.Head.SHA)
	}, nil
}

func (r *read) merge(path route, expectedHead string) (string, error) {
	// The expected SHA was already parsed as exactly 40 lowercase hex digits.
	request := []byte(`{"sha":"` + expectedHead + `"}`)
	var response struct {
		Merged *bool  `json:"merged"`
		SHA    string `json:"sha"`
	}
	_, err := r.request("merge pull", http.MethodPut, path.path()+"/merge", nil, request, http.StatusOK, &response)
	if err != nil {
		return "", err
	}
	if response.Merged != nil && !*response.Merged {
		return "", failure(scm.Rejected, "merge pull")
	}
	if response.Merged == nil || !commitSHA.MatchString(response.SHA) || strings.Contains(response.SHA, r.token) {
		return "", failure(scm.Protocol, "merge receipt")
	}
	return response.SHA, nil
}

func (r *read) mergeGates(pull scm.Observation, path route) []scm.MergeGate {
	readiness := scm.MergeUnknown
	if pull.Draft != nil && pull.Mergeable != nil && pull.MergeState != nil {
		readiness = scm.MergeBlocked
		if !*pull.Draft && *pull.Mergeable && (*pull.MergeState == "clean" || *pull.MergeState == "unstable") {
			readiness = scm.MergePassed
		}
	}
	gates := []scm.MergeGate{{Name: "provider_readiness", State: readiness}}
	requirements, rulesComplete := r.requiredChecks(path, pull.Base.Ref)
	rules := scm.MergeUnknown
	if rulesComplete {
		rules = scm.MergePassed
	}
	gates = append(gates, scm.MergeGate{Name: "required_check_rules", State: rules})
	checks, statuses, headComplete := r.mergeEvidence(path, pull.Head.SHA)
	if !headComplete {
		gates = append(gates, scm.MergeGate{Name: "head_check_observation", State: scm.MergeUnknown})
	}
	complete := headComplete
	if pull.TestMergeSHA != nil && *pull.TestMergeSHA != pull.Head.SHA {
		testChecks, testStatuses, testComplete := r.mergeEvidence(path, *pull.TestMergeSHA)
		complete = complete && testComplete
		if len(testChecks.Items)+len(testStatuses.Items) != 0 {
			checks, statuses = testChecks, testStatuses
		}
	}
	for _, required := range requirements {
		state := scm.MergeUnknown
		if complete {
			state = requiredCheckState(required, checks.Items, statuses.Items)
		}
		gates = append(gates, scm.MergeGate{Name: "required_check", Context: required.Context, AppID: required.AppID, State: state})
	}
	return gates
}

func (r *read) mergeEvidence(path route, sha string) (scm.Listing[scm.Check], scm.Listing[scm.CommitStatus], bool) {
	path.suffix = "/commits/" + sha + "/check-runs"
	checks, checkErr := r.checks(path, sha)
	path.suffix = "/commits/" + sha + "/status"
	statuses, _, statusErr := r.statuses(path, sha)
	return checks, statuses, errors.Join(checkErr, statusErr) == nil && checks.Complete && statuses.Complete
}

func requiredCheckState(required mergeRequirement, checks []scm.Check, statuses []scm.CommitStatus) string {
	state := scm.MergeMissing
	// GitHub requires both a check and commit status when their names collide.
	// Older reruns cannot override the latest instance from the same source.
	latest := make(map[int64]scm.Check)
	for _, check := range checks {
		if check.Name != required.Context {
			continue
		}
		var app int64
		if check.AppID != nil {
			app = *check.AppID
		}
		if (required.AppID == 0 || required.AppID == app) && latest[app].ID < check.ID {
			latest[app] = check
		}
	}
	for _, check := range latest {
		if check.State != "completed" || check.Conclusion == nil {
			return scm.MergeBlocked
		}
		switch *check.Conclusion {
		case "success", "skipped", "neutral":
			state = scm.MergePassed
		default:
			return scm.MergeBlocked
		}
	}
	for _, status := range statuses {
		if status.Context != required.Context {
			continue
		}
		if status.State != "success" {
			return scm.MergeBlocked
		}
		if required.AppID != 0 {
			// The combined-status response exposes a user, not the originating app ID.
			return scm.MergeUnknown
		}
		state = scm.MergePassed
	}
	return state
}
