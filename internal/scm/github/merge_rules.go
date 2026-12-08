package github

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

type mergeRequirement struct {
	Context string `json:"context"`
	AppID   int64  `json:"app_id"`
}

func (r *read) requiredChecks(path route, branch string) ([]mergeRequirement, bool) {
	rules, activeKnown := r.rulesetChecks(path, branch)
	classic, classicKnown := r.classicChecks(path, branch)
	result := make([]mergeRequirement, 0, len(rules)+len(classic))
	seen := make(map[mergeRequirement]bool)
	known := activeKnown && classicKnown
	for _, rule := range append(rules, classic...) {
		if rule.AppID < -1 || rule.Context == "" || len(rule.Context) > 512 ||
			strings.ContainsFunc(rule.Context, unicode.IsControl) || strings.Contains(rule.Context, r.token) {
			known = false
			continue
		}
		rule.AppID = max(rule.AppID, 0)
		if !seen[rule] {
			result = append(result, rule)
			seen[rule] = true
		}
		if len(result) == 100 {
			return result, false
		}
	}
	return result, known
}

func (r *read) classicChecks(path route, branch string) ([]mergeRequirement, bool) {
	path.suffix, path.branchSegment = "/branches/"+branch, branch
	var info struct {
		Name      string `json:"name"`
		Protected *bool  `json:"protected"`
	}
	headers, err := r.getBranch("branch protection status", path, nil, &info)
	if err != nil || len(headers.Values("Link")) != 0 || info.Name != branch || info.Protected == nil {
		return nil, false
	}
	if !*info.Protected {
		return nil, true
	}
	var protection struct {
		Required *struct {
			Contexts []string           `json:"contexts"`
			Checks   []mergeRequirement `json:"checks"`
		} `json:"required_status_checks"`
	}
	path.suffix += "/protection"
	headers, err = r.getBranch("classic branch protection", path, nil, &protection)
	if err != nil || len(headers.Values("Link")) != 0 {
		return nil, false
	}
	if protection.Required == nil {
		return nil, true
	}
	required := protection.Required.Checks
	for _, context := range protection.Required.Contexts {
		covered := false
		for _, check := range protection.Required.Checks {
			if check.Context == context {
				covered = true
				break
			}
		}
		if !covered {
			required = append(required, mergeRequirement{Context: context})
		}
	}
	return required, protection.Required.Checks != nil || protection.Required.Contexts != nil
}

func (r *read) rulesetChecks(path route, branch string) ([]mergeRequirement, bool) {
	path.suffix, path.branchSegment = "/rules/branches/"+branch, branch
	type rule struct {
		Type       string `json:"type"`
		Parameters *struct {
			Checks []struct {
				Context       string `json:"context"`
				IntegrationID int64  `json:"integration_id"`
			} `json:"required_status_checks"`
		} `json:"parameters"`
	}
	var result []mergeRequirement
	known := true
	query := url.Values{"per_page": {strconv.Itoa(pageSize)}, "page": {"1"}}
	for number := 1; number <= maxPages; number++ {
		var rules []rule
		headers, err := r.getBranch("active branch rules", path, query, &rules)
		if err != nil || len(rules) > pageSize {
			return result, false
		}
		for _, rule := range rules {
			switch rule.Type {
			case "required_status_checks":
				if rule.Parameters == nil || len(rule.Parameters.Checks) == 0 {
					known = false
					continue
				}
				for _, check := range rule.Parameters.Checks {
					result = append(result, mergeRequirement{Context: check.Context, AppID: check.IntegrationID})
				}
			case "", "workflows", "required_deployments", "merge_queue", "code_scanning", "code_quality":
				known = false
			}
			if len(result) >= 100 {
				return result[:100], false
			}
		}
		query.Set("page", strconv.Itoa(number+1))
		next, valid := r.nextPage(headers, path, query, number)
		if !valid {
			return result, false
		}
		if !next {
			return result, known
		}
		if len(rules) == 0 {
			return result, false
		}
	}
	return result, false
}

func (r *read) getBranch(op string, target route, query url.Values, value any) (http.Header, error) {
	u := r.client.endpoint
	u.Path = target.path()
	u.RawPath = target.escapedBranchPath(u.Path)
	return r.requestURL(op, http.MethodGet, u, query, nil, http.StatusOK, value)
}

func (r route) escapedBranchPath(path string) string {
	// The final segment is encoded as one value even when a branch contains a slash.
	start := len(path) - len(r.suffix) + strings.Index(r.suffix, "/branches/") + len("/branches/")
	prefix := (&url.URL{Path: path[:start]}).EscapedPath()
	return prefix + url.PathEscape(r.branchSegment) + path[start+len(r.branchSegment):]
}
