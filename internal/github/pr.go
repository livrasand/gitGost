package github

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	rootprovider "github.com/livrasand/gitGost/internal/provider"
	"github.com/livrasand/gitGost/internal/tokenpool"
	"gopkg.in/yaml.v3"
)

var httpClient = &http.Client{Timeout: 60 * time.Second}

func resolveGitHubToken(token string) string {
	if strings.TrimSpace(token) != "" {
		return strings.TrimSpace(token)
	}
	return tokenpool.NextGitHubToken()
}

func FindTokenForOwner(forkOwner string) string {
	for _, token := range tokenpool.GitHubTokens() {
		req, err := http.NewRequest("GET", "https://api.github.com/user", nil)
		if err != nil {
			continue
		}
		resp, err := githubDo(req, token)
		if err != nil || resp == nil {
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			continue
		}
		var user struct {
			Login string `json:"login"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
			resp.Body.Close()
			continue
		}
		resp.Body.Close()
		if user.Login == forkOwner {
			return token
		}
	}
	return ""
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func githubDo(req *http.Request, token string) (*http.Response, error) {
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := httpClient.Do(req)
	if err == nil && resp != nil && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) {
		tokenpool.MarkGitHubRateLimited(token, resp.Header.Get("X-RateLimit-Reset"))
	}
	return resp, err
}

type Ref struct {
	Ref    string `json:"ref"`
	Object struct {
		Sha string `json:"sha"`
	} `json:"object"`
}

func isTimeout(err error) bool {
	if err, ok := err.(net.Error); ok && err.Timeout() {
		return true
	}
	return false
}

func updateLegendKarma(body, hash string, karma int) string {
	// Migrate old third-party avatar URLs (source.boringavatars.com returned 502) to our own endpoint.
	oldAvatar := regexp.MustCompile(`https://source\.boringavatars\.com/beam/24/` + regexp.QuoteMeta(hash) + `\?[^"'\s\)]+`)
	body = oldAvatar.ReplaceAllString(body, "https://gitgost.livrasand.com/v1/avatar/beam/"+hash+".svg")

	re := regexp.MustCompile(fmt.Sprintf("(?m)`?goster-%s`?(\\[\\^1\\])?(?: · (.+?))? · karma (?:\\(\\d+\\)|\\*\\*\\d+\\*\\*) · \\[(?:report|Report|Reportar)\\]\\(([^)]+)\\)", regexp.QuoteMeta(hash)))
	return re.ReplaceAllStringFunc(body, func(m string) string {
		// Preserve the full matched legend (including avatar/formatting) and only swap the karma value.
		m = regexp.MustCompile(`karma \(\d+\)`).ReplaceAllString(m, fmt.Sprintf("karma (%d)", karma))
		m = regexp.MustCompile(`karma \*\*\d+\*\*`).ReplaceAllString(m, fmt.Sprintf("karma **%d**", karma))
		return m
	})
}

func UpdateCommentsKarmaByHash(hash string, karma int) error {
	token := tokenpool.NextGitHubToken()
	if token == "" {
		return fmt.Errorf("GITHUB_TOKEN not set")
	}

	query := url.QueryEscape(fmt.Sprintf("goster-%s in:comments", hash))
	searchURL := fmt.Sprintf("https://api.github.com/search/issues?q=%s&per_page=10", query)
	var resp *http.Response
	var err error
	delay := time.Second
	for attempt := 0; attempt < 3; attempt++ {
		var req *http.Request
		req, err = http.NewRequest("GET", searchURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "gitGost")

		resp, err = githubDo(req, token)
		if err == nil {
			break
		}
		if !isTimeout(err) || attempt == 2 {
			return err
		}
		time.Sleep(delay)
		delay *= 2
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("search failed: %s", resp.Status)
	}

	var result struct {
		Items []struct {
			Number        int    `json:"number"`
			RepositoryURL string `json:"repository_url"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}

	for _, item := range result.Items {
		parts := strings.Split(item.RepositoryURL, "/")
		if len(parts) < 2 {
			continue
		}
		owner := parts[len(parts)-2]
		repo := parts[len(parts)-1]
		commentsURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/%d/comments", owner, repo, item.Number)

		creq, err := http.NewRequest("GET", commentsURL, nil)
		if err != nil {
			continue
		}
		creq.Header.Set("Accept", "application/vnd.github+json")
		creq.Header.Set("User-Agent", "gitGost")

		var cresp *http.Response
		delay := time.Second
		for attempt := 0; attempt < 3; attempt++ {
			cresp, err = githubDo(creq, token)
			if err == nil {
				break
			}
			if !isTimeout(err) || attempt == 2 {
				break
			}
			time.Sleep(delay)
			delay *= 2
		}
		if err != nil || cresp == nil {
			continue
		}
		if cresp.StatusCode != http.StatusOK {
			cresp.Body.Close()
			continue
		}

		var comments []struct {
			ID   int    `json:"id"`
			Body string `json:"body"`
		}
		if err := json.NewDecoder(cresp.Body).Decode(&comments); err != nil {
			cresp.Body.Close()
			continue
		}
		cresp.Body.Close()

		for _, cmt := range comments {
			if !strings.Contains(cmt.Body, hash) {
				continue
			}
			newBody := updateLegendKarma(cmt.Body, hash, karma)
			if newBody == cmt.Body {
				continue
			}

			payload := map[string]string{"body": newBody}
			jsonData, err := json.Marshal(payload)
			if err != nil {
				continue
			}

			patchURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/comments/%d", owner, repo, cmt.ID)
			preq, err := http.NewRequest("PATCH", patchURL, bytes.NewBuffer(jsonData))
			if err != nil {
				continue
			}
			preq.Header.Set("Content-Type", "application/json")

			presp, err := githubDo(preq, token)
			if err != nil {
				continue
			}
			presp.Body.Close()
		}
	}

	return nil
}

func DeleteCommentsByHash(hash string) error {
	token := tokenpool.NextGitHubToken()
	if token == "" {
		return fmt.Errorf("GITHUB_TOKEN not set")
	}
	query := url.QueryEscape(fmt.Sprintf("goster-%s in:comments", hash))
	searchURL := fmt.Sprintf("https://api.github.com/search/issues?q=%s&per_page=20", query)

	var resp *http.Response
	var err error
	delay := time.Second
	for attempt := 0; attempt < 3; attempt++ {
		var req *http.Request
		req, err = http.NewRequest("GET", searchURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "gitGost")

		resp, err = githubDo(req, token)
		if err == nil {
			break
		}
		if !isTimeout(err) || attempt == 2 {
			return err
		}
		time.Sleep(delay)
		delay *= 2
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("search failed: %s", resp.Status)
	}

	var result struct {
		Items []struct {
			Number        int    `json:"number"`
			RepositoryURL string `json:"repository_url"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return err
	}

	for _, item := range result.Items {
		parts := strings.Split(item.RepositoryURL, "/")
		if len(parts) < 2 {
			continue
		}
		owner := parts[len(parts)-2]
		repo := parts[len(parts)-1]
		commentsURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/%d/comments", owner, repo, item.Number)
		creq, err := http.NewRequest("GET", commentsURL, nil)
		if err != nil {
			continue
		}
		creq.Header.Set("Accept", "application/vnd.github+json")
		creq.Header.Set("User-Agent", "gitGost")
		cresp, err := githubDo(creq, token)
		if err != nil {
			continue
		}
		if cresp.StatusCode != http.StatusOK {
			cresp.Body.Close()
			continue
		}
		var comments []struct {
			ID   int    `json:"id"`
			Body string `json:"body"`
		}
		if err := json.NewDecoder(cresp.Body).Decode(&comments); err != nil {
			cresp.Body.Close()
			continue
		}
		cresp.Body.Close()
		for _, cmt := range comments {
			if !strings.Contains(cmt.Body, hash) {
				continue
			}
			deleteURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/comments/%d", owner, repo, cmt.ID)
			preq, err := http.NewRequest("DELETE", deleteURL, nil)
			if err != nil {
				continue
			}
			preq.Header.Set("Accept", "application/vnd.github+json")
			preq.Header.Set("User-Agent", "gitGost")

			presp, err := githubDo(preq, token)
			if err != nil {
				continue
			}
			presp.Body.Close()
			if presp.StatusCode != http.StatusNoContent {
				continue
			}
		}
	}

	return nil
}

func CreateAnonymousIssue(owner, repo, title, body string, labels []string) (string, int, error) {
	return CreateAnonymousIssueWithToken(owner, repo, title, body, labels, "")
}

func CreateAnonymousIssueWithToken(owner, repo, title, body string, labels []string, token string) (string, int, error) {
	token = resolveGitHubToken(token)
	if token == "" {
		return "", 0, fmt.Errorf("GITHUB_TOKEN not set")
	}

	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues", owner, repo)

	issueBody := body + AnonNotice()

	payload := map[string]interface{}{
		"title":  title,
		"body":   issueBody,
		"labels": nonNilStrings(labels),
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", 0, err
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", 0, err
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := githubDo(req, token)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		var errResp map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&errResp)
		return "", 0, fmt.Errorf("failed to create issue: %s", resp.Status)
	}

	var result struct {
		HTMLURL string `json:"html_url"`
		Number  int    `json:"number"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", 0, err
	}

	return result.HTMLURL, result.Number, nil
}

func CloseAnonymousIssue(owner, repo string, number int, reason string, duplicateOf int) (string, error) {
	return CloseAnonymousIssueWithToken(owner, repo, number, reason, duplicateOf, "")
}

func CloseAnonymousIssueWithToken(owner, repo string, number int, reason string, duplicateOf int, token string) (string, error) {
	token = resolveGitHubToken(token)
	if token == "" {
		return "", fmt.Errorf("GITHUB_TOKEN not set")
	}

	stateReason := "not_planned"
	switch strings.TrimSpace(strings.ToLower(reason)) {
	case "not_planned", "not planned", "not-planned":
		stateReason = "not_planned"
	case "duplicate":
		stateReason = "duplicate"
	case "completed":
		stateReason = "completed"
	default:
		return "", fmt.Errorf("invalid close reason: must be not_planned or duplicate")
	}

	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/%d", owner, repo, number)
	payload := map[string]any{"state": "closed", "state_reason": stateReason}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("PATCH", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitGost")

	resp, err := githubDo(req, token)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var errResp map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&errResp)
		return "", fmt.Errorf("failed to close issue: %s", resp.Status)
	}

	var result struct {
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	if stateReason == "duplicate" && duplicateOf > 0 {
		note := fmt.Sprintf("Closed as duplicate of #%d via gitGost.%s", duplicateOf, AnonNotice())
		if _, err := CreateAnonymousCommentWithToken(owner, repo, number, note, token); err != nil {
			// Closing already succeeded; surface a soft warning by returning URL and no hard error.
			// Caller can log the comment failure.
			return result.HTMLURL, fmt.Errorf("issue closed but failed to add duplicate comment: %w", err)
		}
	}

	return result.HTMLURL, nil
}

func DeleteAnonymousIssue(owner, repo string, number int) error {
	return DeleteAnonymousIssueWithToken(owner, repo, number, "")
}

// DeleteAnonymousIssueWithToken attempts to delete a GitHub issue via GraphQL.
// GitHub only allows issue deletion for users with admin/maintain permissions on the repo;
// with a typical service token this may fail. We return a clear error in that case.
func DeleteAnonymousIssueWithToken(owner, repo string, number int, token string) error {
	token = resolveGitHubToken(token)
	if token == "" {
		return fmt.Errorf("GITHUB_TOKEN not set")
	}

	// First fetch node ID.
	idQuery := fmt.Sprintf(`{"query":"query{repository(owner:\"%s\",name:\"%s\"){issue(number:%d){id}}}"}`,
		escapeGraphQLString(owner), escapeGraphQLString(repo), number)
	req, err := http.NewRequest("POST", "https://api.github.com/graphql", bytes.NewBufferString(idQuery))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitGost")
	resp, err := githubDo(req, token)
	if err != nil {
		return err
	}
	var idResp struct {
		Data struct {
			Repository struct {
				Issue struct {
					ID string `json:"id"`
				} `json:"issue"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&idResp)
	resp.Body.Close()
	if len(idResp.Errors) > 0 {
		return fmt.Errorf("failed to lookup issue: %s", idResp.Errors[0].Message)
	}
	issueID := idResp.Data.Repository.Issue.ID
	if issueID == "" {
		return fmt.Errorf("issue not found")
	}

	delQuery := fmt.Sprintf(`{"query":"mutation{deleteIssue(input:{issueId:\"%s\"}){clientMutationId}}"}`,
		escapeGraphQLString(issueID))
	dreq, err := http.NewRequest("POST", "https://api.github.com/graphql", bytes.NewBufferString(delQuery))
	if err != nil {
		return err
	}
	dreq.Header.Set("Content-Type", "application/json")
	dreq.Header.Set("Accept", "application/vnd.github+json")
	dreq.Header.Set("User-Agent", "gitGost")
	dresp, err := githubDo(dreq, token)
	if err != nil {
		return err
	}
	var delResp struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	_ = json.NewDecoder(dresp.Body).Decode(&delResp)
	dresp.Body.Close()
	if len(delResp.Errors) > 0 {
		msg := delResp.Errors[0].Message
		if strings.Contains(strings.ToLower(msg), "permission") || strings.Contains(strings.ToLower(msg), "not authorized") || strings.Contains(strings.ToLower(msg), "resource not accessible") {
			return fmt.Errorf("GitHub does not allow deleting this issue with the configured token (admin permission required). You can close it instead")
		}
		return fmt.Errorf("failed to delete issue: %s", msg)
	}
	return nil
}

func DeleteAnonymousComment(owner, repo string, commentURL string, expectedHash string) error {
	return DeleteAnonymousCommentWithToken(owner, repo, commentURL, expectedHash, "")
}

func DeleteAnonymousCommentWithToken(owner, repo string, commentURL string, expectedHash string, token string) error {
	token = resolveGitHubToken(token)
	if token == "" {
		return fmt.Errorf("GITHUB_TOKEN not set")
	}

	commentID, err := extractGitHubCommentID(commentURL)
	if err != nil {
		return err
	}

	// Fetch comment and verify ownership hash is present.
	getURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/comments/%d", owner, repo, commentID)
	greq, err := http.NewRequest("GET", getURL, nil)
	if err != nil {
		return err
	}
	greq.Header.Set("Accept", "application/vnd.github+json")
	greq.Header.Set("User-Agent", "gitGost")
	gresp, err := githubDo(greq, token)
	if err != nil {
		return err
	}
	var comment struct {
		Body string `json:"body"`
	}
	_ = json.NewDecoder(gresp.Body).Decode(&comment)
	gresp.Body.Close()
	if gresp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to fetch comment: %s", gresp.Status)
	}
	if expectedHash == "" || !strings.Contains(comment.Body, "goster-"+expectedHash) {
		return fmt.Errorf("comment does not belong to the provided token")
	}

	delURL := getURL
	dreq, err := http.NewRequest("DELETE", delURL, nil)
	if err != nil {
		return err
	}
	dreq.Header.Set("Accept", "application/vnd.github+json")
	dreq.Header.Set("User-Agent", "gitGost")
	dresp, err := githubDo(dreq, token)
	if err != nil {
		return err
	}
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("failed to delete comment: %s", dresp.Status)
	}
	return nil
}

