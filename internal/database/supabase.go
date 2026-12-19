package database

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type SupabaseClient struct {
	URL        string
	key        string
	httpClient *http.Client
}

func (c *SupabaseClient) postJSON(ctx context.Context, path string, payload interface{}, prefer string) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	if prefer != "" {
		req.Header.Set("Prefer", prefer)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("database request failed: status %d, body: %s", resp.StatusCode, string(respBody))
	}
	return nil
}

func (c *SupabaseClient) getJSON(ctx context.Context, path string, target interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.URL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("database request failed: status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(target)
}

func (c *SupabaseClient) HasReportFromIP(ctx context.Context, hash, ip string) (bool, error) {
	if ip == "" {
		return false, nil
	}

	url := fmt.Sprintf("%s/rest/v1/reports?hash=eq.%s&ip=eq.%s&select=id", c.URL, url.QueryEscape(hash), url.QueryEscape(ip))
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return false, err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "count=exact")
	req.Header.Set("Range-Unit", "items")
	req.Header.Set("Range", "0-0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return false, fmt.Errorf("failed to get report by ip: status %d", resp.StatusCode)
	}

	contentRange := resp.Header.Get("Content-Range")
	if contentRange == "" {
		return false, nil
	}

	slashIdx := strings.LastIndex(contentRange, "/")
	if slashIdx == -1 {
		return false, nil
	}

	totalStr := contentRange[slashIdx+1:]
	count, err := strconv.Atoi(totalStr)
	if err != nil {
		return false, nil
	}

	return count > 0, nil
}

type PRRecord struct {
	Owner     string    `json:"owner"`
	Repo      string    `json:"repo"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
}

type Stats struct {
	TotalPRs int `json:"total_prs"`
}

type CommentRecord struct {
	Owner     string    `json:"owner"`
	Repo      string    `json:"repo"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
}

type KarmaRecord struct {
	Hash      string    `json:"hash"`
	Karma     int       `json:"karma"`
	UpdatedAt time.Time `json:"updated_at"`
}

type ReportRecord struct {
	Hash      string    `json:"hash"`
	Reason    string    `json:"reason,omitempty"`
	IP        string    `json:"ip,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

type AnonymousIdentityRecord struct {
	TokenHash string     `json:"token_hash"`
	Status    string     `json:"status"`
	Reason    string     `json:"reason,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	BlockedAt *time.Time `json:"blocked_at,omitempty"`
}

type IdentityRepoHashRecord struct {
	PublicHash string    `json:"public_hash"`
	TokenHash  string    `json:"token_hash"`
	Owner      string    `json:"owner"`
	Repo       string    `json:"repo"`
	CreatedAt  time.Time `json:"created_at"`
}

type ThreadAuthorRecord struct {
	Kind      string    `json:"kind"`
	Owner     string    `json:"owner"`
	Repo      string    `json:"repo"`
	Number    int       `json:"number"`
	Hash      string    `json:"hash"`
	CreatedAt time.Time `json:"created_at"`
}

func NewSupabaseClient(url, key string) *SupabaseClient {
	return &SupabaseClient{
		URL: url,
		key: key,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				ForceAttemptHTTP2: false,
				TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
			},
		},
	}
}

func (c *SupabaseClient) InsertPR(ctx context.Context, owner, repo, prURL string) error {
	record := PRRecord{
		Owner:     owner,
		Repo:      repo,
		URL:       prURL,
		CreatedAt: time.Now(),
	}

	jsonData, err := json.Marshal(record)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/rest/v1/prs", c.URL)
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "return=minimal")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusConflict {
		return fmt.Errorf("PR already recorded: duplicate URL %s", prURL)
	}

	if resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("failed to insert PR: status %d", resp.StatusCode)
	}

	return nil
}

