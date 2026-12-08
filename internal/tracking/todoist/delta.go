package todoist

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/http"
	"net/url"
	"strings"
)

type delta struct {
	Token    string           `json:"sync_token"`
	Full     *bool            `json:"full_sync"`
	Projects []jsontext.Value `json:"projects"`
	Sections []jsontext.Value `json:"sections"`
	Tasks    []jsontext.Value `json:"items"`
	Notes    []jsontext.Value `json:"notes"`
}

func (c *Client) readSync(ctx context.Context, token, types string, target any) error {
	body := url.Values{"sync_token": {token}, "resource_types": {types}}.Encode()
	data, err := c.request(ctx, http.MethodPost, "sync", "", nil, body)
	if err != nil {
		return err
	}
	if json.Unmarshal(data, target) != nil {
		return ErrProtocol
	}
	return nil
}

// Account proves the provider identity associated with this client.
func (c *Client) Account(ctx context.Context) (ResourceID, error) {
	var result struct {
		User struct {
			ID ResourceID `json:"id"`
		} `json:"user"`
	}
	if err := c.readSync(ctx, "*", `["user"]`, &result); err != nil {
		return "", err
	}
	if !result.User.ID.valid() {
		return "", ErrProtocol
	}
	if c.expectedAccount != "" && result.User.ID != c.expectedAccount {
		return "", errAccount
	}
	return result.User.ID, nil
}

func (c *Client) changes(ctx context.Context, token string) (delta, error) {
	if token == "" {
		token = "*"
	}
	var change delta
	if err := c.readSync(ctx, token, `["projects","sections","items","notes"]`, &change); err != nil {
		return delta{}, err
	}
	if change.Token == "" || change.Token == "*" || len(change.Token) > 4096 ||
		strings.TrimSpace(change.Token) != change.Token || change.Full == nil || token == "*" && !*change.Full ||
		*change.Full && (change.Projects == nil || change.Sections == nil || change.Tasks == nil || change.Notes == nil) {
		return delta{}, ErrProtocol
	}
	return change, nil
}

func (c *Client) currentProject(ctx context.Context, id ResourceID) (Project, error) {
	data, err := c.request(ctx, http.MethodGet, "projects", id, nil, "")
	if err != nil {
		return Project{}, err
	}
	var remote Project
	var lifecycle struct {
		Archive *bool `json:"is_archived"`
		Deleted *bool `json:"is_deleted"`
	}
	if json.Unmarshal(data, &remote) != nil || json.Unmarshal(data, &lifecycle) != nil ||
		lifecycle.Archive == nil || lifecycle.Deleted == nil || remote.ID != id || !remote.valid() {
		return Project{}, ErrProtocol
	}
	return remote, nil
}
