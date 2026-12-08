package todoist

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/url"

	"github.com/contribyard/shipit/internal/tracking"
)

// Project, Section, Task and Comment are provider observations. Their
// identifiers and metadata are separate from local tracking records.
type Project struct {
	ID          ResourceID `json:"id"`
	ParentID    ResourceID `json:"parent_id"`
	Name        string     `json:"name"`
	Description *string    `json:"description"`
	CreatorID   ResourceID `json:"creator_uid"`
	CreatedAt   *string    `json:"created_at"`
	UpdatedAt   *string    `json:"updated_at"`
	Archived    bool       `json:"is_archived"`
	Deleted     bool       `json:"is_deleted"`
}

func (p Project) identity() ResourceID { return p.ID }
func (p Project) valid() bool          { return p.ID.valid() && optionalID(p.ParentID) && p.Name != "" }

type Section struct {
	ID          ResourceID `json:"id"`
	ProjectID   ResourceID `json:"project_id"`
	OwnerID     ResourceID `json:"user_id"`
	Name        string     `json:"name"`
	Description *string    `json:"description"`
	AddedAt     *string    `json:"added_at"`
	UpdatedAt   *string    `json:"updated_at"`
	Archived    bool       `json:"is_archived"`
	Deleted     bool       `json:"is_deleted"`
}

func (s Section) identity() ResourceID { return s.ID }
func (s Section) valid() bool          { return s.ID.valid() && s.ProjectID.valid() && s.Name != "" }

type Task struct {
	ID          ResourceID `json:"id"`
	ProjectID   ResourceID `json:"project_id"`
	SectionID   ResourceID `json:"section_id"`
	ParentID    ResourceID `json:"parent_id"`
	Content     string     `json:"content"`
	Description string     `json:"description"`
	Labels      []string   `json:"labels"`
	Priority    int        `json:"priority"`
	Checked     *bool      `json:"checked"`
	Deleted     bool       `json:"is_deleted"`
	OwnerID     ResourceID `json:"user_id"`
	AddedBy     ResourceID `json:"added_by_uid"`
	AddedAt     *string    `json:"added_at"`
	UpdatedAt   *string    `json:"updated_at"`
	CompletedAt *string    `json:"completed_at"`
	CompletedBy ResourceID `json:"completed_by_uid"`
}

// UnmarshalJSON requires the fields whose omission could conceal placement or
// replace the original description with an invented empty value.
func (t *Task) UnmarshalJSON(data []byte) error {
	type taskData Task
	var decoded taskData
	wire := struct {
		*taskData
		Parent      jsontext.Value `json:"parent_id"`
		Section     jsontext.Value `json:"section_id"`
		Description *string        `json:"description"`
		Deleted     *bool          `json:"is_deleted"`
	}{taskData: &decoded}
	if json.Unmarshal(data, &wire) != nil || wire.Description == nil || wire.Deleted == nil ||
		json.Unmarshal(wire.Parent, &decoded.ParentID) != nil ||
		json.Unmarshal(wire.Section, &decoded.SectionID) != nil {
		return ErrProtocol
	}
	decoded.Description, decoded.Deleted = *wire.Description, *wire.Deleted
	*t = Task(decoded)
	return nil
}

func (t Task) identity() ResourceID { return t.ID }
func (t Task) valid() bool {
	return t.ID.valid() && t.ProjectID.valid() && optionalID(t.SectionID) &&
		optionalID(t.ParentID) && t.Content != "" && t.Priority >= 1 && t.Priority <= 4 &&
		t.Checked != nil && t.Labels != nil
}

func optionalID(id ResourceID) bool { return id == "" || id.valid() }

// TrackingPriority maps the observed Todoist priority to Shipit's P1–P4.
func (t Task) TrackingPriority() (tracking.Priority, error) {
	if t.Priority < 1 || t.Priority > 4 {
		return 0, ErrInvalid
	}
	return tracking.Priority(5 - t.Priority), nil
}

// CommentScope identifies a single task or project. ListComments records this
// scope on each comment. GetComment returns an unscoped provider observation.
type CommentScope struct {
	TaskID    ResourceID
	ProjectID ResourceID
}

type Comment struct {
	ID         ResourceID     `json:"id"`
	Content    *string        `json:"content"`
	PostedBy   ResourceID     `json:"posted_uid"`
	PostedAt   *string        `json:"posted_at"`
	Attachment jsontext.Value `json:"file_attachment"`
	Deleted    bool           `json:"is_deleted"`
	Scope      CommentScope   `json:"-"`
}

func (c Comment) identity() ResourceID { return c.ID }
func (c Comment) valid() bool          { return c.ID.valid() }

// Provenance records the original provider identity and author separately
// from local comment IDs and local recorded_at timestamps.
func (c Comment) Provenance() tracking.Provenance {
	return tracking.Provenance{Source: tracking.SourceExternal, Author: string(c.PostedBy), Reference: "todoist:comment:" + string(c.ID)}
}

func (c *Client) GetProject(ctx context.Context, id ResourceID) (Project, error) {
	return fetch[Project](ctx, c, "projects", id)
}

func (c *Client) ListProjects(ctx context.Context) ([]Project, error) {
	return list(ctx, c, "projects", make(url.Values), func(Project) bool { return true })
}

func (c *Client) GetTask(ctx context.Context, id ResourceID) (Task, error) {
	return fetch[Task](ctx, c, "tasks", id)
}

func (c *Client) ListTasks(ctx context.Context, project ResourceID) ([]Task, error) {
	if !project.valid() {
		return nil, ErrInvalid
	}
	return list(ctx, c, "tasks", projectQuery(project), func(task Task) bool { return task.ProjectID == project })
}

func (c *Client) GetSection(ctx context.Context, id ResourceID) (Section, error) {
	return fetch[Section](ctx, c, "sections", id)
}

func (c *Client) ListSections(ctx context.Context, project ResourceID) ([]Section, error) {
	if !project.valid() {
		return nil, ErrInvalid
	}
	return list(ctx, c, "sections", projectQuery(project), func(section Section) bool { return section.ProjectID == project })
}

func projectQuery(project ResourceID) url.Values {
	return url.Values{"project_id": {string(project)}}
}

func (c *Client) GetComment(ctx context.Context, id ResourceID) (Comment, error) {
	return fetch[Comment](ctx, c, "comments", id)
}

func (c *Client) ListComments(ctx context.Context, scope CommentScope) ([]Comment, error) {
	var query url.Values
	switch {
	case scope.TaskID.valid() && scope.ProjectID == "":
		query = url.Values{"task_id": {string(scope.TaskID)}}
	case scope.ProjectID.valid() && scope.TaskID == "":
		query = projectQuery(scope.ProjectID)
	default:
		return nil, ErrInvalid
	}
	result, err := list(ctx, c, "comments", query, func(Comment) bool { return true })
	for i := range result {
		result[i].Scope = scope
	}
	return result, err
}
