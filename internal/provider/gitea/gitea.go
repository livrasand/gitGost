package gitea

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	giteaconf "github.com/livrasand/gitGost/internal/gitea"
	"github.com/livrasand/gitGost/internal/github"
	"github.com/livrasand/gitGost/internal/provider"
)

var httpClient = &http.Client{Timeout: 60 * time.Second}

// Client implements provider.Provider for any Gitea or Forgejo instance.
// Codeberg uses the same API and is wired through NewFor.
type Client struct {
	name     string
	host     string
	apiBase  string
	tokenEnv string
}

// New returns a client for the instance configured through GITEA_URL.
func New() *Client {
	return NewFor("Gitea", giteaconf.Host(), giteaconf.APIBase(), giteaconf.TokenEnvVar)
}

// NewFor builds a client for a fixed forge. It is exported so a forge that
// shares the Gitea API (such as Codeberg/Forgejo) can reuse this implementation.
func NewFor(name, host, apiBase, tokenEnv string) *Client {
	return &Client{
		name:     name,
		host:     host,
		apiBase:  strings.TrimRight(apiBase, "/"),
		tokenEnv: tokenEnv,
	}
}

func (c *Client) token() string {
	return strings.TrimSpace(os.Getenv(c.tokenEnv))
}

func (c *Client) authHeader(req *http.Request) {
	if t := c.token(); t != "" {
		req.Header.Set("Authorization", "token "+t)
	}
}

func (c *Client) repoPath(owner, repo string) string {
	return c.apiBase + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
}

func (c *Client) UploadIssueAttachment(owner, repo string, number int, filename string, data []byte) (string, error) {
	if c.token() == "" {
		return "", fmt.Errorf("%s not set", c.tokenEnv)
	}

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	fw, err := w.CreateFormFile("attachment", filename)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(data); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}

	apiURL := fmt.Sprintf("%s/issues/%d/assets?name=%s", c.repoPath(owner, repo), number, url.QueryEscape(filename))
	req, err := http.NewRequest("POST", apiURL, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	c.authHeader(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("failed to upload attachment: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var result struct {
		BrowserDownloadURL string `json:"browser_download_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.BrowserDownloadURL == "" {
		return "", fmt.Errorf("upload response missing url")
	}
	return result.BrowserDownloadURL, nil
}

func (c *Client) Name() string {
	return c.name
}

func (c *Client) TokenEnvVar() string {
	return c.tokenEnv
}

func (c *Client) CloneURL(owner, repo string) string {
	return fmt.Sprintf("https://%s/%s/%s.git", c.host, owner, repo)
}

func (c *Client) PushURL(forkOwner, repo string) string {
	return fmt.Sprintf("https://%s/%s/%s.git", c.host, forkOwner, repo)
}

func (c *Client) currentUser() (string, error) {
	if c.token() == "" {
		return "", fmt.Errorf("%s not set", c.tokenEnv)
	}

	req, err := http.NewRequest("GET", c.apiBase+"/user", nil)
	if err != nil {
		return "", err
	}
	c.authHeader(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to get %s user: %s", c.name, resp.Status)
	}

	var user struct {
		Login    string `json:"login"`
		UserName string `json:"username"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return "", err
	}
	if user.Login != "" {
		return user.Login, nil
	}
	if user.UserName != "" {
		return user.UserName, nil
	}
	return "", fmt.Errorf("could not get %s username", c.name)
}

func (c *Client) getDefaultBranch(owner, repo string) (string, error) {
	req, err := http.NewRequest("GET", c.repoPath(owner, repo), nil)
	if err != nil {
		return "", err
	}
	c.authHeader(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to get %s repo info: %s", c.name, resp.Status)
	}

	var r struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", err
	}
	if r.DefaultBranch == "" {
		return "main", nil
	}
	return r.DefaultBranch, nil
}

