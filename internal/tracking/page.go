package tracking

import (
	"strconv"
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
	Cursor string `json:"cursor"`
	Limit  int    `json:"limit"`
}

// EffectiveLimit applies the default and checks the requested page size.
func (r PageRequest) EffectiveLimit() (int, error) {
	if r.Limit < 0 || r.Limit > MaxPageSize {
		return 0, ErrInvalid
	}
	if r.Limit == 0 {
		return DefaultPageSize, nil
	}
	return r.Limit, nil
}

// Page has a continuation cursor only when more records follow. Local lists
// use ascending IDs or version numbers and read current records.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
}

func (l *Local) ListProjects(request PageRequest) (Page[Project], error) {
	return list(l.db, projectNamespace, request, func(key string) bool { return project.ID(key).Valid() }, decodeProject)
}

func (l *Local) ListTasks(owner project.ID, request PageRequest) (Page[Task], error) {
	if _, err := l.GetProject(owner); err != nil {
		return Page[Task]{}, err
	}
	var page Page[Task]
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		page, err = list(view, taskNamespace(owner), request, validID, func(namespace, key string, raw []byte) (Task, error) {
			task, err := decodeTask(namespace, key, raw)
			if err != nil {
				return task, err
			}
			if err := validateSplitPublication(view, owner, task.ID, task); err != nil {
				return task, err
			}
			task.Delivery, err = inspectDelivery(view, task)
			return task, err
		})
		return err
	})
	return page, err
}

type recordScanner interface {
	Scan(namespace, after string, limit int) ([]store.Record, error)
}

func list[T any](db recordScanner, namespace string, request PageRequest, validID func(string) bool,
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
	limit, err := request.EffectiveLimit()
	if err != nil {
		return "", 0, err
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

// listCommittedVersions reads a bounded page from immutable sequence rows.
func listCommittedVersions[T any](db *store.Store, namespace string, head uint64, request PageRequest,
	decode func(string, string, []byte) (T, error)) (Page[T], error) {
	after, limit, err := pageBounds(namespace, request, validVersionKey)
	if err != nil {
		return Page[T]{}, err
	}
	revision, _ := strconv.ParseUint(after, 16, 64)
	if revision >= head {
		return Page[T]{Items: []T{}}, nil
	}
	// Commits publish the head and its row together. Later appends leave
	// the rows at or below the observed head immutable.
	count := limit
	if remaining := head - revision; remaining <= MaxPageSize {
		count = min(limit, int(remaining))
	}
	rows, err := db.Scan(namespace, after, count)
	if err != nil {
		return Page[T]{}, err
	}
	if len(rows) != count {
		return Page[T]{}, store.ErrCorrupt
	}
	page := Page[T]{Items: make([]T, 0, count)}
	for _, row := range rows {
		revision++
		if row.Key != versionKey(revision) {
			return Page[T]{}, store.ErrCorrupt
		}
		record, err := decode(namespace, row.Key, row.Value)
		if err != nil {
			return Page[T]{}, err
		}
		page.Items = append(page.Items, record)
	}
	if revision < head {
		page.NextCursor = namespace + ":" + versionKey(revision)
	}
	return page, nil
}
