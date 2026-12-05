package tracking

import (
	"strings"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	DefaultPageSize = 50
	MaxPageSize     = 100
)

// PageRequest starts at the beginning when Cursor is empty. Limit zero uses
// DefaultPageSize. An issued cursor can be reused with another valid limit
// in the collection that issued it.
type PageRequest struct {
	Cursor string
	Limit  int
}

// Page has a continuation cursor only when more records follow. Local lists
// use ascending IDs or version numbers and read current records.
type Page[T any] struct {
	Items      []T
	NextCursor string
}

func (l *Local) ListProjects(request PageRequest) (Page[Project], error) {
	return list(l.db, projectNamespace, request, func(key string) bool { return project.ID(key).Valid() }, decodeProject)
}

func (l *Local) ListTasks(owner project.ID, request PageRequest) (Page[Task], error) {
	if _, err := l.GetProject(owner); err != nil {
		return Page[Task]{}, err
	}
	return list(l.db, taskNamespace(owner), request, validID, decodeTask)
}

func list[T any](db *store.Store, namespace string, request PageRequest, validID func(string) bool,
	decode func(string, string, []byte) (T, error)) (Page[T], error) {
	after, limit, err := pageBounds(namespace, request, validID)
	if err != nil {
		return Page[T]{}, err
	}
	records, err := db.Scan(namespace, after, limit+1)
	if err != nil {
		return Page[T]{}, err
	}
	next := ""
	if len(records) > limit {
		next = namespace + ":" + records[limit-1].Key
		records = records[:limit]
	}
	page := Page[T]{Items: make([]T, 0, len(records)), NextCursor: next}
	for _, row := range records {
		item, err := decode(namespace, row.Key, row.Value)
		if err != nil {
			return Page[T]{}, err
		}
		page.Items = append(page.Items, item)
	}
	return page, nil
}

func pageBounds(namespace string, request PageRequest, validKey func(string) bool) (string, int, error) {
	limit := request.Limit
	if limit == 0 {
		limit = DefaultPageSize
	}
	if limit < 0 || limit > MaxPageSize {
		return "", 0, ErrInvalid
	}
	if request.Cursor == "" {
		return "", limit, nil
	}
	scope, key, found := strings.Cut(request.Cursor, ":")
	if !found || scope != namespace || !validKey(key) {
		return "", 0, ErrInvalid
	}
	return key, limit, nil
}
