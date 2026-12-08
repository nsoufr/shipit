package todoist

import (
	json "encoding/json/v2"
	"regexp"

	"github.com/contribyard/shipit/internal/tracking"
)

type OperationID string
type TempID string

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type resourceKind string

const (
	projectKind resourceKind = "project"
	sectionKind resourceKind = "section"
	taskKind    resourceKind = "task"
	commentKind resourceKind = "comment"
)

// Ref is a confirmed resource ID or an explicit same-batch temporary reference.
type Ref struct {
	id   ResourceID
	temp TempID
}

func Existing(id ResourceID) Ref { return Ref{id: id} }
func Temporary(id TempID) Ref    { return Ref{temp: id} }

func (r Ref) value() string { return string(r.id) + string(r.temp) }
func (r Ref) valid() bool   { return r.id.valid() || uuid.MatchString(string(r.temp)) }

type reference struct {
	kind resourceKind
	ref  Ref
}

type commandWire struct {
	Type   string      `json:"type"`
	UUID   OperationID `json:"uuid"`
	TempID TempID      `json:"temp_id,omitempty"`
	Args   any         `json:"args"`
}

// Command owns its serialized arguments at construction. Callers assign a
// fresh UUID to each new intent and preserve these exact bytes for any retry.
type Command struct {
	kind       string
	wire       string
	uuid       OperationID
	temp       TempID
	creates    resourceKind
	references []reference
}

func (c Command) UUID() OperationID { return c.uuid }
func (c Command) TempID() TempID    { return c.temp }

func (c Command) MarshalJSON() ([]byte, error) {
	if c.wire == "" {
		return nil, ErrInvalid
	}
	return []byte(c.wire), nil
}

func command(kind string, id OperationID, temp TempID, creates resourceKind, args any, refs ...reference) (Command, error) {
	if !uuid.MatchString(string(id)) || (creates != "" && !uuid.MatchString(string(temp))) {
		return Command{}, ErrInvalid
	}
	refs = append([]reference(nil), refs...)
	for _, target := range refs {
		if !target.ref.valid() {
			return Command{}, ErrInvalid
		}
	}
	wire, err := json.Marshal(commandWire{Type: kind, UUID: id, TempID: temp, Args: args})
	if err != nil {
		return Command{}, ErrInvalid
	}
	return Command{kind: kind, wire: string(wire), uuid: id, temp: temp, creates: creates, references: refs}, nil
}

type ProjectFields struct {
	Name string `json:"name"`
	// Todoist accepts a description only for teams. This adapter creates and
	// updates internal tracking projects without team-specific operations.
	Description *string `json:"-"`
}

