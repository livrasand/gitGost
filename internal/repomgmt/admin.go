package repomgmt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// Issue is an issue on a repository gitGost owns. Authorship is deliberately not
// exposed: the forge shows the service account, not the person who created it.
type Issue struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	Comments  int    `json:"comments"`
	URL       string `json:"url"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// PullRequest is a pull request on a repository gitGost owns.
type PullRequest struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	Merged    bool   `json:"merged"`
	Head      string `json:"head"`
	Base      string `json:"base"`
	Comments  int    `json:"comments"`
	URL       string `json:"url"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// Comment is a comment on an issue or pull request.
type Comment struct {
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

var (
	ErrNotFound     = errors.New("not found")
	ErrNotMergeable = errors.New("pull request cannot be merged")
)

// RepoAdmin is the issue and pull request management a forge offers for a
// repository. Forges that cannot provide it simply do not implement it.
type RepoAdmin interface {
	ListIssues(ctx context.Context, owner, repo, state string) ([]Issue, error)
	GetIssue(ctx context.Context, owner, repo string, number int) (Issue, error)
	ListIssueComments(ctx context.Context, owner, repo string, number int) ([]Comment, error)
	CommentOnIssue(ctx context.Context, owner, repo string, number int, body string) error
	SetIssueState(ctx context.Context, owner, repo string, number int, state string) error

	ListPulls(ctx context.Context, owner, repo, state string) ([]PullRequest, error)
	GetPull(ctx context.Context, owner, repo string, number int) (PullRequest, error)
	MergePull(ctx context.Context, owner, repo string, number int) error
}

// Raw forge JSON. GitHub and Forgejo share these field names for issues and pulls.
type rawIssue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	Comments    int       `json:"comments"`
	HTMLURL     string    `json:"html_url"`
	CreatedAt   string    `json:"created_at"`
	UpdatedAt   string    `json:"updated_at"`
	PullRequest *struct{} `json:"pull_request"`
}

type rawPull struct {
	Number    int     `json:"number"`
	Title     string  `json:"title"`
	Body      string  `json:"body"`
	State     string  `json:"state"`
	Merged    bool    `json:"merged"`
	MergedAt  *string `json:"merged_at"`
	Comments  int     `json:"comments"`
	HTMLURL   string  `json:"html_url"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
	Head      struct {
		Ref string `json:"ref"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (r rawIssue) toIssue() Issue {
	return Issue{Number: r.Number, Title: r.Title, Body: r.Body, State: r.State, Comments: r.Comments,
		URL: r.HTMLURL, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

func (r rawPull) toPull() PullRequest {
	return PullRequest{Number: r.Number, Title: r.Title, Body: r.Body, State: r.State,
		Merged: r.Merged || r.MergedAt != nil, Head: r.Head.Ref, Base: r.Base.Ref, Comments: r.Comments,
		URL: r.HTMLURL, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

// call performs a request and decodes a 2xx JSON body into out (when non-nil).
func (f *restForge) call(ctx context.Context, method, endpoint string, body, out interface{}) error {
	if f.token == "" {
		return ErrNotConfigured
	}
	status, raw, err := f.do(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return ErrNotFound
	}
	if status < 200 || status > 299 {
		return fmt.Errorf("%w: status %d", ErrForgeFailed, status)
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("%w: unexpected response", ErrForgeFailed)
		}
	}
	return nil
}

func (f *restForge) ListIssues(ctx context.Context, owner, repo, state string) ([]Issue, error) {
	endpoint := fmt.Sprintf("%s/issues?state=%s&type=issues&per_page=50&limit=50", f.repoURL(owner, repo), url.QueryEscape(state))
	var raw []rawIssue
	if err := f.call(ctx, http.MethodGet, endpoint, nil, &raw); err != nil {
		return nil, err
	}
	out := make([]Issue, 0, len(raw))
	for _, r := range raw {
		if r.PullRequest != nil {
			continue // GitHub lists pull requests among issues
		}
		out = append(out, r.toIssue())
	}
	return out, nil
}

func (f *restForge) GetIssue(ctx context.Context, owner, repo string, number int) (Issue, error) {
	var raw rawIssue
	err := f.call(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d", f.repoURL(owner, repo), number), nil, &raw)
	return raw.toIssue(), err
}

func (f *restForge) ListIssueComments(ctx context.Context, owner, repo string, number int) ([]Comment, error) {
	var out []Comment
	err := f.call(ctx, http.MethodGet, fmt.Sprintf("%s/issues/%d/comments?per_page=50&limit=50", f.repoURL(owner, repo), number), nil, &out)
	return out, err
}

func (f *restForge) CommentOnIssue(ctx context.Context, owner, repo string, number int, body string) error {
	return f.call(ctx, http.MethodPost, fmt.Sprintf("%s/issues/%d/comments", f.repoURL(owner, repo), number), map[string]string{"body": body}, nil)
}

// SetIssueState opens or closes an issue. The same endpoint works for pull requests.
func (f *restForge) SetIssueState(ctx context.Context, owner, repo string, number int, state string) error {
	return f.call(ctx, http.MethodPatch, fmt.Sprintf("%s/issues/%d", f.repoURL(owner, repo), number), map[string]string{"state": state}, nil)
}

func (f *restForge) ListPulls(ctx context.Context, owner, repo, state string) ([]PullRequest, error) {
	endpoint := fmt.Sprintf("%s/pulls?state=%s&per_page=50&limit=50", f.repoURL(owner, repo), url.QueryEscape(state))
	var raw []rawPull
	if err := f.call(ctx, http.MethodGet, endpoint, nil, &raw); err != nil {
		return nil, err
	}
	out := make([]PullRequest, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.toPull())
	}
	return out, nil
}

func (f *restForge) GetPull(ctx context.Context, owner, repo string, number int) (PullRequest, error) {
	var raw rawPull
	err := f.call(ctx, http.MethodGet, fmt.Sprintf("%s/pulls/%d", f.repoURL(owner, repo), number), nil, &raw)
	return raw.toPull(), err
}

// MergePull merges a pull request with a merge commit. GitHub and Forgejo take
// different request bodies and methods for this.
func (f *restForge) MergePull(ctx context.Context, owner, repo string, number int) error {
	if f.token == "" {
		return ErrNotConfigured
	}
	endpoint := fmt.Sprintf("%s/pulls/%d/merge", f.repoURL(owner, repo), number)
	method, body := http.MethodPost, interface{}(map[string]string{"Do": "merge"})
	if f.name == "github" {
		method, body = http.MethodPut, map[string]string{"merge_method": "merge"}
	}
	status, _, err := f.do(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	switch {
	case status == http.StatusNotFound:
		return ErrNotFound
	case status == http.StatusMethodNotAllowed || status == http.StatusConflict || status == http.StatusUnprocessableEntity:
		return ErrNotMergeable
	case status < 200 || status > 299:
		return fmt.Errorf("%w: status %d", ErrForgeFailed, status)
	}
	return nil
}