func extractGitHubCommentID(commentURL string) (int64, error) {
	// Supports ...#issuecomment-123456 and .../issues/comments/123456
	u := strings.TrimSpace(commentURL)
	if u == "" {
		return 0, fmt.Errorf("comment_url is required")
	}
	if idx := strings.Index(u, "#issuecomment-"); idx >= 0 {
		idStr := u[idx+len("#issuecomment-"):]
		idStr = strings.TrimSpace(idStr)
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err == nil && id > 0 {
			return id, nil
		}
	}
	// Try trailing numeric segment
	parts := strings.Split(strings.TrimRight(u, "/"), "/")
	if len(parts) > 0 {
		last := parts[len(parts)-1]
		last = strings.TrimSpace(last)
		if id, err := strconv.ParseInt(last, 10, 64); err == nil && id > 0 {
			return id, nil
		}
	}
	return 0, fmt.Errorf("invalid GitHub comment URL")
}

func escapeGraphQLString(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\"", "\\\"")
	s = strings.ReplaceAll(s, "\n", "\\n")
	return s
}

func CreateAnonymousComment(owner, repo string, number int, body string) (string, error) {
	return CreateAnonymousCommentWithToken(owner, repo, number, body, "")
}

func CreateAnonymousCommentWithToken(owner, repo string, number int, body string, token string) (string, error) {
	token = resolveGitHubToken(token)
	if token == "" {
		return "", fmt.Errorf("GITHUB_TOKEN not set")
	}

	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/%d/comments", owner, repo, number)

	payload := map[string]string{"body": body}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := githubDo(req, token)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		var errResp map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&errResp)
		return "", fmt.Errorf("failed to create comment: %s", resp.Status)
	}

	var result struct {
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	return result.HTMLURL, nil
}

