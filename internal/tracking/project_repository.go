package tracking

import (
	"errors"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const projectRepositoryNamespace = "project.repositories"

// ProjectRepository is the local runner's canonical Git source reference.
type ProjectRepository struct {
	ProjectID project.ID `json:"project_id"`
	CommonDir string     `json:"common_dir"`
}

func (r ProjectRepository) Valid() bool {
	return (project.Identity{ID: r.ProjectID, CommonDir: r.CommonDir}).ValidReference()
}

// GetProjectRepository reads the saved source identity even if the repository
// is unavailable. Callers must verify the source before using it.
func (l *Local) GetProjectRepository(owner project.ID) (ProjectRepository, error) {
	if _, err := l.GetProject(owner); err != nil {
		return ProjectRepository{}, err
	}
	repository, _, err := read(l.db, projectRepositoryNamespace, string(owner), decodeProjectRepository)
	return repository, err
}

// EnsureProjectRepository binds a present, verified Git source once. A project
// created before onboarding can acquire its source through the same operation.
func (l *Local) EnsureProjectRepository(identity project.Identity) (ProjectRepository, error) {
	if !identity.ValidReference() || !identity.VerifyCommonDir() {
		return ProjectRepository{}, ErrInvalid
	}
	_, projectRow, err := l.readProject(identity.ID)
	if err != nil {
		return ProjectRepository{}, err
	}
	key := string(identity.ID)
	current, _, err := read(l.db, projectRepositoryNamespace, key, decodeProjectRepository)
	if !errors.Is(err, ErrNotFound) {
		return current, err
	}
	repository := ProjectRepository{ProjectID: identity.ID, CommonDir: identity.CommonDir}
	event := AuditEvent{Kind: "project.repository_bound", ProjectID: identity.ID, At: l.now().UTC()}
	err = commitTracking(l.db,
		[]store.Condition{
			{Namespace: projectNamespace, Key: key, Expected: projectRow},
			{Namespace: projectRepositoryNamespace, Key: key},
		},
		[]store.Change{{Namespace: projectRepositoryNamespace, Key: key, Value: []byte(repository.CommonDir)}}, event)
	if errors.Is(err, ErrConflict) {
		return l.GetProjectRepository(identity.ID)
	}
	if err != nil {
		return ProjectRepository{}, err
	}
	return repository, nil
}

func decodeProjectRepository(_ string, key string, data []byte) (ProjectRepository, error) {
	repository := ProjectRepository{ProjectID: project.ID(key), CommonDir: string(data)}
	if !repository.Valid() {
		return ProjectRepository{}, store.ErrCorrupt
	}
	return repository, nil
}
