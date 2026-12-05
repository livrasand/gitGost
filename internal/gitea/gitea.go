// Package gitea resolves the Gitea/Forgejo instance gitGost should talk to.
//
// Gitea is self-hosted, so unlike GitHub, GitLab or Codeberg there is no
// canonical public host. Operators point gitGost at their instance with
// GITEA_URL and authenticate with GITEA_TOKEN.
package gitea

import (
	"net/url"
	"os"
	"strings"
)

const (
	defaultBaseURL = "https://gitea.com"
	TokenEnvVar    = "GITEA_TOKEN"
	URLEnvVar      = "GITEA_URL"
)

// BaseURL returns the configured instance root, without a trailing slash.
// It falls back to the public gitea.com instance when GITEA_URL is not set.
func BaseURL() string {
	raw := strings.TrimSpace(os.Getenv(URLEnvVar))
	if raw == "" {
		raw = defaultBaseURL
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	return strings.TrimRight(raw, "/")
}

// APIBase returns the root of the Gitea v1 API.
func APIBase() string {
	return BaseURL() + "/api/v1"
}

// Host returns the host (including port) of the configured instance.
func Host() string {
	u, err := url.Parse(BaseURL())
	if err != nil || u.Host == "" {
		return "gitea.com"
	}
	return u.Host
}

// Token returns the configured service-account token, if any.
func Token() string {
	return strings.TrimSpace(os.Getenv(TokenEnvVar))
}