func CreateAnonymousPRComment(owner, repo string, number int, body string) (string, error) {
	return CreateAnonymousPRCommentWithToken(owner, repo, number, body, "")
}

func CreateAnonymousPRCommentWithToken(owner, repo string, number int, body string, token string) (string, error) {
	token = resolveGitHubToken(token)
	if token == "" {
		return "", fmt.Errorf("GITHUB_TOKEN not set")
	}

	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/%d/comments", owner, repo, number)

	payload := map[string]string{"body": body}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitGost")

	resp, err := githubDo(req, token)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		var errResp map[string]interface{}
		_ = json.NewDecoder(resp.Body).Decode(&errResp)
		return "", fmt.Errorf("failed to create PR comment: %s", resp.Status)
	}

	var result struct {
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	return result.HTMLURL, nil
}

func CreateAnonymousDiscussionComment(owner, repo string, number int, body string) (string, error) {
	return CreateAnonymousDiscussionCommentWithToken(owner, repo, number, body, "")
}

func CreateAnonymousDiscussionCommentWithToken(owner, repo string, number int, body string, token string) (string, error) {
	token = resolveGitHubToken(token)
	if token == "" {
		return "", fmt.Errorf("GITHUB_TOKEN not set")
	}

	idQuery := fmt.Sprintf(`{
		repository(owner: %q, name: %q) {
			discussion(number: %d) { id }
		}
	}`, owner, repo, number)
	idPayload := map[string]string{"query": idQuery}
	idJSON, err := json.Marshal(idPayload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", "https://api.github.com/graphql", bytes.NewBuffer(idJSON))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "bearer "+token)

	resp, err := githubDo(req, token)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return "", fmt.Errorf("failed to resolve discussion id: %s", resp.Status)
	}

	var idResp struct {
		Data struct {
			Repository struct {
				Discussion struct {
					ID string `json:"id"`
				} `json:"discussion"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&idResp); err != nil {
		return "", err
	}
	if len(idResp.Errors) > 0 {
		return "", fmt.Errorf("graphql: %s", idResp.Errors[0].Message)
	}
	discussionID := idResp.Data.Repository.Discussion.ID
	if discussionID == "" {
		return "", fmt.Errorf("discussion not found")
	}

	mutation := fmt.Sprintf(`mutation {
		addDiscussionComment(input: {discussionId: %q, body: %q}) {
			comment { url }
		}
	}`, discussionID, body)
	mutPayload := map[string]string{"query": mutation}
	mutJSON, err := json.Marshal(mutPayload)
	if err != nil {
		return "", err
	}

	mreq, err := http.NewRequest("POST", "https://api.github.com/graphql", bytes.NewBuffer(mutJSON))
	if err != nil {
		return "", err
	}
	mreq.Header.Set("Content-Type", "application/json")
	mreq.Header.Set("Authorization", "bearer "+token)

	mresp, err := githubDo(mreq, token)
	if err != nil {
		return "", err
	}
	defer mresp.Body.Close()

	if mresp.StatusCode != 200 {
		return "", fmt.Errorf("failed to create discussion comment: %s", mresp.Status)
	}

	var mutResp struct {
		Data struct {
			AddDiscussionComment struct {
				Comment struct {
					URL string `json:"url"`
				} `json:"comment"`
			} `json:"addDiscussionComment"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(mresp.Body).Decode(&mutResp); err != nil {
		return "", err
	}
	if len(mutResp.Errors) > 0 {
		return "", fmt.Errorf("graphql: %s", mutResp.Errors[0].Message)
	}

	return mutResp.Data.AddDiscussionComment.Comment.URL, nil
}

func (r *Ref) GetSha() string {
	return r.Object.Sha
}

func ForkRepo(owner, repo string) (string, error) {
	return ForkRepoWithToken(owner, repo, "")
}

func ForkRepoWithToken(owner, repo string, token string) (string, error) {
	token = resolveGitHubToken(token)
	if token == "" {
		return "", fmt.Errorf("GITHUB_TOKEN not set")
	}

	userURL := "https://api.github.com/user"
	req, err := http.NewRequest("GET", userURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "token "+token)

	resp, err := githubDo(req, token)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var user map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return "", err
	}

	forkOwner, ok := user["login"].(string)
	if !ok {
		return "", fmt.Errorf("could not get user login")
	}

	forkURL := fmt.Sprintf("https://api.github.com/repos/%s/%s", forkOwner, repo)
	req, err = http.NewRequest("GET", forkURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "token "+token)

	resp, err = githubDo(req, token)
	if err != nil {
		return "", err
	}
	resp.Body.Close()

	if resp.StatusCode == 200 {
		fmt.Printf("DEBUG: Fork already exists: %s/%s\n", forkOwner, repo)
		return forkOwner, nil
	}

	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/forks", owner, repo)
	req, err = http.NewRequest("POST", url, nil)
	if err != nil {
		return "", err
	}

	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err = githubDo(req, token)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 202 {
		return "", fmt.Errorf("failed to create fork: %s", resp.Status)
	}

	fmt.Printf("DEBUG: Fork created: %s/%s\n", forkOwner, repo)
	return forkOwner, nil
}

func ClosePRByURL(prURL string) error {
	token := tokenpool.NextGitHubToken()
	if token == "" {
		return fmt.Errorf("GITHUB_TOKEN not set")
	}

	parts := strings.Split(strings.TrimPrefix(prURL, "https://github.com/"), "/")
	if len(parts) < 4 || parts[2] != "pull" {
		return fmt.Errorf("invalid PR URL: %s", prURL)
	}
	owner := parts[0]
	repo := parts[1]
	number := parts[3]

	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls/%s", owner, repo, number)
	payload, err := json.Marshal(map[string]string{"state": "closed"})
	if err != nil {
		return err
	}

	req, err := http.NewRequest("PATCH", apiURL, bytes.NewBuffer(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitGost")

	resp, err := githubDo(req, token)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to close PR %s: status %s", prURL, resp.Status)
	}
	return nil
}

func CreatePR(owner, repo, branch, forkOwner, commitMessage string) (string, error) {
	return CreatePRWithToken(owner, repo, branch, forkOwner, commitMessage, "")
}

func CreatePRWithToken(owner, repo, branch, forkOwner, commitMessage, token string) (string, error) {
	token = resolveGitHubToken(token)
	if token == "" {
		return "", fmt.Errorf("GITHUB_TOKEN not set")
	}

	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls", owner, repo)

	prBody := commitMessage + AnonNotice()

	data := map[string]interface{}{
		"title": "Anonymous contribution via gitGost",
		"head":  fmt.Sprintf("%s:%s", forkOwner, branch),
		"base":  "main",
		"body":  prBody,
	}

	jsonData, err := json.Marshal(data)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := githubDo(req, token)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 201 {
		var errResp map[string]interface{}
		json.NewDecoder(resp.Body).Decode(&errResp)
		fmt.Printf("DEBUG: PR creation failed: %s, response: %+v\n", resp.Status, errResp)
		return "", fmt.Errorf("Failed to create PR: %s", resp.Status)
	}

	var result map[string]interface{}
	err = json.NewDecoder(resp.Body).Decode(&result)
	if err != nil {
		return "", err
	}

	prURL, ok := result["html_url"].(string)
	if !ok {
		return "", fmt.Errorf("Invalid response from GitHub")
	}

	return prURL, nil
}

func GetRefs(owner, repo string) ([]Ref, error) {
	token := tokenpool.NextGitHubToken()
	if token == "" {
		return nil, fmt.Errorf("GITHUB_TOKEN not set")
	}

	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/git/refs", owner, repo)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := githubDo(req, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == 409 {
		return []Ref{}, nil
	}

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Failed to get refs: %s", resp.Status)
	}

	var refs []Ref
	err = json.NewDecoder(resp.Body).Decode(&refs)
	if err != nil {
		return nil, err
	}

	return refs, nil
}

type RepoPolicy struct {
	DenyAll          bool `yaml:"DENY_ALL"`
	Navigation       bool `yaml:"navigation"`
	Issues           bool `yaml:"issues"`
	Comments         bool `yaml:"comments"`
	PullRequests     bool `yaml:"pull_requests"`
	IssueLimit       int  `yaml:"issue_limit"`
	CommentLimit     int  `yaml:"comment_limit"`
	PullRequestLimit int  `yaml:"pull_request_limit"`
}

func GetRepoPolicy(owner, repo string) (*RepoPolicy, error) {
	token := tokenpool.NextGitHubToken()
	for _, filename := range []string{".gitgost.yml", ".gitgost", "gitgost.yml"} {
		apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/contents/%s", owner, repo, filename)
		req, err := http.NewRequest("GET", apiURL, nil)
		if err != nil {
			continue
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "gitGost")

		resp, err := githubDo(req, token)
		if err != nil {
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			continue
		}

		var fileResp struct {
			Content  string `json:"content"`
			Encoding string `json:"encoding"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&fileResp); err != nil {
			resp.Body.Close()
			continue
		}
		resp.Body.Close()

		var raw []byte
		if fileResp.Encoding == "base64" {
			cleaned := strings.ReplaceAll(fileResp.Content, "\n", "")
			raw, err = base64.StdEncoding.DecodeString(cleaned)
			if err != nil {
				continue
			}
		} else {
			raw = []byte(fileResp.Content)
		}

		p := &RepoPolicy{Navigation: true, Issues: true, Comments: true, PullRequests: true}
		parsed := rootprovider.ParseRepoPolicy(raw)
		p.DenyAll = parsed.DenyAll
		p.Navigation = parsed.Navigation
		p.Issues = parsed.Issues
		p.Comments = parsed.Comments
		p.PullRequests = parsed.PullRequests
		p.IssueLimit = parsed.IssueLimit
		p.CommentLimit = parsed.CommentLimit
		p.PullRequestLimit = parsed.PullRequestLimit
		return p, nil
	}

	return &RepoPolicy{Navigation: true, Issues: true, Comments: true, PullRequests: true}, nil
}

func IsRepoVerified(owner, repo string) bool {
	for _, filename := range []string{".gitgost.yml", ".gitgost", "gitgost.yml"} {
		url := fmt.Sprintf("https://api.github.com/repos/%s/%s/contents/%s", owner, repo, filename)
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
	}
	return false
}

func GeneratePRHash(owner, repo, branch string) string {
	input := fmt.Sprintf("%s/%s/%s", owner, repo, branch)
	sum := sha256.Sum256([]byte(input))
	return hex.EncodeToString(sum[:])[:8]
}

type PRTimelineEvent struct {
	Event     string `json:"event"`
	CreatedAt string `json:"created_at"`
	Body      string `json:"body,omitempty"`
	User      *struct {
		Login string `json:"login"`
	} `json:"user,omitempty"`
	Actor *struct {
		Login string `json:"login"`
	} `json:"actor,omitempty"`
	State       string `json:"state,omitempty"`
	StateReason string `json:"state_reason,omitempty"`
	CommitID    string `json:"commit_id,omitempty"`
	Label       *struct {
		Name string `json:"name"`
	} `json:"label,omitempty"`
	Assignee *struct {
		Login string `json:"login"`
	} `json:"assignee,omitempty"`
	RequestedReviewer *struct {
		Login string `json:"login"`
	} `json:"requested_reviewer,omitempty"`
	Milestone *struct {
		Title string `json:"title"`
	} `json:"milestone,omitempty"`
	Source *struct {
		Issue struct {
			Number      int       `json:"number"`
			Title       string    `json:"title"`
			HTMLURL     string    `json:"html_url"`
			PullRequest *struct{} `json:"pull_request,omitempty"`
		} `json:"issue"`
	} `json:"source,omitempty"`
}

func (e *PRTimelineEvent) Author() string {
	switch {
	case e.Actor != nil && e.Actor.Login != "":
		return e.Actor.Login
	case e.User != nil && e.User.Login != "":
		return e.User.Login
	case e.Assignee != nil && e.Assignee.Login != "":
		return e.Assignee.Login
	case e.RequestedReviewer != nil && e.RequestedReviewer.Login != "":
		return e.RequestedReviewer.Login
	default:
		return ""
	}
}

func (e *PRTimelineEvent) TargetInfo() (title, url string) {
	if e.Source != nil && e.Source.Issue.Title != "" {
		ref := fmt.Sprintf("#%d %s", e.Source.Issue.Number, e.Source.Issue.Title)
		if e.Source.Issue.PullRequest != nil {
			ref += " (PR)"
		}
		return ref, e.Source.Issue.HTMLURL
	}
	if e.Milestone != nil && e.Milestone.Title != "" {
		return e.Milestone.Title, ""
	}
	return "", ""
}

func ExtractPRNumber(prURL string) int {
	parts := strings.Split(strings.TrimPrefix(prURL, "https://github.com/"), "/")
	if len(parts) < 4 || parts[2] != "pull" {
		return 0
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil {
		return 0
	}
	return n
}

func nextPageURL(linkHeader string) string {
	if linkHeader == "" {
		return ""
	}
	for _, part := range strings.Split(linkHeader, ",") {
		part = strings.TrimSpace(part)
		if strings.Contains(part, `rel="next"`) {
			start := strings.Index(part, "<")
			end := strings.Index(part, ">")
			if start != -1 && end != -1 {
				return part[start+1 : end]
			}
		}
	}
	return ""
}

func FetchPRTimeline(owner, repo string, number int, etag string) (events []PRTimelineEvent, newETag string, changed bool, err error) {
	token := tokenpool.NextGitHubToken()
	if token == "" {
		return nil, "", false, fmt.Errorf("GITHUB_TOKEN not set")
	}

	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/%d/timeline?per_page=100", owner, repo, number)

	for apiURL != "" {
		req, err := http.NewRequest("GET", apiURL, nil)
		if err != nil {
			return nil, "", false, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "gitGost")
		if etag != "" && newETag == "" {
			req.Header.Set("If-None-Match", etag)
		}

		resp, err := githubDo(req, token)
		if err != nil {
			return nil, "", false, err
		}

		if newETag == "" {
			newETag = resp.Header.Get("ETag")
		}

		if resp.StatusCode == http.StatusNotModified {
			resp.Body.Close()
			return nil, newETag, false, nil
		}

		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, "", false, fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
		}

		var page []PRTimelineEvent
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			resp.Body.Close()
			return nil, "", false, err
		}
		resp.Body.Close()

		if page != nil {
			events = append(events, page...)
		}

		apiURL = nextPageURL(resp.Header.Get("Link"))
	}

	if events == nil {
		events = []PRTimelineEvent{}
	}

	return events, newETag, true, nil
}

func FetchPRInfo(owner, repo string, number int) (state, title string, comments int, updatedAt string, err error) {
	token := tokenpool.NextGitHubToken()
	if token == "" {
		return "", "", 0, "", fmt.Errorf("GITHUB_TOKEN not set")
	}

	apiURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls/%d", owner, repo, number)

	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return "", "", 0, "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitGost")

	resp, err := githubDo(req, token)
	if err != nil {
		return "", "", 0, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", "", 0, "", fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}

	var result struct {
		State          string  `json:"state"`
		Title          string  `json:"title"`
		ReviewComments int     `json:"review_comments"`
		UpdatedAt      string  `json:"updated_at"`
		MergedAt       *string `json:"merged_at"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", "", 0, "", err
	}

	state = result.State
	if result.MergedAt != nil {
		state = "merged"
	}

	return state, result.Title, result.ReviewComments, result.UpdatedAt, nil
}

func GetExistingPR(owner, repo, forkOwner, branchName string) (string, bool, error) {
	token := tokenpool.NextGitHubToken()
	if token == "" {
		return "", false, fmt.Errorf("GITHUB_TOKEN not set")
	}

	branchURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/branches/%s", forkOwner, repo, branchName)
	req, err := http.NewRequest("GET", branchURL, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitGost")

	resp, err := githubDo(req, token)
	if err != nil {
		return "", false, err
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", false, nil
	}

	head := fmt.Sprintf("%s:%s", forkOwner, branchName)
	prListURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/pulls?state=open&head=%s&per_page=1",
		owner, repo, url.QueryEscape(head))

	req, err = http.NewRequest("GET", prListURL, nil)
	if err != nil {
		return "", true, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitGost")

	resp, err = githubDo(req, token)
	if err != nil {
		return "", true, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", true, fmt.Errorf("failed to list PRs: %s", resp.Status)
	}

	var prs []struct {
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&prs); err != nil {
		return "", true, err
	}

	if len(prs) == 0 {
		return "", true, nil
	}

	return prs[0].HTMLURL, true, nil
}

type IssueTemplate struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Content     string           `json:"content"`
	Body        []IssueFormField `json:"body"`
	About       string           `json:"about"`
	Labels      []string         `json:"labels"`
	Assignees   []string         `json:"assignees"`
	Title       string           `json:"title"`
	Filename    string           `json:"filename"`
	Type        string           `json:"type"`
}

type IssueFormField struct {
	Type        string               `json:"type"`
	ID          string               `json:"id"`
	Attributes  IssueFormAttributes  `json:"attributes"`
	Validations IssueFormValidations `json:"validations"`
}

type IssueFormAttributes struct {
	Label       string   `json:"label"`
	Description string   `json:"description"`
	Placeholder string   `json:"placeholder"`
	Value       string   `json:"value"`
	Required    bool     `json:"required"`
	Options     []string `json:"options"`
	Multiple    bool     `json:"multiple"`
}

type IssueFormValidations struct {
	Required bool `json:"required"`
}

type IssueTemplatesResponse struct {
	Templates          []IssueTemplate `json:"templates"`
	BlankIssuesEnabled bool            `json:"blank_issues_enabled"`
	ContactLinks       []ContactLink   `json:"contact_links"`
}

type ContactLink struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	About string `json:"about"`
}

type githubContentItem struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Type        string `json:"type"`
	DownloadURL string `json:"download_url"`
	Content     string `json:"content"`
	Encoding    string `json:"encoding"`
}

