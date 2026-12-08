package scm

import "unicode/utf8"

const (
	PullContextTitleBytes     = 256
	PullContextBodyBytes      = 2048
	PullContextIssueBodyBytes = 768
	PullContextIssueLimit     = 4
)

// PullContext is bounded requirements evidence from a provider. An empty Gaps
// list says nothing about the sufficiency of the available requirements.
type PullContext struct {
	Author *Actor        `json:"author,omitempty"`
	Title  string        `json:"title"`
	Body   string        `json:"body"`
	Issues []IssueSource `json:"issues,omitempty"`
	Gaps   []string      `json:"gaps,omitempty"`
}

type IssueSource struct {
	Number int    `json:"number"`
	ID     int64  `json:"id,omitempty"`
	Title  string `json:"title,omitempty"`
	Body   string `json:"body,omitempty"`
	Gap    string `json:"gap,omitempty"`
}

// Valid limits snapshot text independently of API response and CLI frame sizes.
func (c PullContext) Valid() bool {
	if !boundedContextText(c.Title, PullContextTitleBytes) || !boundedContextText(c.Body, PullContextBodyBytes) ||
		len(c.Issues) > PullContextIssueLimit || len(c.Gaps) > 6 ||
		c.Author != nil && (c.Author.ID <= 0 || c.Author.Login == "" || !boundedContextText(c.Author.Login, 100)) {
		return false
	}
	for _, gap := range c.Gaps {
		if gap == "" || !boundedContextText(gap, 256) {
			return false
		}
	}
	seen := make(map[int]bool)
	for _, issue := range c.Issues {
		if issue.Number <= 0 || issue.ID < 0 || seen[issue.Number] ||
			issue.ID == 0 && (issue.Title != "" || issue.Body != "" || issue.Gap == "") ||
			!boundedContextText(issue.Title, PullContextTitleBytes) || !boundedContextText(issue.Body, PullContextIssueBodyBytes) ||
			!boundedContextText(issue.Gap, 256) {
			return false
		}
		seen[issue.Number] = true
	}
	return true
}

func boundedContextText(text string, limit int) bool {
	return len(text) <= limit && utf8.ValidString(text)
}
