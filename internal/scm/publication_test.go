package scm

import (
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/project"
)

func TestPublicationIntentContract(t *testing.T) {
	repo := Repository{Owner: "the-org", Name: "the-repo", ID: 42}
	report := Publication{
		ID: "operation-001", Kind: PublishReport, Project: project.ID(strings.Repeat("1", 64)),
		Pull: PullRequest{Repository: repo, Number: 2}, PullID: 58,
		Head: PublicationRevision{Repository: repo, Branch: "feature/ação", SHA: strings.Repeat("2", 40)},
		Body: "Reviewed evidence",
	}
	draft := report
	draft.Kind, draft.Pull.Number, draft.PullID, draft.Title = PublishDraft, 0, 0, "Draft evidence"
	draft.Base = PublicationRevision{Repository: repo, Branch: "main", SHA: strings.Repeat("3", 40)}
	review := report
	review.Kind, review.Review = PublishReview, Approve
	for _, p := range []Publication{report, draft, review} {
		if !p.Valid() {
			t.Fatalf("valid %s rejected", p.Kind)
		}
	}
	for _, tc := range []struct {
		name   string
		base   Publication
		change func(*Publication)
	}{
		{"invalid kind", report, func(p *Publication) { p.Kind = "other" }},
		{"invalid project", report, func(p *Publication) { p.Project = "other" }},
		{"no stable repo ID", report, func(p *Publication) { p.Pull.Repository.ID = 0 }},
		{"owner traversal", report, func(p *Publication) { p.Pull.Repository.Owner = ".." }},
		{"invalid UTF-8", report, func(p *Publication) { p.Body = "\xff" }},
		{"oversized body", report, func(p *Publication) { p.Body = strings.Repeat("x", (48<<10)+1) }},
		{"nul body", report, func(p *Publication) { p.Body = "a\x00b" }},
		{"no SHA", report, func(p *Publication) { p.Head.SHA = "" }},
		{"abbreviated SHA", report, func(p *Publication) { p.Head.SHA = "abc" }},
		{"conflicting repo IDs", report, func(p *Publication) { p.Head.Repository.ID++ }},
		{"conflicting repo names", report, func(p *Publication) { p.Head.Repository.Name = "other" }},
		{"no PR number", report, func(p *Publication) { p.Pull.Number = 0 }},
		{"no PR ID", report, func(p *Publication) { p.PullID = 0 }},
		{"title in report", report, func(p *Publication) { p.Title = "irrelevant" }},
		{"base in report", report, func(p *Publication) { p.Base = draft.Base }},
		{"blank report", report, func(p *Publication) { p.Body = " \n" }},
		{"approval in report", report, func(p *Publication) { p.Review = Approve }},
		{"implicit review disposition", review, func(p *Publication) { p.Review = "" }},
		{"unknown review disposition", review, func(p *Publication) { p.Review = "PASS" }},
		{"known PR in draft", draft, func(p *Publication) { p.Pull.Number = 2 }},
		{"known PR ID in draft", draft, func(p *Publication) { p.PullID = 58 }},
		{"approval in draft", draft, func(p *Publication) { p.Review = Approve }},
		{"missing base branch", draft, func(p *Publication) { p.Base.Branch = "" }},
		{"different base repository", draft, func(p *Publication) { p.Base.Repository.ID++ }},
		{"same base and head branch", draft, func(p *Publication) { p.Base.Branch = p.Head.Branch }},
		{"empty title", draft, func(p *Publication) { p.Title = "  " }},
		{"large title", draft, func(p *Publication) { p.Title = strings.Repeat("x", 257) }},
		{"multiline title", draft, func(p *Publication) { p.Title = "line 1\nline 2" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.base
			tc.change(&p)
			if p.Valid() {
				t.Fatalf("invalid subject accepted: %s", tc.name)
			}
		})
	}
	for _, branch := range []string{"", "@", strings.Repeat("b", 256), "\xff", "-topic", "refs/heads/topic", "topic.", "a..b",
		"a@{b", "bad branch", "topic:foo", "topic\\foo", "topic\x7f", "a//b", "/topic", "topic/", "topic/.hidden", "topic.lock"} {
		p := report
		p.Head.Branch = branch
		if p.Valid() {
			t.Fatalf("invalid branch %q accepted", branch)
		}
	}
}