func (c *SupabaseClient) GetTotalPRs(ctx context.Context) (int, error) {
	url := fmt.Sprintf("%s/rest/v1/prs", c.URL)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "count=exact")
	req.Header.Set("Range-Unit", "items")
	req.Header.Set("Range", "0-0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("failed to get count: status %d", resp.StatusCode)
	}

	contentRange := resp.Header.Get("Content-Range")
	if contentRange == "" {
		return 0, fmt.Errorf("missing Content-Range header in response")
	}

	slashIdx := strings.LastIndex(contentRange, "/")
	if slashIdx == -1 {
		return 0, fmt.Errorf("invalid Content-Range format: %s", contentRange)
	}

	totalStr := contentRange[slashIdx+1:]
	count, err := strconv.Atoi(totalStr)
	if err != nil {
		return 0, fmt.Errorf("failed to parse total count from Content-Range '%s': %v", contentRange, err)
	}

	return count, nil
}

func (c *SupabaseClient) DeleteOldReports(ctx context.Context, hash string, before time.Time) error {
	url := fmt.Sprintf("%s/rest/v1/reports?hash=eq.%s&created_at=lt.%s", c.URL, url.QueryEscape(hash), before.Format(time.RFC3339))
	req, err := http.NewRequest("DELETE", url, nil)
	if err != nil {
		return err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Prefer", "return=minimal")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("failed to delete old reports: status %d", resp.StatusCode)
	}

	return nil
}

func (c *SupabaseClient) DeleteReportsByHash(ctx context.Context, hash string) error {
	url := fmt.Sprintf("%s/rest/v1/reports?hash=eq.%s", c.URL, url.QueryEscape(hash))
	req, err := http.NewRequest("DELETE", url, nil)
	if err != nil {
		return err
	}
	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Prefer", "return=minimal")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("failed to delete reports: status %d", resp.StatusCode)
	}
	return nil
}

func (c *SupabaseClient) GetRecentPRs(ctx context.Context, limit int) ([]PRRecord, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 100 {
		limit = 100
	}

	url := fmt.Sprintf("%s/rest/v1/prs?select=owner,repo,url,created_at&order=created_at.desc&limit=%d", c.URL, limit)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get PRs: status %d", resp.StatusCode)
	}

	var prs []PRRecord
	if err := json.NewDecoder(resp.Body).Decode(&prs); err != nil {
		return nil, err
	}

	return prs, nil
}

func (c *SupabaseClient) GetLatestPRCreatedAt(ctx context.Context) (*time.Time, error) {
	url := fmt.Sprintf("%s/rest/v1/prs?select=created_at&order=created_at.desc&limit=1", c.URL)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get latest PR: status %d", resp.StatusCode)
	}

	var prs []PRRecord
	if err := json.NewDecoder(resp.Body).Decode(&prs); err != nil {
		return nil, err
	}

	if len(prs) == 0 {
		return nil, nil
	}

	return &prs[0].CreatedAt, nil
}

func (c *SupabaseClient) UpsertKarma(ctx context.Context, hash string, karma int) error {
	record := KarmaRecord{
		Hash:      hash,
		Karma:     karma,
		UpdatedAt: time.Now(),
	}

	jsonData, err := json.Marshal(record)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/rest/v1/karma", c.URL)
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "return=minimal,resolution=merge-duplicates")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("failed to upsert karma: status %d", resp.StatusCode)
	}

	return nil
}

func (c *SupabaseClient) GetKarma(ctx context.Context, hash string) (int, error) {
	url := fmt.Sprintf("%s/rest/v1/karma?select=karma&hash=eq.%s&limit=1", c.URL, url.QueryEscape(hash))
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("failed to get karma: status %d", resp.StatusCode)
	}

	var rows []KarmaRecord
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return 0, err
	}

	if len(rows) == 0 {
		return 0, nil
	}

	return rows[0].Karma, nil
}

func (c *SupabaseClient) UpsertThreadAuthor(ctx context.Context, kind, owner, repo string, number int, hash string) error {
	record := ThreadAuthorRecord{
		Kind:      kind,
		Owner:     owner,
		Repo:      repo,
		Number:    number,
		Hash:      hash,
		CreatedAt: time.Now(),
	}

	jsonData, err := json.Marshal(record)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/rest/v1/thread_authors", c.URL)
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "return=minimal,resolution=merge-duplicates")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("failed to upsert thread author: status %d", resp.StatusCode)
	}

	return nil
}