func (c *Client) ForkRepo(owner, repo string) (string, error) {
	forkOwner, err := c.currentUser()
	if err != nil {
		return "", err
	}

	checkReq, err := http.NewRequest("GET", c.repoPath(forkOwner, repo), nil)
	if err != nil {
		return "", err
	}
	c.authHeader(checkReq)
	checkResp, err := httpClient.Do(checkReq)
	if err != nil {
		return "", err
	}
	checkResp.Body.Close()
	if checkResp.StatusCode == http.StatusOK {
		return forkOwner, nil
	}

	forkReq, err := http.NewRequest("POST", c.repoPath(owner, repo)+"/forks", nil)
	if err != nil {
		return "", err
	}
	c.authHeader(forkReq)
	forkReq.Header.Set("Content-Type", "application/json")

	forkResp, err := httpClient.Do(forkReq)
	if err != nil {
		return "", err
	}
	defer forkResp.Body.Close()

	if forkResp.StatusCode != http.StatusOK && forkResp.StatusCode != http.StatusCreated && forkResp.StatusCode != http.StatusAccepted {
		return "", fmt.Errorf("failed to fork %s repo: %s", c.name, forkResp.Status)
	}

	if forkResp.StatusCode == http.StatusAccepted {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			time.Sleep(1 * time.Second)
			pollReq, _ := http.NewRequest("GET", c.repoPath(forkOwner, repo), nil)
			c.authHeader(pollReq)
			pollResp, err := httpClient.Do(pollReq)
			if err != nil {
				continue
			}
			pollResp.Body.Close()
			if pollResp.StatusCode == http.StatusOK {
				return forkOwner, nil
			}
		}
	}

	return forkOwner, nil
}

