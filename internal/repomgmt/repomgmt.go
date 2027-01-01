// Package repomgmt creates, edits and deletes public repositories on forges
// through service accounts operated by gitGost. Only forges whose terms allow
// this are implemented; see docs/LEGAL.md section 11.3.
package repomgmt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	ErrInvalidName        = errors.New("repository name must be 1-100 letters, digits, '.', '-' or '_'")
	ErrInvalidDescription = errors.New("description must be at most 350 characters")
	ErrInvalidLicense     = errors.New("license must be one of the approved free and open source licenses")
	ErrRepoExists         = errors.New("a repository with this name already exists")
	ErrForgeFailed        = errors.New("the forge rejected the request")
	ErrNotConfigured      = errors.New("forge is not configured")
)

// MaxDescriptionLength is the maximum description length in characters.
const MaxDescriptionLength = 350

// AllowedLicenses are the only licenses a public repository may declare. They
// are free and open source licenses; Creative Commons NC and ND variants are
// excluded (docs/LEGAL.md section 11.2).
var AllowedLicenses = []string{
	"MIT", "Apache-2.0", "GPL-3.0", "AGPL-3.0", "LGPL-3.0", "MPL-2.0",
	"BSD-3-Clause", "BSD-2-Clause", "ISC", "Unlicense", "CC0-1.0",
}

var nameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// Spec describes a repository to create.
type Spec struct {
	Name        string
	Description string
	License     string
}

// Patch changes name and/or description. A nil field is left unchanged.
type Patch struct {
	Name        *string
	Description *string
}

// Forge is the subset of forge operations gitGost needs for public repositories.
type Forge interface {
	Name() string
	Create(ctx context.Context, s Spec) (owner, repo string, err error)
	Update(ctx context.Context, owner, repo string, p Patch) (newRepo string, err error)
	Delete(ctx context.Context, owner, repo string) error
	// GitURL returns the HTTPS clone URL of a repository held by this forge.
	GitURL(owner, repo string) string
	// Token returns the service-account token used for git operations.
	Token() string
}

// ValidateName checks a repository name against the portable subset of forge rules.
func ValidateName(name string) error {
	if !nameRE.MatchString(name) || name == "." || name == ".." {
		return ErrInvalidName
	}
	return nil
}

// IsAllowedLicense reports whether spdx is on the approved list.
func IsAllowedLicense(spdx string) bool {
	for _, l := range AllowedLicenses {
		if l == spdx {
			return true
		}
	}
	return false
}

// ValidateSpec checks a full create request.
func ValidateSpec(s Spec) error {
	if err := ValidateName(s.Name); err != nil {
		return err
	}
	if len([]rune(s.Description)) > MaxDescriptionLength {
		return ErrInvalidDescription
	}
	if !IsAllowedLicense(s.License) {
		return ErrInvalidLicense
	}
	return nil
}

type restForge struct {
	name         string
	baseURL      string
	webBase      string
	token        string
	authPrefix   string
	licenseField string
	licenseValue func(string) string
	client       *http.Client
}

// NewGitHub returns a GitHub forge operated by the service account owning token.
func NewGitHub(token string) Forge {
	return &restForge{
		name:         "github",
		baseURL:      "https://api.github.com",
		webBase:      "https://github.com",
		token:        strings.TrimSpace(token),
		authPrefix:   "Bearer ",
		licenseField: "license_template",
		licenseValue: strings.ToLower,
		client:       &http.Client{Timeout: 15 * time.Second},
	}
}

// NewCodeberg returns a Codeberg (Forgejo) forge operated by the service account owning token.
func NewCodeberg(token string) Forge {
	return &restForge{
		name:         "codeberg",
		baseURL:      "https://codeberg.org/api/v1",
		webBase:      "https://codeberg.org",
		token:        strings.TrimSpace(token),
		authPrefix:   "token ",
		licenseField: "license",
		licenseValue: func(s string) string { return s },
		client:       &http.Client{Timeout: 15 * time.Second},
	}
}

func (f *restForge) Name() string { return f.name }

// GitURL returns the HTTPS clone URL of owner/repo on this forge.
func (f *restForge) GitURL(owner, repo string) string {
	return fmt.Sprintf("%s/%s/%s.git", f.webBase, owner, repo)
}

// Token returns the service-account token for git operations.
func (f *restForge) Token() string { return f.token }

func (f *restForge) repoURL(owner, repo string) string {
	return f.baseURL + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
}

func (f *restForge) Create(ctx context.Context, s Spec) (string, string, error) {
	if f.token == "" {
		return "", "", ErrNotConfigured
	}
	body := map[string]interface{}{
		"name":        s.Name,
		"description": s.Description,
		"private":     false,
		"auto_init":   false,
	}
	body[f.licenseField] = f.licenseValue(s.License)

	status, raw, err := f.do(ctx, http.MethodPost, f.baseURL+"/user/repos", body)
	if err != nil {
		return "", "", err
	}
	if status == http.StatusConflict || (status == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(string(raw)), "already exists")) {
		return "", "", ErrRepoExists
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return "", "", fmt.Errorf("%w: status %d", ErrForgeFailed, status)
	}
	owner, name, err := parseRepo(raw)
	if err != nil {
		return "", "", err
	}
	return owner, name, nil
}

func (f *restForge) Update(ctx context.Context, owner, repo string, p Patch) (string, error) {
	if f.token == "" {
		return "", ErrNotConfigured
	}
	body := map[string]interface{}{}
	if p.Name != nil {
		body["name"] = *p.Name
	}
	if p.Description != nil {
		body["description"] = *p.Description
	}
	status, raw, err := f.do(ctx, http.MethodPatch, f.repoURL(owner, repo), body)
	if err != nil {
		return "", err
	}
	if status == http.StatusConflict || (status == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(string(raw)), "already exists")) {
		return "", ErrRepoExists
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("%w: status %d", ErrForgeFailed, status)
	}
	_, name, err := parseRepo(raw)
	if err != nil {
		return "", err
	}
	return name, nil
}

func (f *restForge) Delete(ctx context.Context, owner, repo string) error {
	if f.token == "" {
		return ErrNotConfigured
	}
	status, _, err := f.do(ctx, http.MethodDelete, f.repoURL(owner, repo), nil)
	if err != nil {
		return err
	}
	// 404 means the repository is already gone, which is the state we want.
	if status == http.StatusNoContent || status == http.StatusOK || status == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("%w: status %d", ErrForgeFailed, status)
}

func (f *restForge) do(ctx context.Context, method, endpoint string, body interface{}) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", f.authPrefix+f.token)
	req.Header.Set("User-Agent", "gitGost")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, raw, nil
}

func parseRepo(raw []byte) (string, string, error) {
	var out struct {
		Name  string `json:"name"`
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", "", fmt.Errorf("%w: invalid response", ErrForgeFailed)
	}
	if out.Owner.Login == "" || out.Name == "" {
		return "", "", fmt.Errorf("%w: incomplete response", ErrForgeFailed)
	}
	return out.Owner.Login, out.Name, nil
}
