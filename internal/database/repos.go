package database

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// AnonymousRepoRecord is a public repository created through gitGost. The
// owning identity is stored only as its token hash; the forge owner is the
// service account that actually holds the repository.
type AnonymousRepoRecord struct {
	ID             string     `json:"id"`
	OwnerTokenHash string     `json:"owner_token_hash"`
	Forge          string     `json:"forge"`
	ForgeOwner     string     `json:"forge_owner"`
	ForgeRepo      string     `json:"forge_repo"`
	Description    string     `json:"description"`
	License        string     `json:"license"`
	Visibility     string     `json:"visibility"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	DeletedAt      *time.Time `json:"deleted_at,omitempty"`
}

// InsertAnonymousRepo stores a newly created repository.
func (c *SupabaseClient) InsertAnonymousRepo(ctx context.Context, rec AnonymousRepoRecord) error {
	return c.postJSON(ctx, "/rest/v1/anonymous_repos", rec, "return=minimal")
}

// ListAnonymousRepos returns the active (not deleted) repositories owned by ownerTokenHash.
func (c *SupabaseClient) ListAnonymousRepos(ctx context.Context, ownerTokenHash string) ([]AnonymousRepoRecord, error) {
	path := fmt.Sprintf("/rest/v1/anonymous_repos?select=*&owner_token_hash=eq.%s&deleted_at=is.null&order=created_at.desc",
		url.QueryEscape(ownerTokenHash))
	var rows []AnonymousRepoRecord
	if err := c.getJSON(ctx, path, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// GetAnonymousRepo returns one active repository owned by ownerTokenHash, or nil.
func (c *SupabaseClient) GetAnonymousRepo(ctx context.Context, id, ownerTokenHash string) (*AnonymousRepoRecord, error) {
	path := fmt.Sprintf("/rest/v1/anonymous_repos?select=*&id=eq.%s&owner_token_hash=eq.%s&deleted_at=is.null&limit=1",
		url.QueryEscape(id), url.QueryEscape(ownerTokenHash))
	var rows []AnonymousRepoRecord
	if err := c.getJSON(ctx, path, &rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// UpdateAnonymousRepo applies fields to an active repository owned by ownerTokenHash.
func (c *SupabaseClient) UpdateAnonymousRepo(ctx context.Context, id, ownerTokenHash string, fields map[string]interface{}) error {
	return c.patchAnonymousRepo(ctx, id, ownerTokenHash, fields)
}

// MarkAnonymousRepoDeleted soft-deletes a repository after the forge deleted it.
func (c *SupabaseClient) MarkAnonymousRepoDeleted(ctx context.Context, id, ownerTokenHash string) error {
	now := time.Now().UTC()
	return c.patchAnonymousRepo(ctx, id, ownerTokenHash, map[string]interface{}{
		"deleted_at": now,
		"updated_at": now,
	})
}

func (c *SupabaseClient) patchAnonymousRepo(ctx context.Context, id, ownerTokenHash string, fields map[string]interface{}) error {
	jsonData, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/rest/v1/anonymous_repos?id=eq.%s&owner_token_hash=eq.%s&deleted_at=is.null",
		c.URL, url.QueryEscape(id), url.QueryEscape(ownerTokenHash))
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, endpoint, bytes.NewReader(jsonData))
	if err != nil {
		return err
	}
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "return=minimal")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("failed to update anonymous repository: status %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

// RepoCommitMap records, for a repository, which original commit SHA (as
// submitted by a client) was published as which anonymized SHA. It lets later
// pushes be rewritten onto the already-published history.
func (c *SupabaseClient) ListRepoCommitMap(ctx context.Context, repoID string) (map[string]string, error) {
	path := fmt.Sprintf("/rest/v1/anonymous_repo_commits?select=original_sha,anonymized_sha&repo_id=eq.%s&limit=100000",
		url.QueryEscape(repoID))
	var rows []struct {
		Original   string `json:"original_sha"`
		Anonymized string `json:"anonymized_sha"`
	}
	if err := c.getJSON(ctx, path, &rows); err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[r.Original] = r.Anonymized
	}
	return out, nil
}

// InsertRepoCommitMap stores original->anonymized commit pairs for a repository.
func (c *SupabaseClient) InsertRepoCommitMap(ctx context.Context, repoID string, pairs map[string]string) error {
	if len(pairs) == 0 {
		return nil
	}
	rows := make([]map[string]string, 0, len(pairs))
	for orig, anon := range pairs {
		rows = append(rows, map[string]string{"repo_id": repoID, "original_sha": orig, "anonymized_sha": anon})
	}
	return c.postJSON(ctx, "/rest/v1/anonymous_repo_commits", rows, "return=minimal,resolution=ignore-duplicates")
}