func (c *Client) CreateMR(owner, repo, branch, forkOwner, commitMessage string) (string, error) {
	if c.token() == "" {
		return "", fmt.Errorf("%s not set", c.tokenEnv)
	}

	base, err := c.getDefaultBranch(owner, repo)
	if err != nil {
		return "", err
	}

	title := "Anonymous contribution via gitGost"
	body := commitMessage
	if idx := strings.Index(commitMessage, "\n"); idx > 0 {
		title = strings.TrimSpace(commitMessage[:idx])
		body = strings.TrimSpace(commitMessage[idx+1:])
	} else if strings.TrimSpace(commitMessage) != "" {
		title = strings.TrimSpace(commitMessage)
		body = ""
	}

	body += github.AnonNotice()

	payload := map[string]interface{}{
		"title": title,
		"head":  forkOwner + ":" + branch,
		"base":  base,
		"body":  body,
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", c.repoPath(owner, repo)+"/pulls", bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}
	c.authHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("failed to create %s pull request: %s", c.name, resp.Status)
	}

	var result struct {
		HTMLURL string `json:"html_url"`
		Number  int    `json:"number"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.HTMLURL != "" {
		return result.HTMLURL, nil
	}
	return fmt.Sprintf("https://%s/%s/%s/pulls/%d", c.host, owner, repo, result.Number), nil
}

func (c *Client) GetRefs(owner, repo string) ([]provider.Ref, error) {
	req, err := http.NewRequest("GET", c.repoPath(owner, repo)+"/git/refs", nil)
	if err != nil {
		return nil, err
	}
	c.authHeader(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get %s refs: %s", c.name, resp.Status)
	}

	var refs []struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&refs); err != nil {
		return nil, err
	}

	out := make([]provider.Ref, 0, len(refs))
	for _, r := range refs {
		out = append(out, provider.Ref{Ref: r.Ref, SHA: r.Object.SHA})
	}
	return out, nil
}

func (c *Client) GetExistingMR(owner, repo, forkOwner, branchName string) (string, bool, error) {
	if c.token() == "" {
		return "", false, fmt.Errorf("%s not set", c.tokenEnv)
	}

	branchURL := c.repoPath(forkOwner, repo) + "/branches/" + url.PathEscape(branchName)
	branchReq, err := http.NewRequest("GET", branchURL, nil)
	if err != nil {
		return "", false, err
	}
	c.authHeader(branchReq)
	branchResp, err := httpClient.Do(branchReq)
	if err != nil {
		return "", false, err
	}
	branchResp.Body.Close()
	if branchResp.StatusCode != http.StatusOK {
		return "", false, nil
	}

	base, err := c.getDefaultBranch(owner, repo)
	if err != nil {
		return "", true, err
	}

	lookupURL := c.repoPath(owner, repo) + "/pulls/" + url.PathEscape(base) + "/" + url.PathEscape(forkOwner+":"+branchName)
	lookupReq, err := http.NewRequest("GET", lookupURL, nil)
	if err != nil {
		return "", true, err
	}
	c.authHeader(lookupReq)
	lookupResp, err := httpClient.Do(lookupReq)
	if err != nil {
		return "", true, err
	}
	defer lookupResp.Body.Close()

	if lookupResp.StatusCode == http.StatusOK {
		var pr struct {
			State   string `json:"state"`
			HTMLURL string `json:"html_url"`
		}
		if err := json.NewDecoder(lookupResp.Body).Decode(&pr); err != nil {
			return "", true, err
		}
		if pr.State == "open" {
			return pr.HTMLURL, true, nil
		}
		return "", true, nil
	}

	listURL := c.repoPath(owner, repo) + "/pulls?state=open&limit=100"
	listReq, err := http.NewRequest("GET", listURL, nil)
	if err != nil {
		return "", true, err
	}
	c.authHeader(listReq)
	listResp, err := httpClient.Do(listReq)
	if err != nil {
		return "", true, err
	}
	defer listResp.Body.Close()

	if listResp.StatusCode != http.StatusOK {
		return "", true, fmt.Errorf("failed to list %s pull requests: %s", c.name, listResp.Status)
	}

	var prs []struct {
		State   string `json:"state"`
		HTMLURL string `json:"html_url"`
		Head    struct {
			Label string `json:"label"`
		} `json:"head"`
	}
	if err := json.NewDecoder(listResp.Body).Decode(&prs); err != nil {
		return "", true, err
	}

	headLabel := forkOwner + ":" + branchName
	for _, pr := range prs {
		if pr.State == "open" && pr.Head.Label == headLabel {
			return pr.HTMLURL, true, nil
		}
	}
	return "", true, nil
}

func (c *Client) CloseMRByURL(mrURL string) error {
	if c.token() == "" {
		return fmt.Errorf("%s not set", c.tokenEnv)
	}

	owner, repo, number, err := parsePullURL(mrURL)
	if err != nil {
		return err
	}

	payload, err := json.Marshal(map[string]string{"state": "closed"})
	if err != nil {
		return err
	}

	req, err := http.NewRequest("PATCH", c.repoPath(owner, repo)+"/pulls/"+strconv.Itoa(number), bytes.NewBuffer(payload))
	if err != nil {
		return err
	}
	c.authHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("failed to close %s pull request: %s", c.name, resp.Status)
	}
	return nil
}

// ParsePRNumber extracts the pull request number from a forge PR URL.
func ParsePRNumber(mrURL string) int {
	_, _, n, err := parsePullURL(mrURL)
	if err != nil {
		return 0
	}
	return n
}

func parsePullURL(mrURL string) (owner, repo string, number int, err error) {
	u, err := url.Parse(mrURL)
	if err != nil {
		return "", "", 0, fmt.Errorf("invalid pull request URL: %s", mrURL)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 || parts[2] != "pulls" {
		return "", "", 0, fmt.Errorf("invalid pull request URL: %s", mrURL)
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil {
		return "", "", 0, fmt.Errorf("invalid pull request number: %s", mrURL)
	}
	return parts[0], parts[1], n, nil
}

func (c *Client) GetRepoPolicy(owner, repo string) (*provider.RepoPolicy, error) {
	for _, filename := range []string{".gitgost.yml", ".gitgost", "gitgost.yml"} {
		req, err := http.NewRequest("GET", c.repoPath(owner, repo)+"/raw/"+filename, nil)
		if err != nil {
			continue
		}
		c.authHeader(req)
		resp, err := httpClient.Do(req)
		if err != nil {
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			continue
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		resp.Body.Close()
		if policy := provider.ParseRepoPolicy(buf.Bytes()); policy != nil {
			return policy, nil
		}
	}
	return provider.ParseRepoPolicy(nil), nil
}

func (c *Client) IsRepoVerified(owner, repo string) bool {
	req, err := http.NewRequest("GET", c.repoPath(owner, repo)+"/raw/.gitgost.yml", nil)
	if err != nil {
		return false
	}
	c.authHeader(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (c *Client) CreateAnonymousIssue(owner, repo, title, body string, labels []string) (string, int, error) {
	if c.token() == "" {
		return "", 0, fmt.Errorf("%s not set", c.tokenEnv)
	}

	payload := map[string]interface{}{
		"title": title,
		"body":  body + github.AnonNotice(),
	}
	if len(labels) > 0 {
		labelIDs, err := c.getLabelIDs(owner, repo, labels)
		if err != nil {
			return "", 0, err
		}
		if len(labelIDs) > 0 {
			payload["labels"] = labelIDs
		}
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", 0, err
	}

	req, err := http.NewRequest("POST", c.repoPath(owner, repo)+"/issues", bytes.NewBuffer(jsonData))
	if err != nil {
		return "", 0, err
	}
	c.authHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", 0, fmt.Errorf("failed to create %s issue: %s", c.name, resp.Status)
	}

	var result struct {
		Number  int    `json:"number"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", 0, err
	}
	return result.HTMLURL, result.Number, nil
}

