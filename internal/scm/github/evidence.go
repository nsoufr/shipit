package github

import (
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/scm"
)

type checkRun struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	SHA        string     `json:"head_sha"`
	State      string     `json:"status"`
	Conclusion *string    `json:"conclusion"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"completed_at"`
	URL        *string    `json:"html_url"`
	APIURL     *string    `json:"url"`
	App        *struct {
		ID int64 `json:"id"`
	} `json:"app"`
	Suite *struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

func (r *read) checks(endpoint route, sha string) (scm.Listing[scm.Check], error) {
	const op = "check runs"
	return collect(r, op, endpoint, url.Values{"filter": {"all"}}, func(query url.Values) (page[scm.Check], error) {
		var wire struct {
			Total *int       `json:"total_count"`
			Runs  []checkRun `json:"check_runs"`
		}
		header, err := r.get(op, endpoint.path(), query, &wire)
		if err != nil {
			return page[scm.Check]{}, err
		}
		if wire.Total == nil || *wire.Total < 0 || wire.Runs == nil {
			return page[scm.Check]{}, failure(scm.Protocol, op)
		}
		items := make([]scm.Check, 0, len(wire.Runs))
		for _, run := range wire.Runs {
			if run.ID <= 0 || run.Name == "" || !commitSHA.MatchString(run.SHA) {
				return page[scm.Check]{}, failure(scm.Protocol, op)
			}
			self := endpoint
			self.suffix = "/check-runs/" + strconv.FormatInt(run.ID, 10)
			if run.SHA != sha || (run.APIURL != nil && !r.sameResource(*run.APIURL, self)) {
				return page[scm.Check]{}, failure(scm.Incoherent, op)
			}
			check := scm.Check{
				ID: run.ID, Name: run.Name, SHA: run.SHA, State: run.State, Conclusion: run.Conclusion,
				StartedAt: run.StartedAt, FinishedAt: run.FinishedAt, URL: run.URL,
			}
			if run.App != nil && run.App.ID > 0 {
				check.AppID = &run.App.ID
			}
			if run.Suite != nil && run.Suite.ID > 0 {
				check.SuiteID = &run.Suite.ID
			}
			items = append(items, check)
		}
		return page[scm.Check]{items: items, total: wire.Total, link: header}, nil
	}, func(item scm.Check) int64 { return item.ID })
}

type commitStatus struct {
	ID          int64      `json:"id"`
	Context     string     `json:"context"`
	State       string     `json:"state"`
	Description *string    `json:"description"`
	TargetURL   *string    `json:"target_url"`
	CreatedAt   *time.Time `json:"created_at"`
	Actor       *scm.Actor `json:"creator"`
	APIURL      *string    `json:"url"`
}

func (r *read) statuses(endpoint route, sha string) (scm.Listing[scm.CommitStatus], *string, error) {
	const op = "combined commit status"
	var state *string
	contexts := make(map[string]struct{})
	result, err := collect(r, op, endpoint, url.Values{}, func(query url.Values) (page[scm.CommitStatus], error) {
		var wire struct {
			SHA       string            `json:"sha"`
			Total     *int              `json:"total_count"`
			State     *string           `json:"state"`
			Statuses  []commitStatus    `json:"statuses"`
			Repo      *gitHubRepository `json:"repository"`
			CommitURL *string           `json:"commit_url"`
		}
		header, err := r.get(op, endpoint.path(), query, &wire)
		if err != nil {
			return page[scm.CommitStatus]{}, err
		}
		if wire.Total == nil || *wire.Total < 0 || wire.Statuses == nil || !commitSHA.MatchString(wire.SHA) {
			return page[scm.CommitStatus]{}, failure(scm.Protocol, op)
		}
		if wire.SHA != sha || (wire.Repo != nil && (wire.Repo.ID != endpoint.repo.ID ||
			!strings.EqualFold(wire.Repo.FullName, endpoint.repo.Owner+"/"+endpoint.repo.Name))) {
			return page[scm.CommitStatus]{}, failure(scm.Incoherent, op)
		}
		if wire.CommitURL != nil {
			parent := endpoint
			parent.suffix = "/commits/" + sha
			documented := endpoint
			documented.suffix = "/" + sha
			if !r.sameResource(*wire.CommitURL, parent) && !r.sameResource(*wire.CommitURL, documented) {
				return page[scm.CommitStatus]{}, failure(scm.Incoherent, op)
			}
		}
		if query.Get("page") == "1" {
			state = wire.State
		}
		if !reflect.DeepEqual(state, wire.State) {
			return page[scm.CommitStatus]{}, failure(scm.Incoherent, op)
		}
		items := make([]scm.CommitStatus, 0, len(wire.Statuses))
		self := endpoint
		self.suffix = "/statuses/" + sha
		for _, status := range wire.Statuses {
			if status.ID <= 0 || status.Context == "" {
				return page[scm.CommitStatus]{}, failure(scm.Protocol, op)
			}
			if status.APIURL != nil && !r.sameResource(*status.APIURL, self) {
				return page[scm.CommitStatus]{}, failure(scm.Incoherent, op)
			}
			name := strings.ToLower(status.Context)
			if _, exists := contexts[name]; exists {
				return page[scm.CommitStatus]{}, failure(scm.Incoherent, op)
			}
			contexts[name] = struct{}{}
			items = append(items, scm.CommitStatus{
				ID: status.ID, Context: status.Context, State: status.State, Description: status.Description,
				TargetURL: status.TargetURL, CreatedAt: status.CreatedAt, Actor: status.Actor,
			})
		}
		return page[scm.CommitStatus]{items: items, total: wire.Total, link: header}, nil
	}, func(item scm.CommitStatus) int64 { return item.ID })
	if err != nil {
		return result, nil, err
	}
	if state != nil && !consistentStatus(*state, result.Items) {
		result.Complete = false
		return result, nil, failure(scm.Incoherent, op)
	}
	return result, state, nil
}

// Check known aggregate states against the returned contexts. Missing and
// future state values remain provider observations, with no inferred aggregate.
func consistentStatus(state string, items []scm.CommitStatus) bool {
	switch state {
	case "pending", "success", "failure":
	default:
		return true
	}
	if len(items) == 0 {
		return state == "pending"
	}
	pending, unknown := false, false
	for _, item := range items {
		switch item.State {
		case "failure", "error":
			return state == "failure"
		case "pending":
			if state == "success" {
				return false
			}
			pending = true
		case "success":
		default:
			unknown = true
		}
	}
	if unknown {
		return state != "success"
	}
	if pending {
		return state == "pending"
	}
	return state == "success"
}