type issueTemplatesConfig struct {
	BlankIssuesEnabled *bool         `yaml:"blank_issues_enabled"`
	ContactLinks       []ContactLink `yaml:"contact_links"`
}

func githubContentsURL(owner, repo, p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return fmt.Sprintf("https://api.github.com/repos/%s/%s/contents/%s", owner, repo, strings.Join(parts, "/"))
}

func githubGet(owner, repo, p, token string) (*http.Response, error) {
	apiURL := githubContentsURL(owner, repo, p)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitGost")
	resp, err := githubDo(req, token)
	if err != nil {
		return nil, err
	}
	if token != "" && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
		resp.Body.Close()
		req, err = http.NewRequest("GET", apiURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "gitGost")
		resp, err = githubDo(req, "")
		if err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func githubGetContentItem(owner, repo, p, token string) (*githubContentItem, error) {
	resp, err := githubGet(owner, repo, p, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch %s: %s", p, resp.Status)
	}
	var item githubContentItem
	if err := json.NewDecoder(resp.Body).Decode(&item); err != nil {
		return nil, err
	}
	return &item, nil
}

func githubGetContentList(owner, repo, p, token string) ([]githubContentItem, error) {
	resp, err := githubGet(owner, repo, p, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to list %s: %s", p, resp.Status)
	}
	var items []githubContentItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, err
	}
	return items, nil
}

