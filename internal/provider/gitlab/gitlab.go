package gitlab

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

	"github.com/livrasand/gitGost/internal/github"
	"github.com/livrasand/gitGost/internal/provider"
)

var httpClient = &http.Client{Timeout: 60 * time.Second}

func ExtractMRIID(mrURL string) int {
	trimmed := strings.TrimPrefix(mrURL, "https://gitlab.com/")
	parts := strings.Split(trimmed, "/-/merge_requests/")
	if len(parts) != 2 {
		return 0
	}
	n, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0
	}
	return n
}

type GitLabProvider struct{}

func New() *GitLabProvider {
	return &GitLabProvider{}
}

func (p *GitLabProvider) Name() string {
	return "GitLab"
}

func (p *GitLabProvider) TokenEnvVar() string {
	return "GITLAB_TOKEN"
}

func (p *GitLabProvider) UploadAttachment(owner, repo, filename string, data []byte) (string, error) {
	t := token()
	if t == "" {
		return "", fmt.Errorf("GITLAB_TOKEN not set")
	}

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	fw, err := w.CreateFormFile("file", filename)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(data); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}

	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/uploads", projectID(owner, repo))
	req, err := http.NewRequest("POST", apiURL, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	authHeader(req)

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
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.URL == "" {
		return "", fmt.Errorf("upload response missing url")
	}
	if strings.HasPrefix(result.URL, "http://") || strings.HasPrefix(result.URL, "https://") {
		return result.URL, nil
	}
	return "https://gitlab.com" + result.URL, nil
}

func (p *GitLabProvider) CloneURL(owner, repo string) string {
	return "https://gitlab.com/" + owner + "/" + repo + ".git"
}

func (p *GitLabProvider) PushURL(forkOwner, repo string) string {
	return "https://gitlab.com/" + forkOwner + "/" + repo + ".git"
}

func projectID(owner, repo string) string {
	return url.PathEscape(owner + "/" + repo)
}

func token() string {
	return os.Getenv("GITLAB_TOKEN")
}

func authHeader(req *http.Request) {
	t := token()
	if t != "" {
		req.Header.Set("PRIVATE-TOKEN", t)
	}
}

func (p *GitLabProvider) ForkRepo(owner, repo string) (string, error) {
	t := token()
	if t == "" {
		return "", fmt.Errorf("GITLAB_TOKEN not set")
	}

	userReq, err := http.NewRequest("GET", "https://gitlab.com/api/v4/user", nil)
	if err != nil {
		return "", err
	}
	authHeader(userReq)
	userResp, err := httpClient.Do(userReq)
	if err != nil {
		return "", err
	}
	defer userResp.Body.Close()

	var user struct {
		Username string `json:"username"`
	}
	if err := json.NewDecoder(userResp.Body).Decode(&user); err != nil {
		return "", err
	}
	if user.Username == "" {
		return "", fmt.Errorf("could not get GitLab username")
	}

	forkOwner := user.Username

	checkURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s", projectID(forkOwner, repo))
	checkReq, err := http.NewRequest("GET", checkURL, nil)
	if err != nil {
		return "", err
	}
	authHeader(checkReq)
	checkResp, err := httpClient.Do(checkReq)
	if err != nil {
		return "", err
	}
	checkResp.Body.Close()
	if checkResp.StatusCode == http.StatusOK {
		return forkOwner, nil
	}

	forkURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/fork", projectID(owner, repo))
	forkReq, err := http.NewRequest("POST", forkURL, nil)
	if err != nil {
		return "", err
	}
	authHeader(forkReq)
	forkReq.Header.Set("Content-Type", "application/json")

	forkResp, err := httpClient.Do(forkReq)
	if err != nil {
		return "", err
	}
	defer forkResp.Body.Close()

	if forkResp.StatusCode != http.StatusCreated && forkResp.StatusCode != http.StatusAccepted {
		return "", fmt.Errorf("failed to fork GitLab project: %s", forkResp.Status)
	}

	return forkOwner, nil
}

// upstreamProjectID resolves the numeric GitLab project ID for owner/repo.
// GitLab's merge request API expects numeric IDs for target_project_id.
func upstreamProjectID(owner, repo string) (int64, error) {
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s", projectID(owner, repo))
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return 0, err
	}
	authHeader(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("failed to look up GitLab project %s/%s: %s", owner, repo, resp.Status)
	}

	var project struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&project); err != nil {
		return 0, err
	}
	if project.ID == 0 {
		return 0, fmt.Errorf("could not resolve GitLab project ID for %s/%s", owner, repo)
	}
	return project.ID, nil
}