type nameArgs struct {
	ID        string `json:"id,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
	Name      string `json:"name"`
}

func AddProject(id OperationID, temp TempID, fields ProjectFields) (Command, error) {
	return projectCommand("project_add", id, temp, projectKind, Ref{}, fields)
}

func UpdateProject(id OperationID, project Ref, fields ProjectFields) (Command, error) {
	return projectCommand("project_update", id, "", "", project, fields)
}

func projectCommand(kind string, id OperationID, temp TempID, creates resourceKind, project Ref, fields ProjectFields) (Command, error) {
	if fields.Description != nil {
		return Command{}, ErrUnsupported
	}
	if fields.Name == "" {
		return Command{}, ErrInvalid
	}
	args := nameArgs{ID: project.value(), Name: fields.Name}
	if creates != "" {
		return command(kind, id, temp, creates, args)
	}
	return command(kind, id, temp, "", args, reference{projectKind, project})
}

func AddSection(id OperationID, temp TempID, project Ref, name string) (Command, error) {
	if name == "" {
		return Command{}, ErrInvalid
	}
	return command("section_add", id, temp, sectionKind,
		nameArgs{ProjectID: project.value(), Name: name}, reference{projectKind, project})
}

func UpdateSection(id OperationID, section Ref, name string) (Command, error) {
	if name == "" {
		return Command{}, ErrInvalid
	}
	return command("section_update", id, "", "",
		nameArgs{ID: section.value(), Name: name}, reference{sectionKind, section})
}

// Location describes a task's placement. AddTask requires a project and allows
// either a section or a parent. MoveTask requires exactly one destination.
type Location struct {
	Project Ref
	Section Ref
	Parent  Ref
}

type locationArgs struct {
	ProjectID string `json:"project_id,omitempty"`
	SectionID string `json:"section_id,omitempty"`
	ParentID  string `json:"parent_id,omitempty"`
}

func (l Location) args() locationArgs {
	return locationArgs{l.Project.value(), l.Section.value(), l.Parent.value()}
}

func (l Location) references() []reference {
	all := []reference{{projectKind, l.Project}, {sectionKind, l.Section}, {taskKind, l.Parent}}
	var present []reference
	for _, target := range all {
		if target.ref != (Ref{}) {
			present = append(present, target)
		}
	}
	return present
}

// TaskFields are independent of workflow placement. Nil preserves an update
// field. A provided empty label slice sends [] and clears the list.
type TaskFields struct {
	Content     *string
	Description *string
	Priority    *tracking.Priority
	Labels      *[]string
}

type taskArgs struct {
	locationArgs
	ID              string    `json:"id,omitempty"`
	Content         *string   `json:"content,omitzero"`
	Description     *string   `json:"description,omitzero"`
	Priority        int       `json:"priority,omitzero"`
	Labels          *[]string `json:"labels,omitzero"`
	AutoParseLabels *bool     `json:"auto_parse_labels,omitzero"`
}

func (fields TaskFields) args() (taskArgs, error) {
	args := taskArgs{Content: fields.Content, Description: fields.Description, Labels: fields.Labels}
	if fields.Content != nil && *fields.Content == "" {
		return taskArgs{}, ErrInvalid
	}
	if fields.Priority != nil {
		if *fields.Priority < tracking.P1 || *fields.Priority > tracking.P4 {
			return taskArgs{}, ErrInvalid
		}
		args.Priority = 5 - int(*fields.Priority)
	}
	return args, nil
}

func AddTask(id OperationID, temp TempID, location Location, fields TaskFields) (Command, error) {
	args, err := fields.args()
	if err != nil || args.Content == nil || !location.Project.valid() ||
		(location.Section != (Ref{}) && location.Parent != (Ref{})) {
		return Command{}, ErrInvalid
	}
	args.locationArgs = location.args()
	parseLabels := false
	args.AutoParseLabels = &parseLabels
	return command("item_add", id, temp, taskKind, args, location.references()...)
}

func UpdateTask(id OperationID, task Ref, fields TaskFields) (Command, error) {
	args, err := fields.args()
	if err != nil || fields == (TaskFields{}) {
		return Command{}, ErrInvalid
	}
	args.ID = task.value()
	return command("item_update", id, "", "", args, reference{taskKind, task})
}

func MoveTask(id OperationID, task Ref, location Location) (Command, error) {
	refs := location.references()
	if len(refs) != 1 || (location.Parent != (Ref{}) && location.Parent == task) {
		return Command{}, ErrInvalid
	}
	args := struct {
		locationArgs
		ID string `json:"id"`
	}{location.args(), task.value()}
	return command("item_move", id, "", "", args, append(refs, reference{taskKind, task})...)
}

// CommentTarget selects the single resource to receive a comment.
type CommentTarget struct {
	Task    Ref
	Project Ref
}

func AddComment(id OperationID, temp TempID, target CommentTarget, content string) (Command, error) {
	if content == "" || (target.Task == (Ref{})) == (target.Project == (Ref{})) {
		return Command{}, ErrInvalid
	}
	args := struct {
		ItemID    string `json:"item_id,omitempty"`
		ProjectID string `json:"project_id,omitempty"`
		Content   string `json:"content"`
	}{target.Task.value(), target.Project.value(), content}
	ref := reference{taskKind, target.Task}
	if target.Project != (Ref{}) {
		ref = reference{projectKind, target.Project}
	}
	return command("note_add", id, temp, commentKind, args, ref)
}