func githubDecodeContent(item *githubContentItem) string {
	if item == nil {
		return ""
	}
	if item.Encoding == "base64" {
		cleaned := strings.ReplaceAll(item.Content, "\n", "")
		decoded, err := base64.StdEncoding.DecodeString(cleaned)
		if err == nil {
			return string(decoded)
		}
	}
	return item.Content
}

func issueTemplateName(filename string) string {
	name := strings.TrimSuffix(filename, ".md")
	name = strings.TrimSuffix(name, ".markdown")
	name = strings.TrimSuffix(name, ".yml")
	name = strings.TrimSuffix(name, ".yaml")
	name = strings.ReplaceAll(name, "-", " ")
	name = strings.ReplaceAll(name, "_", " ")
	return strings.TrimSpace(name)
}

func parseMarkdownIssueTemplate(item githubContentItem, raw string) IssueTemplate {
	tmpl := IssueTemplate{
		Filename: item.Name,
		Type:     "markdown",
		Name:     issueTemplateName(item.Name),
		Content:  strings.TrimSpace(raw),
	}

	content := strings.TrimSpace(raw)
	if strings.HasPrefix(content, "---\n") {
		if end := strings.Index(content[4:], "\n---\n"); end >= 0 {
			front := content[4 : 4+end]
			body := strings.TrimLeft(content[4+end+5:], "\r\n")
			var meta struct {
				Name        string   `yaml:"name"`
				Description string   `yaml:"description"`
				About       string   `yaml:"about"`
				Title       string   `yaml:"title"`
				Labels      []string `yaml:"labels"`
				Assignees   []string `yaml:"assignees"`
			}
			if err := yaml.Unmarshal([]byte(front), &meta); err == nil {
				if meta.Name != "" {
					tmpl.Name = meta.Name
				}
				tmpl.Description = meta.Description
				tmpl.About = meta.About
				tmpl.Title = meta.Title
				tmpl.Labels = meta.Labels
				tmpl.Assignees = meta.Assignees
			}
			tmpl.Content = body
		}
	}
	if tmpl.Description == "" {
		tmpl.Description = tmpl.About
	}
	return tmpl
}

