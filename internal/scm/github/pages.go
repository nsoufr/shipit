package github

import (
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/contribyard/shipit/internal/scm"
)

const (
	pageSize = 100
	maxPages = 10
)

var linkRelation = regexp.MustCompile(`^<([^<>]+)>;\s*rel="(first|prev|next|last)"$`)

type route struct {
	prefix        string
	repo          scm.Repository
	suffix        string
	branchSegment string
}

func (r route) path() string {
	return r.prefix + "/repos/" + r.repo.Owner + "/" + r.repo.Name + r.suffix
}

func (r route) matches(value string) bool {
	named := r.prefix + "/repos/"
	if middle, ok := strings.CutPrefix(value, named); ok {
		if name, ok := strings.CutSuffix(middle, r.suffix); ok {
			return strings.EqualFold(name, r.repo.Owner+"/"+r.repo.Name)
		}
	}
	return r.repo.ID > 0 && value == r.prefix+"/repositories/"+strconv.FormatInt(r.repo.ID, 10)+r.suffix
}

func (r *read) trustedURL(u *url.URL, endpoint route) bool {
	api := r.client.endpoint
	return u.Scheme == api.Scheme && strings.EqualFold(u.Host, api.Host) &&
		u.User == nil && u.Opaque == "" && u.Fragment == "" && endpoint.matches(u.Path) &&
		(u.RawPath == "" || endpoint.branchSegment != "" && u.RawPath == endpoint.escapedBranchPath(u.Path))
}

// nextPage validates pagination instructions without issuing requests to the
// supplied URL. A validated link only authorizes incrementing the generated page.
func (r *read) nextPage(headers http.Header, endpoint route, query url.Values, number int) (bool, bool) {
	next := false
	last := 0
	for _, header := range headers.Values("Link") {
		for _, part := range strings.Split(header, ",") {
			match := linkRelation.FindStringSubmatch(strings.TrimSpace(part))
			if match == nil {
				return false, false
			}
			if match[2] != "next" && match[2] != "last" {
				continue
			}
			ref, err := url.Parse(match[1])
			if err != nil || strings.Contains(match[1], "#") {
				return false, false
			}
			current := r.client.endpoint
			current.Path = endpoint.path()
			u := current.ResolveReference(ref)
			q, err := url.ParseQuery(u.RawQuery)
			if !r.trustedURL(u, endpoint) || err != nil {
				return false, false
			}
			if match[2] == "next" {
				if next || q.Encode() != query.Encode() {
					return false, false
				}
				next = true
				continue
			}
			page, err := strconv.Atoi(q.Get("page"))
			if last != 0 || err != nil || len(q["page"]) != 1 || page < number {
				return false, false
			}
			last = page
		}
	}
	return next, last == 0 || next == (last > number)
}

type page[T any] struct {
	items []T
	total *int
	link  http.Header
}

func collect[T any](r *read, op string, endpoint route, query url.Values,
	fetch func(url.Values) (page[T], error), id func(T) int64,
) (scm.Listing[T], error) {
	var result scm.Listing[T]
	ids := make(map[int64]struct{})
	var total *int
	query.Set("per_page", strconv.Itoa(pageSize))
	for number := 1; number <= maxPages; number++ {
		query.Set("page", strconv.Itoa(number))
		current, err := fetch(query)
		if err != nil {
			return result, err
		}
		if current.items == nil || len(current.items) > pageSize {
			return result, failure(scm.Protocol, op)
		}
		if number == 1 {
			total = current.total
		}
		if total != nil && (*current.total != *total || len(result.Items)+len(current.items) > *total) {
			return result, failure(scm.Incoherent, op)
		}
		for _, item := range current.items {
			key := id(item)
			if _, exists := ids[key]; exists {
				return result, failure(scm.Incoherent, op)
			}
			ids[key] = struct{}{}
			result.Items = append(result.Items, item)
		}
		query.Set("page", strconv.Itoa(number+1))
		next, ok := r.nextPage(current.link, endpoint, query, number)
		if !ok {
			return result, failure(scm.Protocol, op)
		}
		if !next {
			if total != nil && len(result.Items) != *total {
				return result, failure(scm.Incoherent, op)
			}
			result.Complete = true
			return result, nil
		}
		if len(current.items) == 0 || (total != nil && len(result.Items) == *total) {
			return result, failure(scm.Incoherent, op)
		}
	}
	return result, failure(scm.Limit, op)
}