func (c *SupabaseClient) GetThreadAuthor(ctx context.Context, kind, owner, repo string, number int) (string, error) {
	url := fmt.Sprintf("%s/rest/v1/thread_authors?select=hash&kind=eq.%s&owner=eq.%s&repo=eq.%s&number=eq.%d&limit=1",
		c.URL, url.QueryEscape(kind), url.QueryEscape(owner), url.QueryEscape(repo), number)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to get thread author: status %d", resp.StatusCode)
	}

	var rows []ThreadAuthorRecord
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return "", err
	}

	if len(rows) == 0 {
		return "", nil
	}

	return rows[0].Hash, nil
}

func (c *SupabaseClient) InsertReport(ctx context.Context, hash, ip string) error {
	record := ReportRecord{
		Hash:      hash,
		Reason:    "report",
		IP:        ip,
		CreatedAt: time.Now(),
	}

	jsonData, err := json.Marshal(record)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/rest/v1/reports", c.URL)
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "return=minimal")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("failed to insert report: status %d", resp.StatusCode)
	}

	return nil
}

func (c *SupabaseClient) GetPRCountByRepo(ctx context.Context, owner, repo string) (int, error) {
	url := fmt.Sprintf("%s/rest/v1/prs?owner=eq.%s&repo=eq.%s&select=id", c.URL, url.QueryEscape(owner), url.QueryEscape(repo))
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "count=exact")
	req.Header.Set("Range-Unit", "items")
	req.Header.Set("Range", "0-0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("failed to get count: status %d", resp.StatusCode)
	}

	contentRange := resp.Header.Get("Content-Range")
	if contentRange == "" {
		return 0, fmt.Errorf("missing Content-Range header in response")
	}

	slashIdx := strings.LastIndex(contentRange, "/")
	if slashIdx == -1 {
		return 0, fmt.Errorf("invalid Content-Range format: %s", contentRange)
	}

	totalStr := contentRange[slashIdx+1:]
	count, err := strconv.Atoi(totalStr)
	if err != nil {
		return 0, fmt.Errorf("failed to parse total count from Content-Range '%s': %v", contentRange, err)
	}

	return count, nil
}

func (c *SupabaseClient) InsertComment(ctx context.Context, owner, repo, commentURL string) error {
	record := CommentRecord{
		Owner:     owner,
		Repo:      repo,
		URL:       commentURL,
		CreatedAt: time.Now(),
	}

	jsonData, err := json.Marshal(record)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/rest/v1/comments", c.URL)
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "return=minimal")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("failed to insert comment: status %d", resp.StatusCode)
	}

	return nil
}

func (c *SupabaseClient) GetTotalComments(ctx context.Context) (int, error) {
	url := fmt.Sprintf("%s/rest/v1/comments", c.URL)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "count=exact")
	req.Header.Set("Range-Unit", "items")
	req.Header.Set("Range", "0-0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("failed to get comment count: status %d", resp.StatusCode)
	}

	contentRange := resp.Header.Get("Content-Range")
	if contentRange == "" {
		return 0, fmt.Errorf("missing Content-Range header in response")
	}

	slashIdx := strings.LastIndex(contentRange, "/")
	if slashIdx == -1 {
		return 0, fmt.Errorf("invalid Content-Range format: %s", contentRange)
	}

	totalStr := contentRange[slashIdx+1:]
	count, err := strconv.Atoi(totalStr)
	if err != nil {
		return 0, fmt.Errorf("failed to parse total count from Content-Range '%s': %v", contentRange, err)
	}

	return count, nil
}

func (c *SupabaseClient) GetReportCount(ctx context.Context, hash string) (int, error) {
	url := fmt.Sprintf("%s/rest/v1/reports?hash=eq.%s&select=id", c.URL, url.QueryEscape(hash))
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return 0, err
	}

	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "count=exact")
	req.Header.Set("Range-Unit", "items")
	req.Header.Set("Range", "0-0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return 0, fmt.Errorf("failed to get report count: status %d", resp.StatusCode)
	}

	contentRange := resp.Header.Get("Content-Range")
	if contentRange == "" {
		return 0, fmt.Errorf("missing Content-Range header in response")
	}

	slashIdx := strings.LastIndex(contentRange, "/")
	if slashIdx == -1 {
		return 0, fmt.Errorf("invalid Content-Range format: %s", contentRange)
	}

	totalStr := contentRange[slashIdx+1:]
	count, err := strconv.Atoi(totalStr)
	if err != nil {
		return 0, fmt.Errorf("failed to parse total count from Content-Range '%s': %v", contentRange, err)
	}

	return count, nil
}