func parseIssueFormTemplate(item githubContentItem, raw string) IssueTemplate {
	tmpl := IssueTemplate{}
	if err := yaml.Unmarshal([]byte(raw), &tmpl); err != nil {
		tmpl.Name = issueTemplateName(item.Name)
	}
	tmpl.Filename = item.Name
	tmpl.Type = "form"
	if tmpl.Name == "" {
		tmpl.Name = issueTemplateName(item.Name)
	}
	if tmpl.About == "" {
		tmpl.About = tmpl.Description
	}
	return tmpl
}

func parseIssueTemplatesConfig(raw string) (*issueTemplatesConfig, error) {
	var cfg issueTemplatesConfig
	if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func GetIssueTemplates(owner, repo string) (*IssueTemplatesResponse, error) {
	token := tokenpool.NextGitHubToken()
	items, err := githubGetContentList(owner, repo, ".github/ISSUE_TEMPLATE", token)
	if err != nil {
		return nil, err
	}

	result := &IssueTemplatesResponse{
		Templates:          []IssueTemplate{},
		BlankIssuesEnabled: true,
		ContactLinks:       []ContactLink{},
	}

	for _, item := range items {
		if item.Type != "file" {
			continue
		}
		name := strings.ToLower(item.Name)
		if name == "config.yml" || name == "config.yaml" {
			cfgItem, err := githubGetContentItem(owner, repo, item.Path, token)
			if err != nil || cfgItem == nil {
				continue
			}
			cfg, err := parseIssueTemplatesConfig(githubDecodeContent(cfgItem))
			if err != nil {
				continue
			}
			if cfg.BlankIssuesEnabled != nil {
				result.BlankIssuesEnabled = *cfg.BlankIssuesEnabled
			}
			if len(cfg.ContactLinks) > 0 {
				result.ContactLinks = cfg.ContactLinks
			}
			continue
		}

		if !strings.HasSuffix(name, ".md") && !strings.HasSuffix(name, ".markdown") && !strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml") {
			continue
		}

		contentItem, err := githubGetContentItem(owner, repo, item.Path, token)
		if err != nil || contentItem == nil {
			continue
		}
		raw := githubDecodeContent(contentItem)
		if raw == "" {
			continue
		}

		if strings.HasSuffix(name, ".md") || strings.HasSuffix(name, ".markdown") {
			result.Templates = append(result.Templates, parseMarkdownIssueTemplate(item, raw))
			continue
		}
		result.Templates = append(result.Templates, parseIssueFormTemplate(item, raw))
	}

	return result, nil
}

