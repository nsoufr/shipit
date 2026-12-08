package daemon

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/tracking/todoist"
	"golang.org/x/sys/unix"
)

const (
	todoistStatus     = "todoist.status"
	todoistBind       = "todoist.bind"
	todoistSync       = "todoist.sync"
	todoistRetry      = "todoist.retry"
	todoistUnbind     = "todoist.unbind"
	todoistIssues     = "todoist.issues"
	todoistOperations = "todoist.operations"
	todoistResolve    = "todoist.resolve"
	todoistMap        = "todoist.map"
)

type todoistRequest struct {
	Project    project.ID         `json:"project_id"`
	Setup      *todoist.Setup     `json:"setup,omitzero"`
	Generation string             `json:"generation,omitempty"`
	Issue      string             `json:"issue,omitempty"`
	Version    uint64             `json:"version,omitzero"`
	Decision   string             `json:"decision,omitempty"`
	Operation  string             `json:"operation,omitempty"`
	Remote     todoist.ResourceID `json:"remote_id,omitempty"`
}

func (c Client) TodoistStatus(ctx context.Context, owner project.ID) (todoist.SyncStatus, error) {
	return callTodoist(ctx, c, todoistStatus, todoistRequest{Project: owner})
}

func (c Client) BindTodoist(ctx context.Context, owner project.ID, setup todoist.Setup) (todoist.SyncStatus, error) {
	return callTodoist(ctx, c, todoistBind, todoistRequest{Project: owner, Setup: &setup})
}

func (c Client) SyncTodoist(ctx context.Context, owner project.ID, retry bool) (todoist.SyncStatus, error) {
	method := todoistSync
	if retry {
		method = todoistRetry
	}
	return callTodoist(ctx, c, method, todoistRequest{Project: owner})
}

func (c Client) UnbindTodoist(ctx context.Context, owner project.ID, generation string) (todoist.SyncStatus, error) {
	return callTodoist(ctx, c, todoistUnbind, todoistRequest{Project: owner, Generation: generation})
}

type todoistPageRequest struct {
	Project project.ID `json:"project_id"`
	Cursor  string     `json:"cursor,omitempty"`
}

func (c Client) TodoistIssues(ctx context.Context, owner project.ID, cursor string) (todoist.IssuePage, error) {
	return callTracking(ctx, c, todoistIssues, todoistPageRequest{owner, cursor}, func(p todoist.IssuePage) bool {
		return p.Issues != nil
	}, false)
}

func (c Client) TodoistOperations(ctx context.Context, owner project.ID, cursor string) (todoist.OperationPage, error) {
	return callTracking(ctx, c, todoistOperations, todoistPageRequest{owner, cursor}, func(p todoist.OperationPage) bool {
		return p.Operations != nil
	}, false)
}

func (c Client) ResolveTodoist(ctx context.Context, owner project.ID, issue string, version uint64, decision string) (todoist.SyncStatus, error) {
	return callTodoist(ctx, c, todoistResolve, todoistRequest{Project: owner, Issue: issue, Version: version, Decision: decision})
}

func (c Client) MapTodoistCreation(ctx context.Context, owner project.ID, generation, operation string, remote todoist.ResourceID) (todoist.SyncStatus, error) {
	return callTodoist(ctx, c, todoistMap, todoistRequest{Project: owner, Generation: generation, Operation: operation, Remote: remote})
}

func isTodoistMethod(method string) bool {
	switch method {
	case todoistStatus, todoistBind, todoistSync, todoistRetry, todoistUnbind, todoistIssues, todoistOperations, todoistResolve, todoistMap:
		return true
	default:
		return false
	}
}

func callTodoist(ctx context.Context, c Client, method string, p todoistRequest) (todoist.SyncStatus, error) {
	return callTracking(ctx, c, method, p, func(s todoist.SyncStatus) bool {
		return s.Project == p.Project && s.Setup != "" && s.Sync != ""
	}, method != todoistStatus)
}

func dispatchTodoist(ctx context.Context, backend *todoist.Backend, cfg Config, req request) (any, errorCode) {
	switch req.Method {
	case todoistIssues:
		return track(ctx, req.Params, func(p todoistPageRequest) (todoist.IssuePage, error) {
			issues, next, err := backend.Issues(p.Project, p.Cursor)
			return todoist.IssuePage{Issues: issues, Next: next}, err
		})
	case todoistOperations:
		return track(ctx, req.Params, func(p todoistPageRequest) (todoist.OperationPage, error) {
			return backend.Operations(p.Project, p.Cursor)
		})
	}
	return track(ctx, req.Params, func(p todoistRequest) (todoist.SyncStatus, error) {
		if !p.Project.Valid() || (req.Method == todoistBind) != (p.Setup != nil) ||
			(req.Method == todoistUnbind || req.Method == todoistMap) != (p.Generation != "") ||
			(req.Method == todoistMap) != (p.Operation != "" && p.Remote != "") ||
			(req.Method == todoistResolve) != (p.Issue != "" && p.Version != 0 && p.Decision != "") {
			return todoist.SyncStatus{}, tracking.ErrInvalid
		}
		settings, err := config.Load(cfg.ConfigFile)
		if err != nil {
			return todoist.SyncStatus{}, err
		}
		switch req.Method {
		case todoistBind:
			err = backend.Bind(p.Project, *p.Setup)
		case todoistSync, todoistRetry:
			err = backend.Request(p.Project, req.Method == todoistRetry)
		case todoistUnbind:
			err = backend.Unbind(p.Project, p.Generation)
		case todoistResolve:
			err = backend.Resolve(p.Project, p.Issue, p.Version, p.Decision)
		case todoistMap:
			err = backend.MapCreation(p.Project, p.Generation, p.Operation, p.Remote)
		}
		if err != nil {
			return todoist.SyncStatus{}, err
		}
		selection, _ := settings.Project(p.Project)
		status, err := backend.Status(p.Project, string(selection.Backend))
		if err == nil {
			selection.Backend = config.Backend(status.Effective)
			status.Settings = &selection
		}
		return status, err
	})
}

// Read a separate fixture credential for a loopback origin, so configuring a
// fixture never redirects a live Todoist token.
func todoistClient(configFile, origin string) (*todoist.Client, error) {
	dir := filepath.Dir(configFile)
	if !validPath(dir) || ownedDirectory(dir, false, false) != nil {
		return nil, todoist.ErrCredential
	}
	name := "todoist.token"
	if origin != "" {
		name = "todoist-fixture.token"
	}
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, todoist.ErrCredential
	}
	defer unix.Close(dirFD)
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, todoist.ErrCredential
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !owned(info) {
		return nil, todoist.ErrCredential
	}
	const maxToken = 4096
	secret, err := io.ReadAll(io.LimitReader(file, maxToken+1))
	if err != nil || len(secret) > maxToken {
		return nil, todoist.ErrCredential
	}
	client, err := todoist.NewClient(strings.TrimRight(string(secret), "\r\n"), origin)
	if err != nil {
		return nil, todoist.ErrCredential
	}
	return client, nil
}

func loopTodoist(ctx context.Context, backend *todoist.Backend) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var cursor string
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var err error
			cursor, err = backend.Sweep(ctx, cursor)
			if err != nil && ctx.Err() == nil {
				log.Print("shipit: Todoist reconciliation could not commit")
			}
		}
	}
}
