package github

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
)

var attachmentTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".svg":  "image/svg+xml",
	".mp4":  "video/mp4",
	".mov":  "video/quicktime",
	".webm": "video/webm",
}

func AttachmentContentType(filename string) (string, bool) {
	base := filepath.Base(filename)
	ext := strings.ToLower(filepath.Ext(base))
	if base == ext {
		return "", false
	}
	ct, ok := attachmentTypes[ext]
	return ct, ok
}

func AttachmentMarkdown(filename, assetURL string) string {
	ct, _ := AttachmentContentType(filename)
	if strings.HasPrefix(ct, "image/") {
		return "![](" + assetURL + ")"
	}
	return assetURL
}

func UploadAttachment(owner, repo, filename, contentType string, data []byte, tokenOverride string) (string, error) {
	token := resolveGitHubToken(tokenOverride)
	if token == "" {
		return "", fmt.Errorf("GITHUB_TOKEN not set")
	}

	repoReq, err := http.NewRequest("GET", fmt.Sprintf("https://api.github.com/repos/%s/%s", owner, repo), nil)
	if err != nil {
		return "", err
	}
	repoReq.Header.Set("Accept", "application/vnd.github+json")
	repoResp, err := githubDo(repoReq, token)
	if err != nil {
		return "", err
	}
	defer repoResp.Body.Close()
	if repoResp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to get repository: %s", repoResp.Status)
	}
	var repoInfo struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(repoResp.Body).Decode(&repoInfo); err != nil {
		return "", err
	}

	uploadURL := fmt.Sprintf("https://uploads.github.com/user-attachments/assets?name=%s&content_type=%s&repository_id=%d",
		url.QueryEscape(filename), url.QueryEscape(contentType), repoInfo.ID)
	req, err := http.NewRequest("POST", uploadURL, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := githubDo(req, token)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("failed to upload attachment: %s: %s", resp.Status, strings.TrimSpace(string(body)))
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
	return result.URL, nil
}