func (c *Client) getLabelIDs(owner, repo string, labels []string) ([]int64, error) {
	req, err := http.NewRequest("GET", c.repoPath(owner, repo)+"/labels?limit=50", nil)
	if err != nil {
		return nil, err
	}
	c.authHeader(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get %s issue labels: %s", c.name, resp.Status)
	}

	var available []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&available); err != nil {
		return nil, err
	}

	ids := make([]int64, 0, len(labels))
	for _, requested := range labels {
		requested = strings.TrimSpace(requested)
		if requested == "" {
			continue
		}
		for _, label := range available {
			if strings.EqualFold(label.Name, requested) {
				ids = append(ids, label.ID)
				break
			}
		}
	}
	return ids, nil
}

func (c *Client) CreateAnonymousComment(owner, repo string, number int, body string) (string, error) {
	return c.createIssueComment(owner, repo, number, body)
}

func (c *Client) CreateAnonymousPRComment(owner, repo string, number int, body string) (string, error) {
	return c.createIssueComment(owner, repo, number, body)
}

func (c *Client) createIssueComment(owner, repo string, number int, body string) (string, error) {
	if c.token() == "" {
		return "", fmt.Errorf("%s not set", c.tokenEnv)
	}

	payload := map[string]string{"body": body}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", c.repoPath(owner, repo)+"/issues/"+strconv.Itoa(number)+"/comments", bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}
	c.authHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("failed to create %s comment: %s", c.name, resp.Status)
	}

	var result struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.HTMLURL != "" {
		return result.HTMLURL, nil
	}
	return fmt.Sprintf("https://%s/%s/%s/issues/%d#issuecomment-%d", c.host, owner, repo, number, result.ID), nil
}

func (c *Client) CreateAnonymousDiscussionComment(owner, repo string, number int, body string) (string, error) {
	return "", fmt.Errorf("%s does not support GitHub-style Discussions", strings.ToLower(c.name))
}

func (c *Client) CloseAnonymousIssue(owner, repo string, number int, reason string, duplicateOf int) error {
	if c.token() == "" {
		return fmt.Errorf("%s not set", c.tokenEnv)
	}
	payload := map[string]any{"state": "closed"}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest("PATCH", c.repoPath(owner, repo)+"/issues/"+strconv.Itoa(number), bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	c.authHeader(req)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("failed to close %s issue: %s", c.name, resp.Status)
	}

	note := ""
	switch strings.TrimSpace(strings.ToLower(reason)) {
	case "duplicate":
		if duplicateOf > 0 {
			note = fmt.Sprintf("Closed as duplicate of #%d via gitGost.%s", duplicateOf, github.AnonNotice())
		} else {
			note = fmt.Sprintf("Closed as duplicate via gitGost.%s", github.AnonNotice())
		}
	case "not_planned", "not planned", "not-planned", "":
		note = fmt.Sprintf("Closed as not planned via gitGost.%s", github.AnonNotice())
	case "completed":
		note = fmt.Sprintf("Closed as completed via gitGost.%s", github.AnonNotice())
	default:
		return fmt.Errorf("invalid close reason: must be not_planned or duplicate")
	}
	if note != "" {
		_, _ = c.CreateAnonymousComment(owner, repo, number, note)
	}
	return nil
}

func (c *Client) DeleteAnonymousIssue(owner, repo string, number int) error {
	if c.token() == "" {
		return fmt.Errorf("%s not set", c.tokenEnv)
	}
	req, err := http.NewRequest("DELETE", c.repoPath(owner, repo)+"/issues/"+strconv.Itoa(number), nil)
	if err != nil {
		return err
	}
	c.authHeader(req)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to delete %s issue: %s", c.name, resp.Status)
	}
	return nil
}