func (p *GitLabProvider) CreateMR(owner, repo, branch, forkOwner, commitMessage string) (string, error) {
	t := token()
	if t == "" {
		return "", fmt.Errorf("GITLAB_TOKEN not set")
	}

	targetID, err := upstreamProjectID(owner, repo)
	if err != nil {
		return "", err
	}

	// Cross-project MRs are created on the source (fork) project, which holds
	// the pushed branch, and point at the upstream via target_project_id.
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/merge_requests", projectID(forkOwner, repo))

	mrBody := commitMessage + github.AnonNotice()

	payload := map[string]interface{}{
		"source_branch":       branch,
		"target_branch":       "main",
		"target_project_id":   targetID,
		"title":               "Anonymous contribution via gitGost",
		"description":         mrBody,
		"allow_collaboration": true,
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}
	authHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		var errResp struct {
			Message interface{} `json:"message"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&errResp)
		return "", fmt.Errorf("failed to create GitLab MR: %s: %v", resp.Status, errResp.Message)
	}

	var result struct {
		WebURL string `json:"web_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	return result.WebURL, nil
}

func (p *GitLabProvider) GetRefs(owner, repo string) ([]provider.Ref, error) {
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/branches", projectID(owner, repo))
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return nil, err
	}
	authHeader(req)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get GitLab refs: %s", resp.Status)
	}

	var branches []struct {
		Name   string `json:"name"`
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&branches); err != nil {
		return nil, err
	}

	refs := make([]provider.Ref, len(branches))
	for i, b := range branches {
		refs[i] = provider.Ref{
			Ref: "refs/heads/" + b.Name,
			SHA: b.Commit.ID,
		}
	}
	return refs, nil
}

func (p *GitLabProvider) GetExistingMR(owner, repo, forkOwner, branchName string) (string, bool, error) {
	t := token()
	if t == "" {
		return "", false, fmt.Errorf("GITLAB_TOKEN not set")
	}

	branchURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/branches/%s",
		projectID(forkOwner, repo), url.PathEscape(branchName))
	branchReq, err := http.NewRequest("GET", branchURL, nil)
	if err != nil {
		return "", false, err
	}
	authHeader(branchReq)

	branchResp, err := httpClient.Do(branchReq)
	if err != nil {
		return "", false, err
	}
	branchResp.Body.Close()

	if branchResp.StatusCode != http.StatusOK {
		return "", false, nil
	}

	mrListURL := fmt.Sprintf(
		"https://gitlab.com/api/v4/projects/%s/merge_requests?state=opened&source_branch=%s&per_page=1",
		projectID(owner, repo), url.QueryEscape(branchName),
	)
	mrReq, err := http.NewRequest("GET", mrListURL, nil)
	if err != nil {
		return "", true, err
	}
	authHeader(mrReq)

	mrResp, err := httpClient.Do(mrReq)
	if err != nil {
		return "", true, err
	}
	defer mrResp.Body.Close()

	if mrResp.StatusCode != http.StatusOK {
		return "", true, fmt.Errorf("failed to list GitLab MRs: %s", mrResp.Status)
	}

	var mrs []struct {
		WebURL string `json:"web_url"`
	}
	if err := json.NewDecoder(mrResp.Body).Decode(&mrs); err != nil {
		return "", true, err
	}

	if len(mrs) == 0 {
		return "", true, nil
	}
	return mrs[0].WebURL, true, nil
}

func (p *GitLabProvider) CloseMRByURL(mrURL string) error {
	t := token()
	if t == "" {
		return fmt.Errorf("GITLAB_TOKEN not set")
	}

	trimmed := strings.TrimPrefix(mrURL, "https://gitlab.com/")
	parts := strings.Split(trimmed, "/-/merge_requests/")
	if len(parts) != 2 {
		return fmt.Errorf("invalid GitLab MR URL: %s", mrURL)
	}
	projectPath := parts[0]
	iid := parts[1]

	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/merge_requests/%s",
		url.PathEscape(projectPath), iid)

	payload, err := json.Marshal(map[string]string{"state_event": "close"})
	if err != nil {
		return err
	}

	req, err := http.NewRequest("PUT", apiURL, bytes.NewBuffer(payload))
	if err != nil {
		return err
	}
	authHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to close GitLab MR %s: status %s", mrURL, resp.Status)
	}
	return nil
}

