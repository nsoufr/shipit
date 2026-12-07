package config

import (
	"regexp"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
)

// BuildSCM binds a local project to one public GitHub repository and author.
// TokenEnv designates a daemon environment variable and contains no credential.
type BuildSCM struct {
	Repository scm.Repository `json:"repository"`
	BaseBranch string         `json:"base_branch"`
	AuthorID   int64          `json:"author_id"`
	TokenEnv   string         `json:"token_env"`
}

var buildTokenEnv = regexp.MustCompile(`^SHIPIT_BUILD_TOKEN_[A-Z0-9_]{1,64}$`)

func (binding BuildSCM) Valid() bool {
	return binding.Repository.ValidPublicationRepository() && scm.ValidBranch(binding.BaseBranch) &&
		binding.AuthorID > 0 && buildTokenEnv.MatchString(binding.TokenEnv)
}

// BuildBinding reads the optional project-only SCM binding. Onboarding
// settings do not include a credential or its environment reference.
func (cfg Config) BuildBinding(owner project.ID) (BuildSCM, bool) {
	binding := cfg.document.Projects[owner].BuildSCM
	if binding == nil {
		return BuildSCM{}, false
	}
	return *binding, true
}
