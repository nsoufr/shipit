package github

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/scm"
)

var pullPath = regexp.MustCompile(`^/([a-zA-Z0-9_.-]+)/([a-zA-Z0-9_.-]+)/pull/([1-9][0-9]*)$`)
var issueReference = regexp.MustCompile(`(?i)\b(?:close[sd]?|fix(?:es|ed)?|resolve[sd]?)[ \t]+(#|https://github\.com/([a-z0-9_.-]+)/([a-z0-9_.-]+)/issues/|([a-z0-9_.-]+)/([a-z0-9_.-]+)#)([1-9][0-9]*)(?:$|[ \t\r\n.,;:!?)\]])`)

// ParsePullURL accepts the public GitHub pull landing page and yields only its
// route components. The URL never supplies a network endpoint or credential.
func ParsePullURL(raw string) (scm.PullRequest, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") || u.User != nil ||
		u.EscapedPath() != u.Path || strings.ContainsAny(raw, "?#") {
		return scm.PullRequest{}, false
	}
	match := pullPath.FindStringSubmatch(u.Path)
	if match == nil || !validComponent(match[1]) || !validComponent(match[2]) {
		return scm.PullRequest{}, false
	}
	number, err := strconv.Atoi(match[3])
	return scm.PullRequest{Repository: normalized(scm.Repository{Owner: match[1], Name: match[2]}), Number: number}, err == nil
}

// IntakePull captures bounded PR body and explicit closing-issue evidence
// between two matching open PR reads. Issue GETs are separate observations.
func (p *Publisher) IntakePull(ctx context.Context, pull scm.PullRequest) (scm.Observation, scm.PullContext, error) {
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	r, endpoint, err := p.openPullReader(ctx, pull)
	if err != nil {
		return scm.Observation{}, scm.PullContext{}, err
	}
	first, err := r.openPull(pull, endpoint)
	if err != nil {
		return scm.Observation{}, scm.PullContext{}, err
	}
	evidence := r.pullContext(first, endpoint)
	last, err := r.openPull(pull, endpoint)
	if err != nil {
		return scm.Observation{}, scm.PullContext{}, err
	}
	if !reflect.DeepEqual(first, last) {
		return scm.Observation{}, scm.PullContext{}, failure(scm.Incoherent, "pull request changed")
	}
	return first, evidence, nil
}

func validIntakeLogin(login string) bool {
	// GitHub app actors add [bot] to the login stem, outside repository route syntax.
	return len(login) <= 100 && validComponent(strings.TrimSuffix(login, "[bot]"))
}

func (r *read) pullContext(pull scm.Observation, endpoint route) scm.PullContext {
	var out scm.PullContext
	if pull.Actor != nil && pull.Actor.ID > 0 && validIntakeLogin(pull.Actor.Login) && !strings.Contains(pull.Actor.Login, r.token) {
		out.Author = pull.Actor
	} else {
		out.Gaps = append(out.Gaps, "PR author identity was unavailable.")
	}
	out.Title, out.Gaps = r.intakeText(pull.Title, scm.PullContextTitleBytes, "PR title", out.Gaps)
	out.Body, out.Gaps = r.intakeText(pull.Body, scm.PullContextBodyBytes, "PR description", out.Gaps)

	// Consume one reference at a time. The matching delimiter can precede
	// another directive, so give it back to the next search.
	seen := make(map[int]bool)
	outside, invalidNumber := false, false
	text := out.Body
	if text != "" && len(text) < len(*pull.Body) {
		// Never reinterpret a reference cut off in the middle of its number
		// as a different issue in the same repository.
		text = text[:strings.LastIndexAny(text, " \t\r\n.,;:!?)]")+1]
	}
	for {
		match := issueReference.FindStringSubmatchIndex(text)
		if match == nil {
			break
		}
		value := func(group int) string {
			if start := match[2*group]; start >= 0 {
				return text[start:match[2*group+1]]
			}
			return ""
		}
		owner, name, numberText := value(2)+value(4), value(3)+value(5), value(6)
		text = text[match[13]:]
		if owner != "" && (!strings.EqualFold(owner, endpoint.repo.Owner) || !strings.EqualFold(name, endpoint.repo.Name)) {
			if !outside {
				out.Gaps = append(out.Gaps, "Explicit closing references outside the bound repository were omitted.")
				outside = true
			}
			continue
		}
		number, err := strconv.Atoi(numberText)
		if err != nil {
			if !invalidNumber {
				out.Gaps = append(out.Gaps, "An explicit closing reference had an unsupported issue number.")
				invalidNumber = true
			}
			continue
		}
		if seen[number] {
			continue
		}
		if len(out.Issues) == scm.PullContextIssueLimit {
			out.Gaps = append(out.Gaps, "Explicit closing references exceeded the issue limit.")
			break
		}
		seen[number] = true
		issue := r.intakeIssue(endpoint, number)
		out.Issues = append(out.Issues, issue)
	}
	return out
}

func (r *read) intakeText(value *string, limit int, name string, gaps []string) (string, []string) {
	switch {
	case value == nil || strings.TrimSpace(*value) == "":
		return "", append(gaps, name+" was absent or empty.")
	case strings.Contains(*value, r.token):
		return "", append(gaps, name+" was withheld.")
	case len(*value) > limit:
		for !utf8.RuneStart((*value)[limit]) {
			limit--
		}
		return (*value)[:limit], append(gaps, name+" was truncated.")
	default:
		return *value, gaps
	}
}

func (r *read) intakeIssue(endpoint route, number int) scm.IssueSource {
	const op = "linked issue"
	endpoint.suffix = "/issues/" + strconv.Itoa(number)
	source := scm.IssueSource{Number: number}
	var wire struct {
		ID     int64     `json:"id"`
		Number int       `json:"number"`
		URL    *string   `json:"url"`
		Pull   *struct{} `json:"pull_request"`
		Title  *string   `json:"title"`
		Body   *string   `json:"body"`
	}
	headers, err := r.get(op, endpoint.path(), nil, &wire)
	switch {
	case err != nil:
		var provider *scm.Error
		source.Gap = "Issue context could not be read."
		if errors.As(err, &provider) {
			source.Gap = "Issue context: " + string(provider.Kind) + "."
		}
	case len(headers.Values("Link")) != 0 || wire.ID <= 0 || wire.Number != number ||
		wire.Pull != nil || wire.URL != nil && !r.sameResource(*wire.URL, endpoint):
		source.Gap = "Linked issue identity could not be verified."
	default:
		var gaps []string
		source.ID = wire.ID
		source.Title, gaps = r.intakeText(wire.Title, scm.PullContextTitleBytes, "Issue title", gaps)
		source.Body, gaps = r.intakeText(wire.Body, scm.PullContextIssueBodyBytes, "Issue description", gaps)
		source.Gap = strings.Join(gaps, " ")
	}
	return source
}