func RenderIssueFormBody(template *IssueTemplate, values map[string]string) string {
	var body strings.Builder

	if template.About != "" {
		body.WriteString(template.About)
		body.WriteString("\n\n")
	}

	for _, field := range template.Body {
		value := values[field.ID]
		if value == "" && field.Attributes.Value != "" {
			value = field.Attributes.Value
		}

		if field.Type == "markdown" {
			if field.Attributes.Value != "" {
				body.WriteString(field.Attributes.Value)
				body.WriteString("\n\n")
			}
			continue
		}

		label := field.Attributes.Label
		if label == "" {
			label = field.ID
		}

		body.WriteString(fmt.Sprintf("### %s\n\n", label))

		if value != "" {
			body.WriteString(value)
		} else if field.Attributes.Placeholder != "" {
			body.WriteString(fmt.Sprintf("*%s*", field.Attributes.Placeholder))
		} else {
			body.WriteString("_(no input provided)_")
		}
		body.WriteString("\n\n")
	}

	return body.String()
}

func RenderMarkdownTemplateBody(template *IssueTemplate, values map[string]string) string {
	content := template.Content
	for key, value := range values {
		placeholder := fmt.Sprintf("{{%s}}", key)
		content = strings.ReplaceAll(content, placeholder, value)
	}
	return content
}

// ErrCommentNotOwned is returned when an anonymous comment does not carry the
// ownership hash supplied by the caller.
var ErrCommentNotOwned = errors.New("comment does not belong to the provided token")