func (p *GitLabProvider) GetRepoPolicy(owner, repo string) (*provider.RepoPolicy, error) {
	t := token()
	for _, filename := range []string{".gitgost.yml", ".gitgost", "gitgost.yml"} {
		apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/files/%s/raw",
			projectID(owner, repo), filename)
		req, err := http.NewRequest("GET", apiURL, nil)
		if err != nil {
			continue
		}
		if t != "" {
			authHeader(req)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			continue
		}
		var buf bytes.Buffer
		buf.ReadFrom(resp.Body)
		resp.Body.Close()
		return provider.ParseRepoPolicy(buf.Bytes()), nil
	}
	return provider.ParseRepoPolicy(nil), nil
}

func (p *GitLabProvider) CreateAnonymousIssue(owner, repo, title, body string, labels []string) (string, int, error) {
	t := token()
	if t == "" {
		return "", 0, fmt.Errorf("GITLAB_TOKEN not set")
	}

	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues", projectID(owner, repo))

	payload := map[string]interface{}{
		"title":       title,
		"description": body + github.AnonNotice(),
	}
	if len(labels) > 0 {
		payload["labels"] = strings.Join(labels, ",")
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", 0, err
	}

	req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", 0, err
	}
	authHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden {
		return "", 0, fmt.Errorf("issues are disabled or not accessible in this GitLab repository")
	}
	if resp.StatusCode != http.StatusCreated {
		return "", 0, fmt.Errorf("failed to create GitLab issue: %s", resp.Status)
	}

	var result struct {
		IID    int    `json:"iid"`
		WebURL string `json:"web_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", 0, err
	}
	return result.WebURL, result.IID, nil
}

func (p *GitLabProvider) CreateAnonymousComment(owner, repo string, number int, body string) (string, error) {
	t := token()
	if t == "" {
		return "", fmt.Errorf("GITLAB_TOKEN not set")
	}

	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%d/notes", projectID(owner, repo), number)

	jsonData, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}
	authHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("failed to create GitLab issue note: %s", resp.Status)
	}

	var result struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	return fmt.Sprintf("https://gitlab.com/%s/%s/-/issues/%d#note_%d", owner, repo, number, result.ID), nil
}

func (p *GitLabProvider) CreateAnonymousDiscussionComment(owner, repo string, number int, body string) (string, error) {
	return "", fmt.Errorf("GitLab does not support GitHub Discussions")
}

func (p *GitLabProvider) CreateAnonymousPRComment(owner, repo string, number int, body string) (string, error) {
	t := token()
	if t == "" {
		return "", fmt.Errorf("GITLAB_TOKEN not set")
	}

	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/merge_requests/%d/notes", projectID(owner, repo), number)

	jsonData, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return "", err
	}
	authHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("failed to create GitLab MR note: %s", resp.Status)
	}

	var result struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	return fmt.Sprintf("https://gitlab.com/%s/%s/-/merge_requests/%d#note_%d", owner, repo, number, result.ID), nil
}

func (p *GitLabProvider) GetMRStatus(owner, repo string, number int) (*provider.MRStatus, error) {
	t := token()
	if t == "" {
		return nil, fmt.Errorf("GITLAB_TOKEN not set")
	}

	pid := projectID(owner, repo)

	mrURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/merge_requests/%d", pid, number)
	mrReq, _ := http.NewRequest("GET", mrURL, nil)
	authHeader(mrReq)
	mrResp, err := httpClient.Do(mrReq)
	if err != nil {
		return nil, err
	}
	defer mrResp.Body.Close()

	if mrResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitLab API returned status %d", mrResp.StatusCode)
	}

	var mr struct {
		State     string `json:"state"`
		Title     string `json:"title"`
		UpdatedAt string `json:"updated_at"`
	}
	if err := json.NewDecoder(mrResp.Body).Decode(&mr); err != nil {
		return nil, err
	}

	nextNotePageURL := func(linkHeader string) string {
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

	type note struct {
		ID     int    `json:"id"`
		Body   string `json:"body"`
		Author struct {
			Username string `json:"username"`
		} `json:"author"`
		CreatedAt string `json:"created_at"`
		System    bool   `json:"system"`
	}

	var allNotes []note
	notesURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/merge_requests/%d/notes?per_page=100&sort=desc", pid, number)
	for notesURL != "" {
		notesReq, _ := http.NewRequest("GET", notesURL, nil)
		authHeader(notesReq)
		notesResp, err := httpClient.Do(notesReq)
		if err != nil {
			if len(allNotes) == 0 {
				return &provider.MRStatus{
					State: mr.State, Title: mr.Title, Number: number,
					Comments: 0, UpdatedAt: mr.UpdatedAt, Events: []provider.Event{},
				}, nil
			}
			break
		}

		var page []note
		if err := json.NewDecoder(notesResp.Body).Decode(&page); err != nil {
			notesResp.Body.Close()
			if len(allNotes) == 0 {
				page = []note{}
			} else {
				break
			}
		}
		notesResp.Body.Close()

		allNotes = append(allNotes, page...)
		notesURL = nextNotePageURL(notesResp.Header.Get("Link"))
	}

	comments := 0
	events := make([]provider.Event, 0, len(allNotes)+8)
	for _, n := range allNotes {
		eventType := "comment"
		if n.System {
			eventType = "system"
		}
		ev := provider.Event{
			Type: eventType, Author: n.Author.Username,
			Body: n.Body, CreatedAt: n.CreatedAt,
		}
		ev.Summarize()
		events = append(events, ev)
		if !n.System {
			comments++
		}
	}

	for _, se := range fetchMRStateEvents(pid, number) {
		ev := provider.Event{
			Type:      se.Action,
			Author:    se.User.Username,
			CreatedAt: se.CreatedAt,
			Summary:   se.User.Username + " " + stateEventVerb(se.Action),
		}
		if ev.Summary == "" {
			ev.Summarize()
		}
		events = append(events, ev)
	}
	provider.SortEvents(events)

	return &provider.MRStatus{
		State: mr.State, Title: mr.Title, Number: number,
		Comments: comments, UpdatedAt: mr.UpdatedAt, Events: events,
	}, nil
}

func stateEventVerb(action string) string {
	switch action {
	case "opened":
		return "opened the merge request"
	case "closed":
		return "closed the merge request"
	case "reopened":
		return "reopened the merge request"
	case "merged":
		return "merged the merge request"
	case "approved":
		return "approved the changes"
	case "unapproved":
		return "removed their approval"
	default:
		return ""
	}
}

type gitlabStateEvent struct {
	Action    string `json:"action"`
	CreatedAt string `json:"created_at"`
	User      struct {
		Username string `json:"username"`
	} `json:"user"`
}

func fetchMRStateEvents(pid string, number int) []gitlabStateEvent {
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/merge_requests/%d/resource_state_events?per_page=100", pid, number)
	var all []gitlabStateEvent
	for url != "" {
		req, _ := http.NewRequest("GET", url, nil)
		authHeader(req)
		resp, err := httpClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			if resp != nil {
				resp.Body.Close()
			}
			break
		}
		var page []gitlabStateEvent
		err = json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil {
			break
		}
		all = append(all, page...)
		url = nextPageFromLink(resp.Header.Get("Link"))
	}
	return all
}

func nextPageFromLink(linkHeader string) string {
	if linkHeader == "" {
		return ""
	}
	for _, part := range strings.Split(linkHeader, ",") {
		part = strings.TrimSpace(part)
		if strings.Contains(part, `rel="next"`) {
			start := strings.Index(part, "<")
			end := strings.Index(part, ">")
			if start != -1 && end != -1 && end > start {
				return part[start+1 : end]
			}
		}
	}
	return ""
}

func (p *GitLabProvider) IsRepoVerified(owner, repo string) bool {
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/files/.gitgost.yml/raw",
		projectID(owner, repo))
	resp, err := http.Get(apiURL)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (p *GitLabProvider) CloseAnonymousIssue(owner, repo string, number int, reason string, duplicateOf int) error {
	t := token()
	if t == "" {
		return fmt.Errorf("GITLAB_TOKEN not set")
	}
	payload := map[string]any{"state_event": "close"}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%d", projectID(owner, repo), number)
	req, err := http.NewRequest("PUT", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	authHeader(req)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to close GitLab issue: %s", resp.Status)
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
		_, _ = p.CreateAnonymousComment(owner, repo, number, note)
	}
	return nil
}

func (p *GitLabProvider) DeleteAnonymousIssue(owner, repo string, number int) error {
	t := token()
	if t == "" {
		return fmt.Errorf("GITLAB_TOKEN not set")
	}
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%d", projectID(owner, repo), number)
	req, err := http.NewRequest("DELETE", apiURL, nil)
	if err != nil {
		return err
	}
	authHeader(req)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		_ = b
		return fmt.Errorf("failed to delete GitLab issue: %s", resp.Status)
	}
	return nil
}

func (p *GitLabProvider) DeleteAnonymousComment(owner, repo string, number int, commentURL string, expectedHash string) error {
	t := token()
	if t == "" {
		return fmt.Errorf("GITLAB_TOKEN not set")
	}
	noteID, err := extractGitLabNoteID(commentURL)
	if err != nil {
		return err
	}
	// Fetch note to verify hash ownership.
	getURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%d/notes/%d", projectID(owner, repo), number, noteID)
	greq, err := http.NewRequest("GET", getURL, nil)
	if err != nil {
		return err
	}
	authHeader(greq)
	gresp, err := httpClient.Do(greq)
	if err != nil {
		return err
	}
	var note struct {
		Body string `json:"body"`
	}
	_ = json.NewDecoder(gresp.Body).Decode(&note)
	gresp.Body.Close()
	if gresp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to fetch GitLab note: %s", gresp.Status)
	}
	if expectedHash == "" || !strings.Contains(note.Body, "goster-"+expectedHash) {
		return fmt.Errorf("comment does not belong to the provided token")
	}

	dreq, err := http.NewRequest("DELETE", getURL, nil)
	if err != nil {
		return err
	}
	authHeader(dreq)
	dresp, err := httpClient.Do(dreq)
	if err != nil {
		return err
	}
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusNoContent && dresp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to delete GitLab comment: %s", dresp.Status)
	}
	return nil
}

func extractGitLabNoteID(commentURL string) (int64, error) {
	u := strings.TrimSpace(commentURL)
	if u == "" {
		return 0, fmt.Errorf("comment_url is required")
	}
	// web url: ...#note_12345
	if idx := strings.Index(u, "#note_"); idx >= 0 {
		idStr := strings.TrimSpace(u[idx+len("#note_"):])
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
	return 0, fmt.Errorf("invalid GitLab comment URL")
}

func (p *GitLabProvider) EditAnonymousIssue(owner, repo string, number int, title, body, _ string) error {
	if token() == "" {
		return fmt.Errorf("GITLAB_TOKEN not set")
	}
	payload := map[string]string{"description": body + github.AnonNotice()}
	if strings.TrimSpace(title) != "" {
		payload["title"] = title
	}
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%d", projectID(owner, repo), number)
	req, err := http.NewRequest("PUT", apiURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	authHeader(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to edit GitLab issue: %s", resp.Status)
	}
	return nil
}

func (p *GitLabProvider) EditAnonymousComment(owner, repo string, number int, commentID int64, expectedHash, body, _ string) error {
	if token() == "" {
		return fmt.Errorf("GITLAB_TOKEN not set")
	}
	noteURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%d/notes/%d", projectID(owner, repo), number, commentID)

	greq, err := http.NewRequest("GET", noteURL, nil)
	if err != nil {
		return err
	}
	authHeader(greq)
	gresp, err := httpClient.Do(greq)
	if err != nil {
		return err
	}
	var existing struct {
		Body string `json:"body"`
	}
	_ = json.NewDecoder(gresp.Body).Decode(&existing)
	gresp.Body.Close()
	if gresp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to fetch GitLab note: %s", gresp.Status)
	}
	if expectedHash == "" || !strings.Contains(existing.Body, "goster-"+expectedHash) {
		return github.ErrCommentNotOwned
	}

	jsonData, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return err
	}
	preq, err := http.NewRequest("PUT", noteURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}
	authHeader(preq)
	preq.Header.Set("Content-Type", "application/json")
	presp, err := httpClient.Do(preq)
	if err != nil {
		return err
	}
	defer presp.Body.Close()
	if presp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to edit GitLab comment: %s", presp.Status)
	}
	return nil
}
