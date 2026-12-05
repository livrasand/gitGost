// Package codeberg wires the shared Gitea/Forgejo client to codeberg.org.
//
// Codeberg runs Forgejo, whose API is compatible with Gitea, so the
// implementation lives in internal/provider/gitea.
package codeberg

import (
	"github.com/livrasand/gitGost/internal/provider/gitea"
)

// CodebergProvider is kept as a distinct type so existing wiring keeps
// working while sharing one implementation with the Gitea provider.
type CodebergProvider struct {
	*gitea.Client
}

func New() *CodebergProvider {
	return &CodebergProvider{
		Client: gitea.NewFor("Codeberg", "codeberg.org", "https://codeberg.org/api/v1", "CODEBERG_TOKEN"),
	}
}

// ExtractPRNumber returns the pull request number encoded in a Codeberg URL.
func ExtractPRNumber(mrURL string) int {
	return gitea.ParsePRNumber(mrURL)
}