func (c *SupabaseClient) InsertAnonymousIdentity(ctx context.Context, tokenHash string) error {
	now := time.Now()
	record := AnonymousIdentityRecord{
		TokenHash: tokenHash,
		Status:    "active",
		Reason:    "",
		CreatedAt: now,
		UpdatedAt: now,
	}
	jsonData, err := json.Marshal(record)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/rest/v1/anonymous_identities", c.URL)
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "return=minimal")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("failed to insert anonymous identity: status %d", resp.StatusCode)
	}
	return nil
}

func (c *SupabaseClient) GetAnonymousIdentityByTokenHash(ctx context.Context, tokenHash string) (*AnonymousIdentityRecord, error) {
	url := fmt.Sprintf("%s/rest/v1/anonymous_identities?select=token_hash,status,reason,created_at,updated_at,blocked_at&token_hash=eq.%s&limit=1", c.URL, url.QueryEscape(tokenHash))
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get anonymous identity: status %d", resp.StatusCode)
	}
	var rows []AnonymousIdentityRecord
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

func (c *SupabaseClient) InsertIdentityRepoHash(ctx context.Context, publicHash, tokenHash, owner, repo string) error {
	record := IdentityRepoHashRecord{
		PublicHash: publicHash,
		TokenHash:  tokenHash,
		Owner:      owner,
		Repo:       repo,
		CreatedAt:  time.Now(),
	}
	jsonData, err := json.Marshal(record)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/rest/v1/identity_repo_hashes", c.URL)
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Prefer", "return=minimal")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusConflict {
		return fmt.Errorf("failed to insert identity repo hash: status %d", resp.StatusCode)
	}
	return nil
}

func (c *SupabaseClient) GetIdentityRepoHash(ctx context.Context, tokenHash, owner, repo string) (*IdentityRepoHashRecord, error) {
	url := fmt.Sprintf("%s/rest/v1/identity_repo_hashes?select=public_hash,token_hash,owner,repo,created_at&token_hash=eq.%s&owner=eq.%s&repo=eq.%s&limit=1", c.URL, url.QueryEscape(tokenHash), url.QueryEscape(owner), url.QueryEscape(repo))
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get identity repo hash: status %d", resp.StatusCode)
	}
	var rows []IdentityRepoHashRecord
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

func (c *SupabaseClient) GetIdentityRepoHashByPublicHash(ctx context.Context, publicHash string) (*IdentityRepoHashRecord, error) {
	url := fmt.Sprintf("%s/rest/v1/identity_repo_hashes?select=public_hash,token_hash,owner,repo,created_at&public_hash=eq.%s&limit=1", c.URL, url.QueryEscape(publicHash))
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	req.Header.Set("apikey", c.key)
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get identity repo hash: status %d", resp.StatusCode)
	}
	var rows []IdentityRepoHashRecord
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

func (c *SupabaseClient) BlockAnonymousIdentity(ctx context.Context, tokenHash, reason string) error {
	now := time.Now()
	payload := map[string]interface{}{
		"status":     "blocked",
		"reason":     reason,
		"updated_at": now,
		"blocked_at": now,
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/rest/v1/anonymous_identities?token_hash=eq.%s&status=eq.active", c.URL, url.QueryEscape(tokenHash))
	req, err := http.NewRequest("PATCH", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	req = req.WithContext(ctx)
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
		return fmt.Errorf("failed to block anonymous identity: status %d", resp.StatusCode)
	}
	return nil
}

func (c *SupabaseClient) UnblockAnonymousIdentity(ctx context.Context, tokenHash string) error {
	payload := map[string]interface{}{
		"status":     "active",
		"reason":     "",
		"updated_at": time.Now(),
		"blocked_at": nil,
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/rest/v1/anonymous_identities?token_hash=eq.%s", c.URL, url.QueryEscape(tokenHash))
	req, err := http.NewRequest("PATCH", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	req = req.WithContext(ctx)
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
		return fmt.Errorf("failed to unblock anonymous identity: status %d", resp.StatusCode)
	}
	return nil
}