func (c *Client) DeleteAnonymousComment(owner, repo string, number int, commentURL string, expectedHash string) error {
	if c.token() == "" {
		return fmt.Errorf("%s not set", c.tokenEnv)
	}
	commentID, err := extractForgeCommentID(commentURL)
	if err != nil {
		return err
	}
	// Fetch to verify ownership.
	getURL := c.repoPath(owner, repo) + "/issues/comments/" + strconv.FormatInt(commentID, 10)
	greq, err := http.NewRequest("GET", getURL, nil)
	if err != nil {
		return err
	}
	c.authHeader(greq)
	gresp, err := httpClient.Do(greq)
	if err != nil {
		return err
	}
	var comment struct {
		Body string `json:"body"`
	}
	_ = json.NewDecoder(gresp.Body).Decode(&comment)
	gresp.Body.Close()
	if gresp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to fetch %s comment: %s", c.name, gresp.Status)
	}
	if expectedHash == "" || !strings.Contains(comment.Body, "goster-"+expectedHash) {
		return fmt.Errorf("comment does not belong to the provided token")
	}

	dreq, err := http.NewRequest("DELETE", getURL, nil)
	if err != nil {
		return err
	}
	c.authHeader(dreq)
	dresp, err := httpClient.Do(dreq)
	if err != nil {
		return err
	}
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusNoContent && dresp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to delete %s comment: %s", c.name, dresp.Status)
	}
	return nil
}

func extractForgeCommentID(commentURL string) (int64, error) {
	u := strings.TrimSpace(commentURL)
	if u == "" {
		return 0, fmt.Errorf("comment_url is required")
	}
	if idx := strings.Index(u, "#issuecomment-"); idx >= 0 {
		idStr := strings.TrimSpace(u[idx+len("#issuecomment-"):])
		if id, err := strconv.ParseInt(idStr, 10, 64); err == nil && id > 0 {
			return id, nil
		}
	}
	parts := strings.Split(strings.TrimRight(u, "/"), "/")
	if len(parts) > 0 {
		last := strings.TrimSpace(parts[len(parts)-1])
		if id, err := strconv.ParseInt(last, 10, 64); err == nil && id > 0 {
			return id, nil
		}
	}
	return 0, fmt.Errorf("invalid comment URL")
}

func (c *Client) GetMRStatus(owner, repo string, number int) (*provider.MRStatus, error) {
	if c.token() == "" {
		return nil, fmt.Errorf("%s not set", c.tokenEnv)
	}

	prURL := c.repoPath(owner, repo) + "/pulls/" + strconv.Itoa(number)
	prReq, err := http.NewRequest("GET", prURL, nil)
	if err != nil {
		return nil, err
	}
	c.authHeader(prReq)

	prResp, err := httpClient.Do(prReq)
	if err != nil {
		return nil, err
	}
	defer prResp.Body.Close()

	if prResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get %s pull request: %s", c.name, prResp.Status)
	}

	var pr struct {
		State     string `json:"state"`
		Title     string `json:"title"`
		Number    int    `json:"number"`
		Comments  int    `json:"comments"`
		UpdatedAt string `json:"updated_at"`
	}
	if err := json.NewDecoder(prResp.Body).Decode(&pr); err != nil {
		return nil, err
	}

	commentsURL := c.repoPath(owner, repo) + "/issues/" + strconv.Itoa(number) + "/comments"
	commentsReq, err := http.NewRequest("GET", commentsURL, nil)
	if err != nil {
		return nil, err
	}
	c.authHeader(commentsReq)

	commentsResp, err := httpClient.Do(commentsReq)
	if err != nil {
		return &provider.MRStatus{
			State: pr.State, Title: pr.Title, Number: number,
			Comments: pr.Comments, UpdatedAt: pr.UpdatedAt, Events: []provider.Event{},
		}, nil
	}
	defer commentsResp.Body.Close()

	var events []provider.Event
	if commentsResp.StatusCode == http.StatusOK {
		var raw []struct {
			ID        int64  `json:"id"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
			User      struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.NewDecoder(commentsResp.Body).Decode(&raw); err == nil {
			events = make([]provider.Event, 0, len(raw))
			for _, c := range raw {
				events = append(events, provider.Event{
					Type:      "comment",
					Author:    c.User.Login,
					Body:      c.Body,
					CreatedAt: c.CreatedAt,
				})
			}
		}
	}

	return &provider.MRStatus{
		State: pr.State, Title: pr.Title, Number: number,
		Comments: pr.Comments, UpdatedAt: pr.UpdatedAt,
		ETag:   commentsResp.Header.Get("ETag"),
		Events: events,
	}, nil
}