// EditAnonymousIssueWithToken updates an anonymous issue's body (and title when
// non-empty). Ownership is enforced by the caller via the thread-author record.
func EditAnonymousIssueWithToken(owner, repo string, number int, title, body string, token string) error {
	token = resolveGitHubToken(token)
	if token == "" {
		return fmt.Errorf("GITHUB_TOKEN not set")
	}

	payload := map[string]string{"body": body + AnonNotice()}
	if strings.TrimSpace(title) != "" {
		payload["title"] = title
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/%d", owner, repo, number)
	req, err := http.NewRequest("PATCH", url, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "gitGost")

	resp, err := githubDo(req, token)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to edit issue: %s", resp.Status)
	}
	return nil
}

// EditAnonymousCommentWithToken replaces an anonymous comment's body after
// verifying that the existing comment carries expectedHash.
func EditAnonymousCommentWithToken(owner, repo string, commentID int64, expectedHash string, body string, token string) error {
	token = resolveGitHubToken(token)
	if token == "" {
		return fmt.Errorf("GITHUB_TOKEN not set")
	}

	commentURL := fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/comments/%d", owner, repo, commentID)
	greq, err := http.NewRequest("GET", commentURL, nil)
	if err != nil {
		return err
	}
	greq.Header.Set("Accept", "application/vnd.github+json")
	greq.Header.Set("User-Agent", "gitGost")
	gresp, err := githubDo(greq, token)
	if err != nil {
		return err
	}
	var existing struct {
		Body string `json:"body"`
	}
	_ = json.NewDecoder(gresp.Body).Decode(&existing)
	gresp.Body.Close()
	if gresp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to fetch comment: %s", gresp.Status)
	}
	if expectedHash == "" || !strings.Contains(existing.Body, "goster-"+expectedHash) {
		return ErrCommentNotOwned
	}

	jsonData, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return err
	}
	preq, err := http.NewRequest("PATCH", commentURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	preq.Header.Set("Accept", "application/vnd.github+json")
	preq.Header.Set("Content-Type", "application/json")
	preq.Header.Set("User-Agent", "gitGost")
	presp, err := githubDo(preq, token)
	if err != nil {
		return err
	}
	defer presp.Body.Close()
	if presp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to edit comment: %s", presp.Status)
	}
	return nil
}

// ErrTemplateNotFound is returned when the requested template does not exist.
var ErrTemplateNotFound = errors.New("template not found")

// ErrInvalidTemplateName is returned for template names that could escape the
// template directory or use an unsupported extension.
var ErrInvalidTemplateName = errors.New("invalid template name")

// validTemplateFilename accepts a bare file name from .github/ISSUE_TEMPLATE
// with a supported extension. Anything containing a path separator is rejected.
func validTemplateFilename(name string) bool {
	if name == "" || len(name) > 255 || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".markdown") ||
		strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".yaml")
}

// IssueFormToMarkdown converts an issue form template into a markdown skeleton
// with one heading per field. Descriptions and placeholders become HTML comments
// so they are visible to the editor but not rendered on submission.
func IssueFormToMarkdown(template *IssueTemplate) string {
	var b strings.Builder
	if template.About != "" {
		b.WriteString(template.About)
		b.WriteString("\n\n")
	}
	for _, field := range template.Body {
		if field.Type == "markdown" {
			if field.Attributes.Value != "" {
				b.WriteString(field.Attributes.Value)
				b.WriteString("\n\n")
			}
			continue
		}
		label := field.Attributes.Label
		if label == "" {
			label = field.ID
		}
		b.WriteString("### ")
		b.WriteString(label)
		b.WriteString("\n\n")
		if d := field.Attributes.Description; d != "" {
			b.WriteString("<!-- " + neutralizeComment(d) + " -->\n\n")
		}
		if p := field.Attributes.Placeholder; p != "" {
			b.WriteString("<!-- e.g. " + neutralizeComment(p) + " -->\n\n")
		}
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// neutralizeComment keeps user-provided text from closing an HTML comment early.
func neutralizeComment(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "--", "- -"), "\n", " ")
}

// GetIssueTemplateMarkdown returns one issue template from .github/ISSUE_TEMPLATE
// as markdown. Markdown templates are returned without front matter; form
// templates are converted with IssueFormToMarkdown.
func GetIssueTemplateMarkdown(owner, repo, filename string) (string, error) {
	if !validTemplateFilename(filename) {
		return "", ErrInvalidTemplateName
	}
	token := tokenpool.NextGitHubToken()
	item, err := githubGetContentItem(owner, repo, ".github/ISSUE_TEMPLATE/"+filename, token)
	if err != nil {
		return "", err
	}
	if item == nil || item.Type != "file" {
		return "", ErrTemplateNotFound
	}
	raw := githubDecodeContent(item)
	if raw == "" {
		return "", ErrTemplateNotFound
	}
	lower := strings.ToLower(filename)
	if strings.HasSuffix(lower, ".md") || strings.HasSuffix(lower, ".markdown") {
		tmpl := parseMarkdownIssueTemplate(*item, raw)
		return tmpl.Content + "\n", nil
	}
	tmpl := parseIssueFormTemplate(*item, raw)
	return IssueFormToMarkdown(&tmpl), nil
}

// pullRequestTemplatePaths lists the locations GitHub checks for a PR template,
// in the order GitHub uses them.
var pullRequestTemplatePaths = []string{
	".github/PULL_REQUEST_TEMPLATE.md",
	".github/pull_request_template.md",
	"docs/PULL_REQUEST_TEMPLATE.md",
	"docs/pull_request_template.md",
	"PULL_REQUEST_TEMPLATE.md",
	"pull_request_template.md",
}

// GetPullRequestTemplate returns the repository's single pull request template.
// Multi-template directories (.github/PULL_REQUEST_TEMPLATE/) are not supported.
func GetPullRequestTemplate(owner, repo string) (string, error) {
	token := tokenpool.NextGitHubToken()
	for _, p := range pullRequestTemplatePaths {
		item, err := githubGetContentItem(owner, repo, p, token)
		if err != nil {
			return "", err
		}
		if item == nil || item.Type != "file" {
			continue
		}
		raw := githubDecodeContent(item)
		if strings.TrimSpace(raw) == "" {
			continue
		}
		return strings.TrimSpace(raw) + "\n", nil
	}
	return "", ErrTemplateNotFound
}
