package http

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/livrasand/gitGost/internal/clientip"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/livrasand/gitGost/internal/database"
	"github.com/livrasand/gitGost/internal/git"
	giteaconf "github.com/livrasand/gitGost/internal/gitea"
	"github.com/livrasand/gitGost/internal/github"
	"github.com/livrasand/gitGost/internal/provider"
	cbprovider "github.com/livrasand/gitGost/internal/provider/codeberg"
	gtprovider "github.com/livrasand/gitGost/internal/provider/gitea"
	ghprovider "github.com/livrasand/gitGost/internal/provider/github"
	glprovider "github.com/livrasand/gitGost/internal/provider/gitlab"
	"github.com/livrasand/gitGost/internal/tokenpool"
	"github.com/livrasand/gitGost/internal/utils"

	"github.com/gin-gonic/gin"
)

func doGitHubWithTokenRotation(client *http.Client, buildRequest func(string) (*http.Request, error), fallbackToken string) (*http.Response, error) {
	tokens := tokenpool.GitHubTokens()
	if len(tokens) == 0 {
		req, err := buildRequest(fallbackToken)
		if err != nil {
			return nil, err
		}
		return client.Do(req)
	}

	var resp *http.Response
	for attempt := 0; attempt < len(tokens); attempt++ {
		token := tokenpool.NextGitHubToken()
		req, err := buildRequest(token)
		if err != nil {
			return nil, err
		}
		resp, err = client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized {
			if fallbackToken == "" || (token == fallbackToken && attempt == len(tokens)-1) {
				return resp, nil
			}
			resp.Body.Close()
			continue
		}
		if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
			return resp, nil
		}

		tokenpool.MarkGitHubRateLimited(token, resp.Header.Get("X-RateLimit-Reset"))
		resp.Body.Close()
	}

	if fallbackToken != "" {
		for _, token := range tokens {
			if token == fallbackToken {
				return resp, nil
			}
		}
		req, err := buildRequest(fallbackToken)
		if err != nil {
			return nil, err
		}
		return client.Do(req)
	}

	return resp, nil
}

func clientGitHubToken(c *gin.Context) string {
	auth := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(auth) >= len("token ") && strings.EqualFold(auth[:len("token ")], "token ") {
		return strings.TrimSpace(auth[len("token "):])
	}
	if len(auth) >= len("Bearer ") && strings.EqualFold(auth[:len("Bearer ")], "Bearer ") {
		return strings.TrimSpace(auth[len("Bearer "):])
	}
	return ""
}

const (
	karmaStoreMax           = 10000
	reportStoreMax          = 10000
	blockedStoreMax         = 10000
	flaggedStoreMax         = 10000
	badgeCacheMax           = 10000
	rateLimitStoreMax       = 10000
	reportRateLimitStoreMax = 10000
	actionTokenMax          = 10000
	reportTokenMax          = 10000
)

type boundedEntry[V any] struct {
	value V
	at    time.Time
}

type boundedMap[V any] struct {
	mu      sync.Mutex
	data    map[string]boundedEntry[V]
	maxSize int
	ttl     time.Duration
}

var (
	boundedMapJanitorsMu  sync.Mutex
	boundedMapJanitors    []func()
	boundedMapJanitorOnce sync.Once
)

func newBoundedMap[V any](maxSize int, ttl time.Duration) *boundedMap[V] {
	m := &boundedMap[V]{
		data:    make(map[string]boundedEntry[V]),
		maxSize: maxSize,
		ttl:     ttl,
	}
	boundedMapJanitorsMu.Lock()
	boundedMapJanitors = append(boundedMapJanitors, m.PruneExpired)
	boundedMapJanitorsMu.Unlock()
	return m
}

func (m *boundedMap[V]) Get(key string) (V, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.data[key]
	if !ok {
		var zero V
		return zero, false
	}
	if m.ttl > 0 && time.Since(e.at) > m.ttl {
		delete(m.data, key)
		var zero V
		return zero, false
	}
	e.at = time.Now()
	m.data[key] = e
	return e.value, true
}

func (m *boundedMap[V]) Peek(key string) (V, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.data[key]
	if !ok {
		var zero V
		return zero, false
	}
	if m.ttl > 0 && time.Since(e.at) > m.ttl {
		delete(m.data, key)
		var zero V
		return zero, false
	}
	return e.value, true
}

func (m *boundedMap[V]) Set(key string, value V) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	_, exists := m.data[key]
	needed := 1
	if exists {
		needed = 0
	}
	m.evictOldestLocked(needed)
	m.data[key] = boundedEntry[V]{value: value, at: now}
}

func (m *boundedMap[V]) Update(key string, fn func(V, bool) V) V {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	old, ok := m.data[key]
	present := false
	var oldVal V
	if ok {
		if m.ttl > 0 && now.Sub(old.at) > m.ttl {
			delete(m.data, key)
		} else {
			present = true
			oldVal = old.value
		}
	}
	needed := 1
	if present {
		needed = 0
	}
	m.evictOldestLocked(needed)
	newVal := fn(oldVal, present)
	m.data[key] = boundedEntry[V]{value: newVal, at: now}
	return newVal
}

func (m *boundedMap[V]) Delete(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
}

func (m *boundedMap[V]) Range(fn func(key string, value V) bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.data {
		if m.ttl > 0 && time.Since(e.at) > m.ttl {
			continue
		}
		if !fn(k, e.value) {
			break
		}
	}
}

func (m *boundedMap[V]) PruneExpired() {
	if m.ttl <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	for key, entry := range m.data {
		if now.Sub(entry.at) > m.ttl {
			delete(m.data, key)
		}
	}
}

func startBoundedMapJanitor() {
	boundedMapJanitorOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				boundedMapJanitorsMu.Lock()
				janitors := append([]func(){}, boundedMapJanitors...)
				boundedMapJanitorsMu.Unlock()
				for _, janitor := range janitors {
					janitor()
				}
			}
		}()
	})
}

func (m *boundedMap[V]) evictOldestLocked(needed int) {
	if m.maxSize <= 0 {
		return
	}
	for len(m.data)+needed > m.maxSize {
		var oldestKey string
		var oldestAt time.Time
		first := true
		for k, e := range m.data {
			if first || e.at.Before(oldestAt) {
				oldestKey = k
				oldestAt = e.at
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(m.data, oldestKey)
	}
}

func windowAdd(store *boundedMap[[]time.Time], ip string, now time.Time, window time.Duration, max int) int {
	count := store.Update(ip, func(times []time.Time, ok bool) []time.Time {
		cutoff := now.Add(-window)
		valid := make([]time.Time, 0, max+1)
		for _, t := range times {
			if t.After(cutoff) {
				valid = append(valid, t)
			}
		}
		valid = append(valid, now)
		if len(valid) > max+1 {
			n := max + 1
			tmp := make([]time.Time, n)
			copy(tmp, valid[len(valid)-n:])
			valid = tmp
		}
		return valid
	})
	return len(count)
}

type reportState struct {
	Count int
	First time.Time
	IPs   map[string]time.Time
}

func providerFromPath(path string) provider.Provider {
	if strings.HasPrefix(path, "/v1/gl/") {
		return glprovider.New()
	}
	if strings.HasPrefix(path, "/v1/cb/") {
		return cbprovider.New()
	}
	if strings.HasPrefix(path, "/v1/gt/") {
		return gtprovider.New()
	}
	return ghprovider.New()
}

func providerSlugFromPath(path string) string {
	segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(segments) >= 2 {
		switch segments[1] {
		case "gh", "gl", "cb", "gt":
			return segments[1]
		}
	}
	return ""
}

func repoActionAllowed(c *gin.Context, action string) (*provider.RepoPolicy, bool) {
	owner := c.Param("owner")
	repo := c.Param("repo")
	prov := providerFromPath(c.Request.URL.Path)
	policy, err := prov.GetRepoPolicy(owner, repo)
	if err != nil || policy == nil {
		return &provider.RepoPolicy{
			Navigation:   true,
			Issues:       true,
			Comments:     true,
			PullRequests: true,
		}, true
	}
	if policy.DenyAll {
		return policy, false
	}
	return policy, policy.Allows(action)
}

func policyRejected(c *gin.Context, action string) bool {
	policy, allowed := repoActionAllowed(c, action)
	if allowed {
		return false
	}
	c.JSON(http.StatusForbidden, gin.H{
		"error":  "repository maintainer has disabled this anonymous contribution type",
		"action": action,
		"policy": gin.H{
			"navigation":    policy.Navigation,
			"issues":        policy.Issues,
			"comments":      policy.Comments,
			"pull_requests": policy.PullRequests,
		},
	})
	return true
}

const anonymousFriendlyBadgeSVG = `<svg xmlns="http://www.w3.org/2000/svg" width="180" height="20" viewBox="0 0 180 20">
  <rect width="180" height="20" fill="#4CAF50" rx="3"/>
  <text x="90" y="14" fill="#ffffff" font-family="Arial, sans-serif" font-size="12" text-anchor="middle">Anonymous Contributor Friendly</text>
</svg>`

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func WritePktLine(w io.Writer, data string) error {
	if data == "" {
		_, err := w.Write([]byte("0000"))
		return err
	}

	length := len(data) + 4
	_, err := fmt.Fprintf(w, "%04x%s", length, data)
	return err
}

func WriteSidebandLine(w io.Writer, band byte, message string) error {
	if message == "" {
		return nil
	}
	if !strings.HasSuffix(message, "\n") {
		message += "\n"
	}

	data := append([]byte{band}, []byte(message)...)
	length := len(data) + 4

	_, err := fmt.Fprintf(w, "%04x", length)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// WriteSidebandPktLine sends a git pkt-line as sideband band 1 payload.
// Use this for receive-pack report-status lines (e.g. "unpack ok", "ok refs/heads/main")
// when side-band-64k is in use.
func WriteSidebandPktLine(w io.Writer, band byte, data string) error {
	var pkt bytes.Buffer
	if err := WritePktLine(&pkt, data); err != nil {
		return err
	}
	payload := append([]byte{band}, pkt.Bytes()...)
	length := len(payload) + 4
	if _, err := fmt.Fprintf(w, "%04x", length); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func WriteSidebandFlush(w io.Writer, band byte) error {
	// Flush pkt "0000" wrapped in sideband.
	payload := []byte{band, '0', '0', '0', '0'}
	length := len(payload) + 4
	if _, err := fmt.Fprintf(w, "%04x", length); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func startSidebandKeepAlive(w http.ResponseWriter, message string, interval time.Duration) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				var buf bytes.Buffer
				WriteSidebandLine(&buf, 2, message)
				if _, err := w.Write(buf.Bytes()); err != nil {
					return
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(done) })
		<-stopped
	}
}

func ReceivePackDiscoveryHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")

	prov := providerFromPath(c.Request.URL.Path)
	refs, err := prov.GetRefs(owner, repo)
	if err != nil {
		utils.Log("Error getting refs: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get refs"})
		return
	}

	var advertisement bytes.Buffer

	serviceLine := "# service=git-receive-pack\n"
	WritePktLine(&advertisement, serviceLine)
	WritePktLine(&advertisement, "")

	capabilities := "report-status delete-refs side-band-64k quiet ofs-delta push-options"

	first := true
	for _, ref := range refs {
		if strings.HasPrefix(ref.Ref, "refs/heads/") || strings.HasPrefix(ref.Ref, "refs/tags/") {
			line := fmt.Sprintf("%s %s", ref.SHA, ref.Ref)
			if first {
				line += "\x00" + capabilities
				first = false
			}
			line += "\n"
			WritePktLine(&advertisement, line)
		}
	}

	if first {
		line := fmt.Sprintf("0000000000000000000000000000000000000000 capabilities^{}\x00%s\n", capabilities)
		WritePktLine(&advertisement, line)
	}

	WritePktLine(&advertisement, "")

	c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
	c.Writer.WriteHeader(http.StatusOK)
	c.Writer.Write(advertisement.Bytes())
}

func ReceivePackHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")

	fmt.Printf("DEBUG: ReceivePackHandler called for %s/%s\n", owner, repo)

	if c.GetHeader("Expect") == "100-continue" {
		c.Writer.WriteHeader(http.StatusContinue)
	}

	if isPanicMode() {
		c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		c.Writer.WriteHeader(http.StatusOK)
		var errResp bytes.Buffer
		WriteSidebandLine(&errResp, 2, "remote: ")
		WriteSidebandLine(&errResp, 2, "remote: SERVICE TEMPORARILY SUSPENDED")
		WriteSidebandLine(&errResp, 2, "remote: ")
		WriteSidebandLine(&errResp, 2, "remote: The panic button has been activated. The service has been")
		WriteSidebandLine(&errResp, 2, "remote: temporarily suspended due to detected bot activity")
		WriteSidebandLine(&errResp, 2, "remote: sending mass PRs. Please try again in 15 minutes.")
		WriteSidebandLine(&errResp, 2, "remote: ")
		WriteSidebandLine(&errResp, 3, "push rejected: service temporarily suspended")
		WritePktLine(&errResp, "")
		c.Writer.Write(errResp.Bytes())
		return
	}

	identityToken := strings.TrimSpace(c.GetHeader("X-GitGost-Identity"))
	if identityToken != "" {
		identity, _, err := identityFromRequest(c, identityToken)
		if err != nil {
			c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
			c.Writer.WriteHeader(http.StatusOK)
			var errResp bytes.Buffer
			WriteSidebandLine(&errResp, 3, "push rejected: identity check failed")
			WritePktLine(&errResp, "")
			c.Writer.Write(errResp.Bytes())
			return
		}
		if identity == nil {
			c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
			c.Writer.WriteHeader(http.StatusOK)
			var errResp bytes.Buffer
			WriteSidebandLine(&errResp, 3, "push rejected: invalid identity token")
			WritePktLine(&errResp, "")
			c.Writer.Write(errResp.Bytes())
			return
		}
		publicHash, err := publicHashForRepo(c.Request.Context(), identity, owner, repo)
		if err != nil {
			c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
			c.Writer.WriteHeader(http.StatusOK)
			var errResp bytes.Buffer
			WriteSidebandLine(&errResp, 3, "push rejected: identity check failed")
			WritePktLine(&errResp, "")
			c.Writer.Write(errResp.Bytes())
			return
		}
		if identity.Status == "blocked" {
			c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
			c.Writer.WriteHeader(http.StatusOK)
			var errResp bytes.Buffer
			WriteSidebandLine(&errResp, 2, "remote: ")
			WriteSidebandLine(&errResp, 2, "remote: You have been blocked by gitGost.")
			if publicHash != "" {
				WriteSidebandLine(&errResp, 2, fmt.Sprintf("remote: Hash: %s", publicHash))
			}
			WriteSidebandLine(&errResp, 2, "remote: If you believe this is a mistake, contact: contact@gitgost.livrasand.com")
			WriteSidebandLine(&errResp, 2, "remote: ")
			WriteSidebandLine(&errResp, 3, "push rejected: blocked")
			WritePktLine(&errResp, "")
			c.Writer.Write(errResp.Bytes())
			return
		}
	}

	ip := clientip.Key(c)
	if checkRateLimit(ip) {
		c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		c.Writer.WriteHeader(http.StatusOK)
		var errResp bytes.Buffer
		WriteSidebandLine(&errResp, 2, "remote: ")
		WriteSidebandLine(&errResp, 2, fmt.Sprintf("remote: Rate limit exceeded: max %d PRs per hour per IP.", rateLimitMaxPRs))
		WriteSidebandLine(&errResp, 2, "remote: Please try again later.")
		WriteSidebandLine(&errResp, 2, "remote: ")
		WriteSidebandLine(&errResp, 3, "push rejected: rate limit exceeded")
		WritePktLine(&errResp, "")
		c.Writer.Write(errResp.Bytes())
		return
	}

	go recordWriteActivity(ip, "push")

	prov := providerFromPath(c.Request.URL.Path)

	policy, err := prov.GetRepoPolicy(owner, repo)
	if err == nil && policy != nil && !policy.Allows("pull_requests") {
		c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
		c.Writer.WriteHeader(http.StatusOK)
		var errResp bytes.Buffer
		WriteSidebandLine(&errResp, 2, "remote: ")
		WriteSidebandLine(&errResp, 2, "remote: CONTRIBUTION BLOCKED")
		WriteSidebandLine(&errResp, 2, "remote: ")
		WriteSidebandLine(&errResp, 2, "remote: This repository does not accept anonymous contributions")
		WriteSidebandLine(&errResp, 2, "remote: via gitGost. Please contact the maintainer directly.")
		WriteSidebandLine(&errResp, 2, "remote: ")
		WriteSidebandLine(&errResp, 3, "push rejected: repository has opted out of gitGost")
		WritePktLine(&errResp, "")
		c.Writer.Write(errResp.Bytes())
		return
	}
	if err == nil && policy != nil && policy.PullRequestLimit > 0 {
		key := fmt.Sprintf("pull_requests:%s/%s", owner, repo)
		count := windowAdd(policyLimitStore, key, time.Now(), time.Hour, policy.PullRequestLimit)
		if count > policy.PullRequestLimit {
			c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
			c.Writer.WriteHeader(http.StatusOK)
			var errResp bytes.Buffer
			WriteSidebandLine(&errResp, 2, "remote: CONTRIBUTION BLOCKED")
			WriteSidebandLine(&errResp, 2, "remote: This repository has reached its anonymous pull request limit.")
			WritePktLine(&errResp, "")
			c.Writer.Write(errResp.Bytes())
			return
		}
	}

	utils.Log("Content-Type: %s", c.GetHeader("Content-Type"))
	utils.Log("Content-Length: %s", c.GetHeader("Content-Length"))

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxPushSize)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		utils.Log("Error reading body: %v", err)
		sendErrorResponse(c, "error reading body")
		return
	}

	utils.Log("Received push for %s/%s, size: %d bytes", owner, repo, len(body))

	tempDir, err := utils.CreateTempDir()
	if err != nil {
		utils.Log("Error creating temp dir: %v", err)
		sendErrorResponse(c, fmt.Sprintf("error creating temp dir: %v", err))
		return
	}
	defer utils.CleanupTempDir(tempDir)

	c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	c.Writer.WriteHeader(http.StatusOK)

	var response bytes.Buffer

	WriteSidebandLine(&response, 2, "remote: gitGost: Processing your anonymous contribution...")
	c.Writer.Write(response.Bytes())
	c.Writer.Flush()
	response.Reset()

	stopKeepAlive := startSidebandKeepAlive(c.Writer, "remote: gitGost: Still processing, please wait...", 10*time.Second)
	defer stopKeepAlive()

	newSHA, commitMessage, receivedPRHash, githubToken, err := git.ReceivePack(tempDir, body, owner, repo, prov.CloneURL(owner, repo), prov.TokenEnvVar(), "")
	if err != nil {
		utils.Log("Error receiving pack: %v", err)
		_ = WriteSidebandPktLine(&response, 1, "unpack ng error receiving pack")
		_ = WriteSidebandPktLine(&response, 1, "ng refs/heads/main error receiving pack")
		_ = WriteSidebandFlush(&response, 1)
		WriteSidebandLine(&response, 3, fmt.Sprintf("unpack error: %v", err))
		WritePktLine(&response, "")
		stopKeepAlive()
		c.Writer.Write(response.Bytes())
		return
	}

	utils.Log("Commits received successfully, HEAD at: %s", newSHA)
	WriteSidebandLine(&response, 2, "remote: gitGost: Commits anonymized successfully")

	WriteSidebandLine(&response, 2, "remote: gitGost: Creating fork...")
	forkOwner, err := func() (string, error) {
		if githubToken != "" {
			if _, ok := prov.(*ghprovider.GitHubProvider); ok {
				return github.ForkRepoWithToken(owner, repo, githubToken)
			}
		}
		return prov.ForkRepo(owner, repo)
	}()
	if err != nil {
		utils.Log("Error creating fork: %v", err)
		_ = WriteSidebandPktLine(&response, 1, "unpack ok")
		WriteSidebandLine(&response, 3, fmt.Sprintf("error creating fork: %v", err))
		WritePktLine(&response, "")
		stopKeepAlive()
		c.Writer.Write(response.Bytes())
		return
	}

	utils.Log("Fork ready: %s/%s", forkOwner, repo)
	WriteSidebandLine(&response, 2, fmt.Sprintf("remote: gitGost: Fork ready at %s/%s", forkOwner, repo))

	pushToken := githubToken
	if pushToken == "" {
		pushToken = github.FindTokenForOwner(forkOwner)
	}

	var branch, prURL string
	isUpdate := false

	if receivedPRHash != "" {
		branchFromHash := fmt.Sprintf("gitgost-%s", receivedPRHash)
		WriteSidebandLine(&response, 2, fmt.Sprintf("remote: gitGost: Updating existing PR (hash: %s)...", receivedPRHash))

		existingPRURL, branchExists, err := prov.GetExistingMR(owner, repo, forkOwner, branchFromHash)
		if err != nil {
			utils.Log("Error checking existing PR: %v", err)
		}

		if branchExists {
			WriteSidebandLine(&response, 2, "remote: gitGost: Pushing update to existing branch...")
			branch, err = git.PushToGitHub(owner, repo, tempDir, forkOwner, branchFromHash, prov.PushURL(forkOwner, repo), prov.TokenEnvVar(), pushToken)
			if err != nil {
				utils.Log("Error pushing update to fork: %v", err)
				_ = WriteSidebandPktLine(&response, 1, "unpack ok")
				WriteSidebandLine(&response, 3, fmt.Sprintf("error pushing update: %v", err))
				WritePktLine(&response, "")
				stopKeepAlive()
				c.Writer.Write(response.Bytes())
				return
			}
			if existingPRURL != "" {
				prURL = existingPRURL
				isUpdate = true
				utils.Log("Updated existing branch: %s, PR: %s", branch, prURL)
			} else {
				WriteSidebandLine(&response, 2, "remote: gitGost: PR was closed, creating new PR on existing branch...")
				if githubToken != "" {
					if _, ok := prov.(*ghprovider.GitHubProvider); ok {
						prURL, err = github.CreatePRWithToken(owner, repo, branch, forkOwner, commitMessage, githubToken)
					} else {
						prURL, err = prov.CreateMR(owner, repo, branch, forkOwner, commitMessage)
					}
				} else {
					prURL, err = prov.CreateMR(owner, repo, branch, forkOwner, commitMessage)
				}
				if err != nil {
					utils.Log("Error creating PR on existing branch: %v", err)
					_ = WriteSidebandPktLine(&response, 1, "unpack ok")
					WriteSidebandLine(&response, 3, fmt.Sprintf("error creating PR: %v", err))
					WritePktLine(&response, "")
					stopKeepAlive()
					c.Writer.Write(response.Bytes())
					return
				}
				isUpdate = true
				utils.Log("Created new PR on existing branch: %s, PR: %s", branch, prURL)
				if err := RecordPR(c.Request.Context(), owner, repo, prURL); err != nil {
					utils.Log("Error recording stats: %v", err)
				}
			}
		} else {
			utils.Log("PR hash not found, creating new PR")
			WriteSidebandLine(&response, 2, "remote: gitGost: Hash not found, creating new PR...")
		}
	}

	if !isUpdate {
		WriteSidebandLine(&response, 2, "remote: gitGost: Pushing to fork...")
		branch, err = git.PushToGitHub(owner, repo, tempDir, forkOwner, "", prov.PushURL(forkOwner, repo), prov.TokenEnvVar(), pushToken)
		if err != nil {
			utils.Log("Error pushing to fork: %v", err)
			_ = WriteSidebandPktLine(&response, 1, "unpack ok")
			WriteSidebandLine(&response, 3, fmt.Sprintf("error pushing to fork: %v", err))
			WritePktLine(&response, "")
			stopKeepAlive()
			c.Writer.Write(response.Bytes())
			return
		}

		utils.Log("Pushed to fork branch: %s", branch)
		WriteSidebandLine(&response, 2, fmt.Sprintf("remote: gitGost: Branch '%s' created", branch))

		WriteSidebandLine(&response, 2, "remote: gitGost: Creating pull request...")
		if githubToken != "" {
			if _, ok := prov.(*ghprovider.GitHubProvider); ok {
				prURL, err = github.CreatePRWithToken(owner, repo, branch, forkOwner, commitMessage, githubToken)
			} else {
				prURL, err = prov.CreateMR(owner, repo, branch, forkOwner, commitMessage)
			}
		} else {
			prURL, err = prov.CreateMR(owner, repo, branch, forkOwner, commitMessage)
		}
		if err != nil {
			utils.Log("Error creating PR: %v", err)
			_ = WriteSidebandPktLine(&response, 1, "unpack ok")
			WriteSidebandLine(&response, 3, fmt.Sprintf("error creating PR: %v", err))
			WritePktLine(&response, "")
			stopKeepAlive()
			c.Writer.Write(response.Bytes())
			return
		}

		utils.Log("Created PR: %s", prURL)

		if err := RecordPR(c.Request.Context(), owner, repo, prURL); err != nil {
			utils.Log("Error recording stats: %v", err)
		}
	}

	if isGlobalBurstAlertActive() {
		nowPR := time.Now()
		recentBurstPRsMu.Lock()
		cutoffPR := nowPR.Add(-recentBurstPRsTTL)
		newURLs := recentBurstPRs[:0]
		newAts := recentBurstPRsAt[:0]
		for i, at := range recentBurstPRsAt {
			if at.After(cutoffPR) {
				newURLs = append(newURLs, recentBurstPRs[i])
				newAts = append(newAts, at)
			}
		}
		newURLs = append(newURLs, prURL)
		newAts = append(newAts, nowPR)
		recentBurstPRs = newURLs
		recentBurstPRsAt = newAts
		recentBurstPRsMu.Unlock()
	}

	outPRHash := github.GeneratePRHash(owner, repo, branch)

	go func() {
		ntfyTopic := github.NtfyTopicForPR(outPRHash)
		var ntfyTitle, ntfyMsg string
		actionBtn := fmt.Sprintf("http, Check Status, %s/api/pr/%s/status, clear=true, method=GET", github.NtfyServiceURL(), outPRHash)
		if isUpdate {
			ntfyTitle = "PR Updated · gitGost"
			ntfyMsg = fmt.Sprintf("Your anonymous PR was updated.\nPR: %s\nTopic: %s/%s", prURL, github.NtfyBaseURL(), ntfyTopic)
		} else {
			ntfyTitle = "PR Created · gitGost"
			ntfyMsg = fmt.Sprintf("Your anonymous PR was created.\nPR: %s\nTopic: %s/%s", prURL, github.NtfyBaseURL(), ntfyTopic)
		}
		if err := github.PublishNtfyEvent(outPRHash, ntfyTitle, ntfyMsg, actionBtn); err != nil {
			utils.Log("ntfy publish error for hash %s: %v", outPRHash, err)
		}
	}()

	if prURL != "" {
		provShort := "gh"
		if strings.HasPrefix(c.Request.URL.Path, "/v1/gl/") {
			provShort = "gl"
		} else if strings.HasPrefix(c.Request.URL.Path, "/v1/cb/") {
			provShort = "cb"
		} else if strings.HasPrefix(c.Request.URL.Path, "/v1/gt/") {
			provShort = "gt"
		}
		switch provShort {
		case "gl":
			if num := glprovider.ExtractMRIID(prURL); num > 0 {
				trackPR(outPRHash, owner, repo, num, prURL, provShort)
			}
		case "cb":
			if num := cbprovider.ExtractPRNumber(prURL); num > 0 {
				trackPR(outPRHash, owner, repo, num, prURL, provShort)
			}
		case "gt":
			if num := gtprovider.ParsePRNumber(prURL); num > 0 {
				trackPR(outPRHash, owner, repo, num, prURL, provShort)
			}
		default:
			if num := github.ExtractPRNumber(prURL); num > 0 {
				trackPR(outPRHash, owner, repo, num, prURL, provShort)
			}
		}
	}

	WriteSidebandLine(&response, 2, "remote: ")
	WriteSidebandLine(&response, 2, "remote: ========================================")
	if isUpdate {
		WriteSidebandLine(&response, 2, "remote: SUCCESS! Pull Request Updated")
	} else {
		WriteSidebandLine(&response, 2, "remote: SUCCESS! Pull Request Created")
	}
	WriteSidebandLine(&response, 2, "remote: ========================================")
	WriteSidebandLine(&response, 2, "remote: ")
	WriteSidebandLine(&response, 2, fmt.Sprintf("remote: PR URL: %s", prURL))
	WriteSidebandLine(&response, 2, "remote: Author: @gitgost-anonymous")
	WriteSidebandLine(&response, 2, fmt.Sprintf("remote: Branch: %s", branch))
	WriteSidebandLine(&response, 2, fmt.Sprintf("remote: PR Hash: %s", outPRHash))
	WriteSidebandLine(&response, 2, "remote: ")
	WriteSidebandLine(&response, 2, "remote: Subscribe to PR notifications (no account needed):")
	WriteSidebandLine(&response, 2, fmt.Sprintf("remote:   %s/%s", github.NtfyBaseURL(), github.NtfyTopicForPR(outPRHash)))
	WriteSidebandLine(&response, 2, "remote: ")
	WriteSidebandLine(&response, 2, "remote: To update this PR on future pushes, use:")
	WriteSidebandLine(&response, 2, fmt.Sprintf("remote:   git push gost <branch>:main -o pr-hash=%s", outPRHash))
	WriteSidebandLine(&response, 2, "remote: ")
	WriteSidebandLine(&response, 2, "remote: Personal name and email metadata have been removed.")
	WriteSidebandLine(&response, 2, "remote: Other residual identifying data may still require review.")
	WriteSidebandLine(&response, 2, "remote: ")
	WriteSidebandLine(&response, 2, "remote: ========================================")
	WriteSidebandLine(&response, 2, "remote: ")

	_ = WriteSidebandPktLine(&response, 1, "unpack ok")
	_ = WriteSidebandPktLine(&response, 1, "ok refs/heads/main")
	_ = WriteSidebandFlush(&response, 1)
	WritePktLine(&response, "")

	stopKeepAlive()
	c.Writer.Write(response.Bytes())
	c.Writer.Flush()

	time.Sleep(100 * time.Millisecond)
}

func basicAuth(username, password string) string {
	credentials := username + ":" + password
	return base64.StdEncoding.EncodeToString([]byte(credentials))
}

func sendErrorResponse(c *gin.Context, errorMsg string) {
	c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	c.Writer.WriteHeader(http.StatusOK)
	var response bytes.Buffer
	WriteSidebandLine(&response, 3, errorMsg)
	WritePktLine(&response, "")
	c.Writer.Write(response.Bytes())
}

func HealthHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status":         "healthy",
		"deployedCommit": commitHash,
		"deployedAt":     buildTime,
		"sourceRepo":     sourceRepo,
		"leapcell":       true,
		"goVersion":      runtime.Version(),
		"verify": gin.H{
			"github": fmt.Sprintf("https://github.com/livrasand/gitGost/commit/%s", commitHash),
			"source": "100% open source - auditable",
		},
	})
}

func MetricsHandler(c *gin.Context) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	c.JSON(http.StatusOK, gin.H{
		"memory": gin.H{
			"alloc":       m.Alloc,
			"total_alloc": m.TotalAlloc,
			"sys":         m.Sys,
			"num_gc":      m.NumGC,
		},
		"goroutines": runtime.NumGoroutine(),
		"uptime":     time.Since(startTime).String(),
	})
}

var (
	commitHash = "dev"
	buildTime  = "unknown"
	sourceRepo = "https://github.com/livrasand/gitGost"
)

func SetBuildInfo(hash, built, repo string) {
	commitHash = hash
	buildTime = built
	sourceRepo = repo
}

func ConfigHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"gitea_url":  giteaconf.BaseURL(),
		"gitea_host": giteaconf.Host(),
	})
}

var (
	startTime         = time.Now()
	dbClient          *database.SupabaseClient
	dbOnce            sync.Once
	secretKey         []byte
	identityMu        sync.Mutex
	karmaStore        = newBoundedMap[int](karmaStoreMax, 24*time.Hour)
	reportStore       = newBoundedMap[reportState](reportStoreMax, reportWindow)
	flaggedStore      = newBoundedMap[time.Time](flaggedStoreMax, flaggedCooldown)
	blockedStore      = newBoundedMap[bool](blockedStoreMax, 0)
	panicMode         bool
	panicMu           sync.Mutex
	maintenanceMode   bool
	sponsorBanner     bool
	panicPassword     string
	ntfyAdminTopic    string
	rateLimitStore    = newBoundedMap[[]time.Time](rateLimitStoreMax, rateLimitWindow)
	rateLimitWindow   = time.Hour
	rateLimitMaxPRs   = 5
	policyLimitStore  = newBoundedMap[[]time.Time](10000, time.Hour)
	recentBurstPRsMu  sync.Mutex
	recentBurstPRs    []string
	recentBurstPRsAt  []time.Time
	recentBurstPRsTTL = 2 * time.Hour

	actionTokens   = newBoundedMap[time.Time](actionTokenMax, actionTokenTTL)
	actionTokenTTL = 10 * time.Minute

	rollbackLimitMu    sync.Mutex
	rollbackLimitTimes []time.Time
	rollbackLimitMax   = 5
	rollbackLimitWin   = time.Minute

	reportRateLimitStore  = newBoundedMap[[]time.Time](reportRateLimitStoreMax, reportRateLimitWindow)
	reportRateLimitWindow = time.Hour
	reportRateLimitMax    = 5

	reportTokens   = newBoundedMap[time.Time](reportTokenMax, reportTokenTTL)
	reportTokenTTL = 10 * time.Minute

	reportFormTmpl   = template.Must(template.New("reportForm").Parse(`<!DOCTYPE html><html lang="en"><head><meta charset="UTF-8" /><title>Report content · gitGost</title><style>body{font-family:Inter,system-ui,-apple-system,Segoe UI,sans-serif;background:#0d1117;color:#c9d1d9;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;padding:32px;} .shell{background:linear-gradient(145deg, rgba(255,166,87,0.16), rgba(255,107,107,0.14));border:1px solid rgba(255,166,87,0.45);border-radius:16px;padding:1.5px;box-shadow:0 16px 38px rgba(0,0,0,.42);max-width:620px;width:100%;} .card{background:#0d1117;border-radius:14px;padding:26px;border:1px solid rgba(255,255,255,0.05);} h1{margin:0 0 6px;font-size:24px;color:#ffa657;} .eyebrow{display:inline-flex;align-items:center;gap:.35rem;padding:.35rem .75rem;background:rgba(255,166,87,0.12);color:#ffa657;border:1px solid rgba(255,166,87,0.4);border-radius:999px;font-family:'IBM Plex Mono', monospace;font-size:.85rem;margin-bottom:5px;} .sub{margin:6px 0 14px;color:#9fb3ff;font-size:14px;} .policy{background:rgba(255,255,255,0.03);border:1px solid rgba(255,255,255,0.05);border-radius:12px;padding:14px;margin:14px 0;font-size:13px;line-height:1.55;} .policy strong{color:#ffa657;} label{display:block;font-weight:700;margin:12px 0 6px;letter-spacing:.01em;} .readonly{background:rgba(255,255,255,0.04);border:1px solid rgba(255,255,255,0.08);border-radius:10px;padding:12px;color:#c9d1d9;font-family:'IBM Plex Mono', monospace;} button{margin-top:14px;width:100%;padding:12px;border-radius:10px;border:none;background:linear-gradient(135deg,#ffa657,#ff6b6b);color:#0d1117;font-weight:700;font-size:15px;cursor:pointer;box-shadow:0 10px 30px rgba(0,0,0,0.25);} .note{margin-top:10px;font-size:12px;color:#9fb3ff;} .error{color:#ffb4c4;font-size:13px;margin-top:10px;} .count{display:flex;gap:8px;align-items:center;margin:10px 0;font-family:'IBM Plex Mono', monospace;} .pill{padding:6px 10px;border-radius:999px;border:1px solid rgba(255,255,255,0.08);background:rgba(255,255,255,0.04);} .pill strong{color:#ffa657;} .state{margin-left:auto;font-size:12px;color:#9fb3ff;} .legend{font-size:12px;color:#9fb3ff;margin-top:10px;} input[type=text]{width:100%;padding:12px;border-radius:10px;border:1px solid rgba(255,255,255,0.08);background:rgba(255,255,255,0.04);color:#c9d1d9;} form{margin-top:12px;} a{color:#9fb3ff;} .locked{opacity:.55;pointer-events:none;} </style></head><body><div class="shell"><div class="card"><div class="eyebrow">Anonymous moderation</div><h1>Report content</h1><div class="sub">Flag abuse from anonymous contributions.</div><div class="policy"><ul style="margin:0 0 6px 18px; padding:0 0 0 4px; line-height:1.6;">` + string(reportPolicyHTML) + `</ul><div class="note">Reports reset after 30 days.</div></div><form method="POST" action="/v1/moderation/report" onsubmit="const t=document.getElementById('menta-report')?.token; document.getElementById('report-captcha-token').value=t||''"><label for="hash">Hash</label><input type="text" id="hash" name="hash" value="{{.Hash}}" placeholder="goster-xxxxx" {{if eq .State "blocked"}}class="locked" readonly{{end}} /><div class="count"><div class="pill">Reports: <strong>{{.Reports}}</strong></div><div class="state">State: {{.State}}</div></div><input type="hidden" name="report_token" value="{{.ReportToken}}" /><input type="hidden" name="captcha_token" id="report-captcha-token" /><div class="note">Please complete the CAPTCHA below.</div><button type="submit" {{if eq .State "blocked"}}disabled class="locked"{{end}}>Submit report</button></form><div class="legend">Hash identifies the anonymous submitter. No personal data is collected.</div>{{if .Error}}<div class="error">{{.Error}}</div>{{end}}</div></div></body></html>`))
	reportThanksTmpl = template.Must(template.New("reportThanks").Parse(`<!DOCTYPE html><html lang="en"><head><meta charset="UTF-8" /><title>Report received · gitGost</title><style>body{font-family:Inter,system-ui,-apple-system,Segoe UI,sans-serif;background:#0d1117;color:#c9d1d9;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;padding:32px;} .shell{background:linear-gradient(145deg, rgba(255,166,87,0.16), rgba(255,107,107,0.14));border:1px solid rgba(255,166,87,0.45);border-radius:16px;padding:1.5px;box-shadow:0 16px 38px rgba(0,0,0,.42);max-width:620px;width:100%;} .card{background:#0d1117;border-radius:14px;padding:26px;border:1px solid rgba(255,255,255,0.05);} h1{margin:0 0 10px;font-size:24px;color:#ffa657;} p{margin:6px 0 0;color:#9fb3ff;} .pill{display:inline-block;margin-top:12px;padding:8px 12px;border-radius:999px;background:rgba(255,255,255,0.04);color:#ffa657;font-weight:700;border:1px solid rgba(255,255,255,0.08);} .cta{margin-top:16px;display:inline-block;padding:12px 16px;border-radius:10px;background:linear-gradient(135deg,#ffa657,#ff6b6b);color:#0d1117;font-weight:700;text-decoration:none;box-shadow:0 10px 30px rgba(0,0,0,0.25);} .small{margin-top:12px;font-size:12px;color:#9fb3ff;} .state{margin-top:10px;font-size:14px;} </style></head><body><div class="shell"><div class="card"><h1>Report received</h1><p>Hash: <strong>{{.Hash}}</strong></p><span class="pill">Total reports: {{.Reports}}</span><div class="state">State: {{.State}}</div><p class="small">Thanks for helping moderate. Your identity stays anonymous.</p><a class="cta" href="https://gitgost.livrasand.com/" target="_blank" rel="noreferrer">Explore gitGost</a></div></div></body></html>`))
)

type anonymousIssueRequest struct {
	Title         string   `json:"title"`
	Body          string   `json:"body"`
	Labels        []string `json:"labels"`
	GitHubToken   string   `json:"github_token"`
	CaptchaToken  string   `json:"captcha_token"`
	IdentityToken string   `json:"identity_token"`
}

type closeIssueRequest struct {
	Reason        string `json:"reason"`       // "not_planned" or "duplicate"
	DuplicateOf   int    `json:"duplicate_of"` // issue number when reason=duplicate
	UserToken     string `json:"user_token"`
	GitHubToken   string `json:"github_token,omitempty"`
	CaptchaToken  string `json:"captcha_token"`
	IdentityToken string `json:"identity_token"`
}

type deleteIssueRequest struct {
	UserToken     string `json:"user_token"`
	GitHubToken   string `json:"github_token,omitempty"`
	CaptchaToken  string `json:"captcha_token"`
	IdentityToken string `json:"identity_token"`
}

type deleteCommentRequest struct {
	CommentURL    string `json:"comment_url"`
	UserToken     string `json:"user_token"`
	GitHubToken   string `json:"github_token,omitempty"`
	CaptchaToken  string `json:"captcha_token"`
	IdentityToken string `json:"identity_token"`
}

type anonymousCommentRequest struct {
	UserToken     string `json:"user_token"`
	GitHubToken   string `json:"github_token"`
	Body          string `json:"body"`
	CaptchaToken  string `json:"captcha_token"`
	IdentityToken string `json:"identity_token"`
}

const (
	reportWindow    = 30 * 24 * time.Hour
	flaggedCooldown = 6 * time.Hour
)

var reportPolicyHTML = template.HTML(`<li><strong>0–2 reports:</strong> internal log only.</li><li><strong>3–5 reports:</strong> hash flagged, 6h cooldown, karma reset.</li><li><strong>6+ reports:</strong> hash blocked; we attempt to remove its comments.</li>`)

type prTrack struct {
	Owner    string
	Repo     string
	Number   int
	PRURL    string
	Provider string
	LastETag string
	AddedAt  time.Time
}

var (
	prTrackMu           sync.RWMutex
	prTrackStore        = make(map[string]*prTrack)
	prTrackTTL          = 24 * time.Hour
	prTrackEvictionOnce sync.Once
)

func startPRTrackEviction() {
	prTrackEvictionOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(10 * time.Minute)
			defer ticker.Stop()
			for range ticker.C {
				prTrackMu.Lock()
				for hash, t := range prTrackStore {
					if time.Since(t.AddedAt) > prTrackTTL {
						delete(prTrackStore, hash)
					}
				}
				prTrackMu.Unlock()
			}
		}()
	})
}

func trackPR(prHash, owner, repo string, number int, prURL, provider string) {
	startPRTrackEviction()
	prTrackMu.Lock()
	defer prTrackMu.Unlock()
	prTrackStore[prHash] = &prTrack{
		Owner:    owner,
		Repo:     repo,
		Number:   number,
		PRURL:    prURL,
		Provider: provider,
		AddedAt:  time.Now(),
	}
}

func getPRTrack(prHash string) (prTrack, bool) {
	prTrackMu.Lock()
	defer prTrackMu.Unlock()
	t, ok := prTrackStore[prHash]
	if !ok {
		return prTrack{}, false
	}
	if time.Since(t.AddedAt) > prTrackTTL {
		delete(prTrackStore, prHash)
		return prTrack{}, false
	}
	return *t, true
}

func providerFromName(name string) provider.Provider {
	switch name {
	case "gl":
		return glprovider.New()
	case "cb":
		return cbprovider.New()
	case "gt":
		return gtprovider.New()
	default:
		return ghprovider.New()
	}
}

func newActionToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	token := hex.EncodeToString(b)
	actionTokens.Set(token, time.Now().Add(actionTokenTTL))
	return token
}

func consumeActionToken(token string) bool {
	expiry, ok := actionTokens.Get(token)
	if !ok {
		return false
	}
	actionTokens.Delete(token)
	return time.Now().Before(expiry)
}

func InitPanicConfig(password, adminTopic string) {
	panicPassword = password
	ntfyAdminTopic = adminTopic
}

func constantTimeEquals(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func safeSameHostRedirects(maxRedirects int) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("too many redirects")
		}
		if len(via) == 0 {
			return nil
		}
		first := via[0].URL
		if first.Scheme != "https" {
			return fmt.Errorf("redirects disabled: initial request is not https")
		}
		if req.URL.Scheme != "https" || req.URL.Host != first.Host {
			return fmt.Errorf("redirect to disallowed destination")
		}
		return nil
	}
}

func newSafeHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: safeSameHostRedirects(3)}
}

func verifyAdminPassword(password string) bool {
	return password != "" && panicPassword != "" && constantTimeEquals(password, panicPassword)
}

func isValidContentHash(hash string) bool {
	if len(hash) < 8 || len(hash) > 64 {
		return false
	}
	for _, r := range hash {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

const minUserTokenLen = 12

func isValidUserToken(token string) bool {
	if len(token) < minUserTokenLen || len(token) > 256 {
		return false
	}
	for _, r := range token {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

func isPanicMode() bool {
	panicMu.Lock()
	defer panicMu.Unlock()
	return panicMode
}

func isMaintenanceMode() bool {
	panicMu.Lock()
	defer panicMu.Unlock()
	return maintenanceMode
}

func InitMaintenance(active bool, source string) {
	panicMu.Lock()
	defer panicMu.Unlock()
	if active {
		maintenanceMode = true
		panicMode = true
	} else {
		maintenanceMode = false
	}
	state := "off"
	if active {
		state = "on"
	}
	utils.Log("maintenance mode %s (source: %s)", state, source)
}

func isSponsorBanner() bool {
	panicMu.Lock()
	defer panicMu.Unlock()
	return sponsorBanner
}

func InitSponsorBanner(active bool, source string) {
	panicMu.Lock()
	defer panicMu.Unlock()
	sponsorBanner = active
	state := "off"
	if active {
		state = "on"
	}
	utils.Log("sponsor banner %s (source: %s)", state, source)
}

func isGlobalBurstAlertActive() bool {
	return botRiskLevelNow() != botRiskNone
}

func policyLimitReached(c *gin.Context, action string, policy *provider.RepoPolicy) bool {
	var limit int
	switch action {
	case "issues":
		limit = policy.IssueLimit
	case "comments":
		limit = policy.CommentLimit
	case "pull_requests":
		limit = policy.PullRequestLimit
	default:
		return false
	}
	if limit <= 0 {
		return false
	}
	key := fmt.Sprintf("%s:%s/%s", action, c.Param("owner"), c.Param("repo"))
	count := windowAdd(policyLimitStore, key, time.Now(), time.Hour, limit)
	return count > limit
}

func checkRateLimit(ip string) bool {
	count := windowAdd(rateLimitStore, ip, time.Now(), rateLimitWindow, rateLimitMaxPRs)
	if count > rateLimitMaxPRs {
		if count == rateLimitMaxPRs+1 {
			go notifyAdminRateLimit(ip, count)
		}
		return true
	}
	return false
}

func notifyAdminRateLimit(ip string, count int) {
	if ntfyAdminTopic == "" {
		return
	}
	serviceURL := github.NtfyServiceURL()
	title := "Rate limit exceeded · gitGost"
	msg := fmt.Sprintf("A hashed visitor bucket exceeded the limit of %d PRs/hour (attempts: %d). No IP address was stored.", rateLimitMaxPRs, count)
	tokActivate := newActionToken()
	tokRollback := newActionToken()
	tokDeactivate := newActionToken()
	actions := fmt.Sprintf(
		`http, Activate Panic, %s/admin/panic, method=POST, body={"token":"%s","active":true}, clear=true; http, Close Burst PRs, %s/admin/rollback, method=POST, body={"token":"%s"}, clear=true; http, Deactivate Panic, %s/admin/panic, method=POST, body={"token":"%s","active":false}`,
		serviceURL, tokActivate,
		serviceURL, tokRollback,
		serviceURL, tokDeactivate,
	)
	if err := github.PublishNtfyAdmin(ntfyAdminTopic, title, msg, actions); err != nil {
		utils.Log("ntfy admin alert error: %v", err)
	}
}

func PanicHandler(c *gin.Context) {
	var req struct {
		Password    string `json:"password"`
		Token       string `json:"token"`
		Active      bool   `json:"active"`
		Maintenance *bool  `json:"maintenance"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	authorized := verifyAdminPassword(req.Password) ||
		(req.Token != "" && consumeActionToken(req.Token))
	if !authorized {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}
	panicMu.Lock()
	panicMode = req.Active
	if req.Maintenance != nil {
		maintenanceMode = *req.Maintenance
		if *req.Maintenance {
			panicMode = true
		}
	}
	maint := maintenanceMode
	panicMu.Unlock()

	state := "deactivated"
	if req.Active {
		state = "activated"
	}
	utils.Log("panic mode %s", state)
	if req.Maintenance != nil {
		maintState := "off"
		if maint {
			maintState = "on"
		}
		utils.Log("maintenance mode %s", maintState)
	}
	c.JSON(http.StatusOK, gin.H{
		"panic_mode":       req.Active,
		"maintenance_mode": maint,
		"state":            state,
	})
}

func SponsorBannerHandler(c *gin.Context) {
	var req struct {
		Password string `json:"password"`
		Token    string `json:"token"`
		Active   bool   `json:"active"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	authorized := verifyAdminPassword(req.Password) ||
		(req.Token != "" && consumeActionToken(req.Token))
	if !authorized {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}

	panicMu.Lock()
	sponsorBanner = req.Active
	panicMu.Unlock()

	state := "deactivated"
	if req.Active {
		state = "activated"
	}
	utils.Log("sponsor banner %s", state)
	c.JSON(http.StatusOK, gin.H{
		"sponsor_banner": req.Active,
		"state":          state,
	})
}

func ServiceStatusHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"panic_mode":       isPanicMode(),
		"maintenance_mode": isMaintenanceMode(),
		"sponsor_banner":   isSponsorBanner(),
	})
}

func RollbackBurstHandler(c *gin.Context) {
	var req struct {
		Password string `json:"password"`
		Token    string `json:"token"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}

	authorized := verifyAdminPassword(req.Password) ||
		(req.Token != "" && consumeActionToken(req.Token))
	if !authorized {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid credentials"})
		return
	}

	now := time.Now()
	rollbackLimitMu.Lock()
	valid := rollbackLimitTimes[:0]
	for _, t := range rollbackLimitTimes {
		if now.Sub(t) < rollbackLimitWin {
			valid = append(valid, t)
		}
	}
	valid = append(valid, now)
	rollbackLimitTimes = valid
	exceeded := len(valid) > rollbackLimitMax
	rollbackLimitMu.Unlock()
	if exceeded {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "rollback rate limit exceeded"})
		return
	}

	recentBurstPRsMu.Lock()
	toClose := make([]string, len(recentBurstPRs))
	copy(toClose, recentBurstPRs)
	recentBurstPRs = recentBurstPRs[:0]
	recentBurstPRsAt = recentBurstPRsAt[:0]
	recentBurstPRsMu.Unlock()

	if len(toClose) == 0 {
		c.JSON(http.StatusOK, gin.H{"closed": 0, "message": "no burst PRs to close"})
		return
	}

	const maxCloseWorkers = 5
	closeConcurrency := make(chan struct{}, maxCloseWorkers)
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		closed []string
		failed []string
	)
	for _, prURL := range toClose {
		wg.Add(1)
		go func(u string) {
			defer wg.Done()
			closeConcurrency <- struct{}{}
			defer func() { <-closeConcurrency }()
			var closeErr error
			switch {
			case strings.Contains(u, "gitlab.com"):
				closeErr = glprovider.New().CloseMRByURL(u)
			case strings.Contains(u, "codeberg.org"):
				closeErr = cbprovider.New().CloseMRByURL(u)
			case strings.Contains(u, giteaconf.Host()+"/"):
				closeErr = gtprovider.New().CloseMRByURL(u)
			default:
				closeErr = github.ClosePRByURL(u)
			}
			if err := closeErr; err != nil {
				utils.Log("rollback: failed to close %s: %v", u, err)
				mu.Lock()
				failed = append(failed, u)
				mu.Unlock()
			} else {
				mu.Lock()
				closed = append(closed, u)
				mu.Unlock()
			}
		}(prURL)
	}
	wg.Wait()

	utils.Log("rollback: closed %d PRs, failed %d", len(closed), len(failed))
	c.JSON(http.StatusOK, gin.H{
		"closed":      len(closed),
		"failed":      len(failed),
		"closed_urls": closed,
		"failed_urls": failed,
	})
}

func InitDatabase(url, key string) {
	dbOnce.Do(func() {
		dbClient = database.NewSupabaseClient(url, key)
	})
}

func RecordPR(ctx context.Context, owner, repo, prURL string) error {
	if dbClient == nil {
		return fmt.Errorf("database client not initialized")
	}
	return dbClient.InsertPR(ctx, owner, repo, prURL)
}

func RecentPRsHandler(c *gin.Context) {
	if dbClient == nil {
		c.JSON(http.StatusOK, gin.H{"prs": []database.PRRecord{}, "total": 0})
		return
	}

	prs, err := dbClient.GetRecentPRs(c.Request.Context(), 10)
	if err != nil {
		utils.Log("Error getting recent PRs: %v", err)
		c.JSON(http.StatusOK, gin.H{"prs": []database.PRRecord{}, "total": 0})
		return
	}

	totalPRs, err := dbClient.GetTotalPRs(c.Request.Context())
	if err != nil {
		utils.Log("Error getting total PRs: %v", err)
		c.JSON(http.StatusOK, gin.H{"prs": prs, "total": 0})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"prs":   prs,
		"total": totalPRs,
	})
}

func CreateAnonymousIssueHandler(c *gin.Context) {
	if isPanicMode() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily suspended"})
		return
	}
	owner := c.Param("owner")
	repo := c.Param("repo")
	var req anonymousIssueRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	identity, publicHash, _, ok := resolveIdentityForAction(c, req.IdentityToken, owner, repo)
	if !ok {
		return
	}
	if policyRejected(c, "issues") {
		return
	}
	if policy, _ := repoActionAllowed(c, "issues"); policyLimitReached(c, "issues", policy) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "repository has reached its anonymous issue limit"})
		return
	}

	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Body) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "title and body are required"})
		return
	}

	// Enforce per-IP and per-repo limits before contacting the provider.
	// The slot is released if the request fails, so only attempts that reach an
	// error response do not count against the limits.
	ipKey := clientip.Key(c)
	repoKey := strings.ToLower(strings.TrimSuffix(c.Request.URL.Path, "/issues/anonymous"))
	attemptAt := time.Now()
	if reason, ok := reserveIssueSlot(ipKey, repoKey, attemptAt); !ok {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": reason})
		return
	}
	defer func() {
		if c.Writer.Status() >= http.StatusBadRequest {
			releaseIssueSlot(ipKey, repoKey, attemptAt)
		}
	}()

	prov := providerFromPath(c.Request.URL.Path)
	if req.GitHubToken != "" {
		if _, ok := prov.(*ghprovider.GitHubProvider); ok {
			issueURL, issueNumber, err := github.CreateAnonymousIssueWithToken(owner, repo, req.Title, req.Body, req.Labels, req.GitHubToken)
			if err != nil {
				utils.Log("Error creating issue: %v", err)
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			userToken, tokenErr := generateUserToken()
			if tokenErr != nil {
				utils.Log("generateUserToken: %v", tokenErr)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "token generation failed"})
				return
			}
			hash := publicHash
			if hash == "" {
				hash = deriveHash(owner, repo, issueNumber, userToken)
			}
			storeThreadAuthor(c.Request.Context(), "issue", owner, repo, issueNumber, hash)
			karma := getKarma(c.Request.Context(), hash)
			updateKarma(c.Request.Context(), hash, karma)
			resp := gin.H{
				"issue_url":         issueURL,
				"number":            issueNumber,
				"hash":              hash,
				"karma":             karma,
				"user_token":        userToken,
				"issue_reply_token": userToken,
				"appeal_token":      generateAppealToken(hash),
			}
			if identity != nil && identity.Token != "" {
				resp["identity_token"] = identity.Token
			}
			c.JSON(http.StatusOK, resp)
			return
		}
	}
	issueURL, issueNumber, err := prov.CreateAnonymousIssue(owner, repo, req.Title, req.Body, req.Labels)
	if err != nil {
		utils.Log("Error creating issue: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	userToken, tokenErr := generateUserToken()
	if tokenErr != nil {
		utils.Log("generateUserToken: %v", tokenErr)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "token generation failed"})
		return
	}
	hash := publicHash
	if hash == "" {
		hash = deriveHash(owner, repo, issueNumber, userToken)
	}
	storeThreadAuthor(c.Request.Context(), "issue", owner, repo, issueNumber, hash)
	karma := getKarma(c.Request.Context(), hash)
	updateKarma(c.Request.Context(), hash, karma)

	resp := gin.H{
		"issue_url":         issueURL,
		"number":            issueNumber,
		"hash":              hash,
		"karma":             karma,
		"user_token":        userToken,
		"issue_reply_token": userToken,
		"appeal_token":      generateAppealToken(hash),
	}
	if identity != nil && identity.Token != "" {
		resp["identity_token"] = identity.Token
	}

	c.JSON(http.StatusOK, resp)
}

func gitLabEmoji(content string) string {
	switch content {
	case "+1":
		return "thumbsup"
	case "-1":
		return "thumbsdown"
	case "laugh":
		return "laughing"
	case "confused":
		return "confused"
	case "heart":
		return "heart"
	case "rocket":
		return "rocket"
	case "eyes":
		return "eyes"
	default:
		return content
	}
}

func CreateReactionHandler(c *gin.Context) {
	provider := providerSlugFromPath(c.Request.URL.Path)
	owner := c.Param("owner")
	repo := c.Param("repo")
	numberStr := c.Param("number")
	number, err := strconv.Atoi(numberStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid issue number"})
		return
	}

	var req struct {
		Content       string `json:"content"`
		CommentID     int    `json:"comment_id"`
		IdentityToken string `json:"identity_token"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	if _, _, _, ok := resolveIdentityForAction(c, req.IdentityToken, owner, repo); !ok {
		return
	}
	if policyRejected(c, "comments") {
		return
	}

	content := strings.TrimSpace(req.Content)
	if content == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "content is required"})
		return
	}

	commentID := req.CommentID
	if commentID == 0 {
		if cid := strings.TrimSpace(c.Param("comment_id")); cid != "" {
			if v, err := strconv.Atoi(cid); err == nil && v > 0 {
				commentID = v
			}
		}
	}

	if provider == "gh" {
		token := tokenpool.NextGitHubToken()
		if token == "" {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "GITHUB_TOKEN not set"})
			return
		}

		var apiURL string
		if commentID > 0 {
			// GitHub issue comment reactions are not nested under issue number.
			apiURL = fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/comments/%d/reactions", owner, repo, commentID)
		} else {
			apiURL = fmt.Sprintf("https://api.github.com/repos/%s/%s/issues/%d/reactions", owner, repo, number)
		}

		payload, _ := json.Marshal(map[string]string{"content": content})
		req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(payload))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to build request"})
			return
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("Authorization", "token "+token)
		req.Header.Set("Content-Type", "application/json")

		client := newSafeHTTPClient(10 * time.Second)
		resp, err := client.Do(req)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "github unreachable"})
			return
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body)
		c.Data(resp.StatusCode, "application/json", body)
		return
	}

	if provider == "gl" {
		glToken := os.Getenv("GITLAB_TOKEN")
		projectID := url.PathEscape(owner + "/" + repo)

		var apiURL string
		if commentID > 0 {
			apiURL = fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%s/notes/%d/award_emoji", projectID, numberStr, commentID)
		} else {
			apiURL = fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%s/award_emoji", projectID, numberStr)
		}

		emoji := gitLabEmoji(content)
		payload := url.Values{}
		payload.Set("name", emoji)

		req, err := http.NewRequest("POST", apiURL, strings.NewReader(payload.Encode()))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to build request"})
			return
		}
		req.Header.Set("Accept", "application/json")
		if glToken != "" {
			req.Header.Set("PRIVATE-TOKEN", glToken)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		client := newSafeHTTPClient(10 * time.Second)
		resp, err := client.Do(req)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "gitlab unreachable"})
			return
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body)
		c.Data(resp.StatusCode, "application/json", body)
		return
	}

	if provider == "cb" {
		token := os.Getenv("CODEBERG_TOKEN")
		if token == "" {
			token = c.GetHeader("Authorization")
			token = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(token, "token "), "Bearer "))
		}
		if token == "" {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "CODEBERG_TOKEN not set"})
			return
		}

		var apiURL string
		if commentID > 0 {
			apiURL = fmt.Sprintf("https://codeberg.org/api/v1/repos/%s/%s/issues/comments/%d/reactions", url.PathEscape(owner), url.PathEscape(repo), commentID)
		} else {
			apiURL = fmt.Sprintf("https://codeberg.org/api/v1/repos/%s/%s/issues/%d/reactions", url.PathEscape(owner), url.PathEscape(repo), number)
		}

		payload, _ := json.Marshal(map[string]string{"content": content})
		req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(payload))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to build request"})
			return
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "token "+token)
		req.Header.Set("Content-Type", "application/json")

		client := newSafeHTTPClient(10 * time.Second)
		resp, err := client.Do(req)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "codeberg unreachable"})
			return
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body)
		c.Data(resp.StatusCode, "application/json", body)
		return
	}

	if provider == "gt" {
		token := giteaconf.Token()
		if token == "" {
			token = c.GetHeader("Authorization")
			token = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(token, "token "), "Bearer "))
		}
		if token == "" {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "GITEA_TOKEN not set"})
			return
		}

		apiBase := giteaconf.APIBase()
		var apiURL string
		if commentID > 0 {
			apiURL = fmt.Sprintf("%s/repos/%s/%s/issues/comments/%d/reactions", apiBase, url.PathEscape(owner), url.PathEscape(repo), commentID)
		} else {
			apiURL = fmt.Sprintf("%s/repos/%s/%s/issues/%d/reactions", apiBase, url.PathEscape(owner), url.PathEscape(repo), number)
		}

		payload, _ := json.Marshal(map[string]string{"content": content})
		req, err := http.NewRequest("POST", apiURL, bytes.NewBuffer(payload))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to build request"})
			return
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "token "+token)
		req.Header.Set("Content-Type", "application/json")

		client := newSafeHTTPClient(10 * time.Second)
		resp, err := client.Do(req)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "gitea unreachable"})
			return
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body)
		c.Data(resp.StatusCode, "application/json", body)
		return
	}

	c.JSON(http.StatusNotImplemented, gin.H{"error": "reactions are only supported for GitHub, GitLab, Codeberg and Gitea"})
}

func GitLabIssueNotesProxyHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")
	number := c.Param("number")

	for _, r := range number {
		if r < '0' || r > '9' {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid issue number"})
			return
		}
	}

	glToken := os.Getenv("GITLAB_TOKEN")

	projectID := url.PathEscape(owner + "/" + repo)
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/issues/%s/notes?per_page=100&sort=asc", projectID, number)

	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "proxy error"})
		return
	}
	if glToken != "" {
		req.Header.Set("PRIVATE-TOKEN", glToken)
	}
	req.Header.Set("Accept", "application/json")

	client := newSafeHTTPClient(10 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "gitlab unreachable"})
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	c.Data(resp.StatusCode, "application/json", body)
}

func GitLabCommitCountHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")

	projectID := url.PathEscape(owner + "/" + repo)
	client := newSafeHTTPClient(30 * time.Second)
	glToken := os.Getenv("GITLAB_TOKEN")

	glFetch := func(page int) (int, error) {
		pageURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/commits?per_page=100&page=%d",
			projectID, page)
		req, err := http.NewRequest("GET", pageURL, nil)
		if err != nil {
			return 0, err
		}
		if glToken != "" {
			req.Header.Set("PRIVATE-TOKEN", glToken)
		}
		req.Header.Set("Accept", "application/json")

		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()

		if page == 1 {
			if total := resp.Header.Get("X-Total"); total != "" {
				count, err := strconv.Atoi(total)
				if err == nil {
					return -count, nil
				}
			}
		}

		if resp.StatusCode != http.StatusOK {
			return 0, fmt.Errorf("status %d", resp.StatusCode)
		}

		var items []struct{}
		if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
			return 0, err
		}
		return len(items), nil
	}

	n, err := glFetch(1)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"total": 0})
		return
	}
	if n < 0 {
		c.JSON(http.StatusOK, gin.H{"total": -n})
		return
	}

	if n < 100 {
		c.JSON(http.StatusOK, gin.H{"total": n})
		return
	}

	lo, hi := 2, 2
	for {
		n, err := glFetch(hi)
		if err != nil || n == 0 {
			break
		}
		if n < 100 {
			total := (hi-1)*100 + n
			c.JSON(http.StatusOK, gin.H{"total": total})
			return
		}
		lo = hi + 1
		hi *= 2
		if hi > 10000 {
			break
		}
	}

	lastNonEmpty := lo - 1
	firstEmpty := hi

	for lo < firstEmpty {
		mid := (lo + firstEmpty) / 2
		n, err := glFetch(mid)
		if err != nil {
			break
		}
		if n > 0 {
			lastNonEmpty = mid
			if n < 100 {
				total := (mid-1)*100 + n
				c.JSON(http.StatusOK, gin.H{"total": total})
				return
			}
			lo = mid + 1
		} else {
			firstEmpty = mid
		}
	}

	n, err = glFetch(lastNonEmpty)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"total": (lastNonEmpty-1)*100 + 100})
		return
	}
	total := (lastNonEmpty-1)*100 + n
	c.JSON(http.StatusOK, gin.H{"total": total})
}

func GitLabAvatarHandler(c *gin.Context) {
	email := c.Query("email")
	if email == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "email required"})
		return
	}

	username := ""
	avatarURL := ""

	if glToken := os.Getenv("GITLAB_TOKEN"); glToken != "" {
		apiURL := fmt.Sprintf("https://gitlab.com/api/v4/users?email=%s", url.QueryEscape(email))
		req, err := http.NewRequest("GET", apiURL, nil)
		if err == nil {
			req.Header.Set("PRIVATE-TOKEN", glToken)
			req.Header.Set("Accept", "application/json")
			client := newSafeHTTPClient(8 * time.Second)
			resp, err := client.Do(req)
			if err == nil {
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var users []struct {
						AvatarURL string `json:"avatar_url"`
						Username  string `json:"username"`
					}
					if json.Unmarshal(body, &users) == nil && len(users) > 0 {
						username = users[0].Username
						avatarURL = users[0].AvatarURL
					}
				}
			}
		}
	}

	if avatarURL == "" {
		sum := md5.Sum([]byte(strings.ToLower(strings.TrimSpace(email))))
		avatarURL = fmt.Sprintf("https://www.gravatar.com/avatar/%s?d=identicon&s=64", hex.EncodeToString(sum[:]))
	}

	c.JSON(http.StatusOK, gin.H{"avatar_url": avatarURL, "username": username})
}

func GitLabCommitsHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")

	projectID := url.PathEscape(owner + "/" + repo)
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/commits?per_page=30", projectID)

	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "proxy error"})
		return
	}

	glToken := os.Getenv("GITLAB_TOKEN")
	if glToken != "" {
		req.Header.Set("PRIVATE-TOKEN", glToken)
	}
	req.Header.Set("Accept", "application/json")

	client := newSafeHTTPClient(10 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "gitlab unreachable"})
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	c.Data(resp.StatusCode, "application/json", body)
}

func GitLabCommitDetailHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")
	sha := c.Param("sha")

	if len(sha) < 6 || len(sha) > 64 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid sha"})
		return
	}

	projectID := url.PathEscape(owner + "/" + repo)

	glToken := os.Getenv("GITLAB_TOKEN")
	authHeader := func(req *http.Request) {
		if glToken != "" {
			req.Header.Set("PRIVATE-TOKEN", glToken)
		}
		req.Header.Set("Accept", "application/json")
	}

	client := newSafeHTTPClient(10 * time.Second)

	type commitResult struct {
		data []byte
		ok   bool
	}

	chCommit := make(chan commitResult, 1)
	chDiff := make(chan commitResult, 1)

	go func() {
		req, _ := http.NewRequest("GET", fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/commits/%s", projectID, sha), nil)
		authHeader(req)
		resp, err := client.Do(req)
		if err != nil {
			chCommit <- commitResult{nil, false}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		chCommit <- commitResult{body, resp.StatusCode == http.StatusOK}
	}()

	go func() {
		req, _ := http.NewRequest("GET", fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/commits/%s/diff", projectID, sha), nil)
		authHeader(req)
		resp, err := client.Do(req)
		if err != nil {
			chDiff <- commitResult{nil, false}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		chDiff <- commitResult{body, resp.StatusCode == http.StatusOK}
	}()

	commitRes := <-chCommit
	if !commitRes.ok || commitRes.data == nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to fetch commit"})
		return
	}

	diffRes := <-chDiff

	var commitData map[string]interface{}
	if err := json.Unmarshal(commitRes.data, &commitData); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "invalid commit data"})
		return
	}

	if diffRes.ok && diffRes.data != nil {
		var diffData []interface{}
		if err := json.Unmarshal(diffRes.data, &diffData); err == nil {
			commitData["diff_files"] = diffData
		}
	}

	c.JSON(http.StatusOK, commitData)
}

func CompareHandler(c *gin.Context) {
	provider := c.Param("provider")
	owner := c.Param("owner")
	repo := c.Param("repo")

	base := c.Query("base")
	head := c.Query("head")
	if base == "" || head == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "base and head query parameters are required"})
		return
	}

	client := newSafeHTTPClient(15 * time.Second)

	switch provider {
	case "gh":
		target := fmt.Sprintf("https://api.github.com/repos/%s/%s/compare/%s...%s",
			url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(base), url.PathEscape(head))
		req, err := http.NewRequestWithContext(c.Request.Context(), "GET", target, nil)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid request"})
			return
		}
		req.Header.Set("Accept", "application/json")
		resp, err := doGitHubWithTokenRotation(client, func(token string) (*http.Request, error) {
			r := req.Clone(c.Request.Context())
			if token != "" {
				r.Header.Set("Authorization", "token "+token)
			}
			return r, nil
		}, clientGitHubToken(c))
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "github unreachable"})
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		c.Data(resp.StatusCode, "application/json", body)

	case "gl":
		projectID := url.PathEscape(owner + "/" + repo)
		target := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/repository/compare?from=%s&to=%s",
			projectID, url.QueryEscape(base), url.QueryEscape(head))
		req, err := http.NewRequestWithContext(c.Request.Context(), "GET", target, nil)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid request"})
			return
		}
		req.Header.Set("Accept", "application/json")
		if token := os.Getenv("GITLAB_TOKEN"); token != "" {
			req.Header.Set("PRIVATE-TOKEN", token)
		}
		resp, err := client.Do(req)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "gitlab unreachable"})
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		c.Data(resp.StatusCode, "application/json", body)

	case "cb":
		target := fmt.Sprintf("https://codeberg.org/api/v1/repos/%s/%s/compare/%s...%s",
			url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(base), url.PathEscape(head))
		req, err := http.NewRequestWithContext(c.Request.Context(), "GET", target, nil)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid request"})
			return
		}
		req.Header.Set("Accept", "application/json")
		if token := os.Getenv("CODEBERG_TOKEN"); token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "codeberg unreachable"})
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		c.Data(resp.StatusCode, "application/json", body)

	case "gt":
		target := fmt.Sprintf("%s/repos/%s/%s/compare/%s...%s",
			giteaconf.APIBase(), url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(base), url.PathEscape(head))
		req, err := http.NewRequestWithContext(c.Request.Context(), "GET", target, nil)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "invalid request"})
			return
		}
		req.Header.Set("Accept", "application/json")
		if token := giteaconf.Token(); token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "gitea unreachable"})
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		c.Data(resp.StatusCode, "application/json", body)

	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported provider"})
	}
}

func GitHubDiscussionsProxyHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")

	query := fmt.Sprintf(`{
			repository(owner: %q, name: %q) {
				discussions(first: 30, orderBy: {field: CREATED_AT, direction: DESC}) {
					totalCount
					nodes {
						number
						title
						createdAt
						author { login }
						category { name emoji }
						comments { totalCount }
					}
				}
			}
		}`, owner, repo)

	payload := map[string]string{"query": query}
	jsonBody, err := json.Marshal(payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "marshal error"})
		return
	}

	client := newSafeHTTPClient(15 * time.Second)
	resp, err := doGitHubWithTokenRotation(client, func(token string) (*http.Request, error) {
		req, requestErr := http.NewRequestWithContext(c.Request.Context(), "POST", "https://api.github.com/graphql", bytes.NewReader(jsonBody))
		if requestErr != nil {
			return nil, requestErr
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "bearer "+token)
		}
		return req, nil
	}, clientGitHubToken(c))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "github unreachable"})
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":   "rate_limited",
			"message": "GitHub API rate limit reached for this server.",
		})
		return
	}

	if resp.StatusCode != 200 {
		c.Data(resp.StatusCode, "application/json", body)
		return
	}

	var ghResp struct {
		Data struct {
			Repository struct {
				Discussions struct {
					TotalCount int `json:"totalCount"`
					Nodes      []struct {
						Number    int    `json:"number"`
						Title     string `json:"title"`
						CreatedAt string `json:"createdAt"`
						Author    struct {
							Login string `json:"login"`
						} `json:"author"`
						Category struct {
							Name  string `json:"name"`
							Emoji string `json:"emoji"`
						} `json:"category"`
						Comments struct {
							TotalCount int `json:"totalCount"`
						} `json:"comments"`
					} `json:"nodes"`
				} `json:"discussions"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	if err := json.Unmarshal(body, &ghResp); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to parse GitHub response"})
		return
	}

	if len(ghResp.Errors) > 0 {
		c.JSON(http.StatusBadGateway, gin.H{"error": ghResp.Errors[0].Message})
		return
	}

	disc := ghResp.Data.Repository.Discussions
	c.JSON(http.StatusOK, gin.H{
		"totalCount": disc.TotalCount,
		"nodes":      disc.Nodes,
	})
}

func GitHubDiscussionDetailProxyHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")
	numberStr := c.Param("number")
	number, err := strconv.Atoi(numberStr)
	if err != nil || number <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid discussion number"})
		return
	}

	query := fmt.Sprintf(`{
		repository(owner: %q, name: %q) {
			discussion(number: %d) {
				number
				title
				body
				createdAt
				updatedAt
				author { login }
				category { name emoji }
				isAnswered
				comments(first: 100) {
					nodes {
						author { login }
						body
						createdAt
						isAnswer
					}
				}
			}
		}
	}`, owner, repo, number)

	payload := map[string]string{"query": query}
	jsonBody, err := json.Marshal(payload)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "marshal error"})
		return
	}

	client := newSafeHTTPClient(15 * time.Second)
	resp, err := doGitHubWithTokenRotation(client, func(token string) (*http.Request, error) {
		req, requestErr := http.NewRequestWithContext(c.Request.Context(), "POST", "https://api.github.com/graphql", bytes.NewReader(jsonBody))
		if requestErr != nil {
			return nil, requestErr
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "bearer "+token)
		}
		return req, nil
	}, clientGitHubToken(c))
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "github unreachable"})
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error":   "rate_limited",
			"message": "GitHub API rate limit reached for this server.",
		})
		return
	}

	if resp.StatusCode != 200 {
		c.Data(resp.StatusCode, "application/json", body)
		return
	}

	var ghResp struct {
		Data struct {
			Repository struct {
				Discussion *struct {
					Number    int    `json:"number"`
					Title     string `json:"title"`
					Body      string `json:"body"`
					CreatedAt string `json:"createdAt"`
					UpdatedAt string `json:"updatedAt"`
					Author    struct {
						Login string `json:"login"`
					} `json:"author"`
					Category struct {
						Name  string `json:"name"`
						Emoji string `json:"emoji"`
					} `json:"category"`
					IsAnswered bool `json:"isAnswered"`
					Comments   struct {
						Nodes []struct {
							Author struct {
								Login string `json:"login"`
							} `json:"author"`
							Body      string `json:"body"`
							CreatedAt string `json:"createdAt"`
							IsAnswer  bool   `json:"isAnswer"`
						} `json:"nodes"`
					} `json:"comments"`
				} `json:"discussion"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	if err := json.Unmarshal(body, &ghResp); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to parse GitHub response"})
		return
	}

	if len(ghResp.Errors) > 0 {
		c.JSON(http.StatusBadGateway, gin.H{"error": ghResp.Errors[0].Message})
		return
	}

	disc := ghResp.Data.Repository.Discussion
	if disc == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "discussion not found"})
		return
	}

	c.JSON(http.StatusOK, disc)
}

func GitHubWikiProxyHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")
	page := c.Param("page")
	if page == "" {
		page = "Home"
	}

	pageURLs := []string{
		fmt.Sprintf("https://raw.githubusercontent.com/wiki/%s/%s/%s.md", owner, repo, page),
		fmt.Sprintf("https://raw.githubusercontent.com/wiki/%s/%s/%s", owner, repo, page),
	}

	client := newSafeHTTPClient(15 * time.Second)
	for _, pageURL := range pageURLs {
		req, err := http.NewRequest("GET", pageURL, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "text/plain")
		req.Header.Set("User-Agent", "gitGost/1.0")

		resp, err := client.Do(req)
		if err != nil || resp.StatusCode != 200 {
			if resp != nil {
				resp.Body.Close()
			}
			continue
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		c.Data(200, "text/plain; charset=utf-8", body)
		return
	}

	c.JSON(http.StatusNotFound, gin.H{"error": "wiki page not found"})
}

func GitLabWikiProxyHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")

	projectID := url.PathEscape(owner + "/" + repo)
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/projects/%s/wikis", projectID)
	if c.Query("with_content") == "1" {
		apiURL += "?with_content=1"
	}

	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "proxy error"})
		return
	}
	if token := os.Getenv("GITLAB_TOKEN"); token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "gitGost/1.0")

	client := newSafeHTTPClient(15 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitLab wiki proxy error: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "gitlab unreachable"})
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized ||
		resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode == http.StatusNotFound {
		c.JSON(http.StatusOK, []gin.H{})
		return
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to read response"})
		return
	}

	if resp.StatusCode != http.StatusOK {
		c.Data(resp.StatusCode, "application/json", body)
		return
	}

	c.Data(http.StatusOK, resp.Header.Get("Content-Type"), body)
}

func commentAvatarURL(hash string, prov provider.Provider) string {
	if _, ok := prov.(*cbprovider.CodebergProvider); ok {
		return codebergAvatarURL(hash)
	}
	return gosterAvatarURL(hash)
}

func formatCommentLegend(hash string, karma int, reportURL string, isOP bool, avatarURL string) string {
	mid := gosterAlias(hash)
	if isOP {
		mid += " · OP"
	}
	// Avatar (clickable) + identity on the same line so it renders next to the name.
	return fmt.Sprintf(
		"\n\n---\n[<img src=\"%s\" width=\"20\" height=\"20\" align=\"absmiddle\" alt=\"%s avatar\" />](https://gitgost.livrasand.com) `goster-%s`[^1] · **%s** · karma **%d** · [Report](%s)\n\n%s",
		avatarURL, mid, hash, mid, karma, reportURL, github.CommentFootnote(),
	)
}

func CloseAnonymousIssueHandler(c *gin.Context) {
	if isPanicMode() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily suspended"})
		return
	}
	owner := c.Param("owner")
	repo := c.Param("repo")
	var req closeIssueRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	identity, _, _, ok := resolveIdentityForAction(c, req.IdentityToken, owner, repo)
	if !ok {
		return
	}
	_ = identity
	if policyRejected(c, "issues") {
		return
	}
	number, err := strconv.Atoi(c.Param("number"))
	if err != nil || number <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid issue number"})
		return
	}

	reason := strings.TrimSpace(strings.ToLower(req.Reason))
	if reason == "" {
		reason = "not_planned"
	}
	if reason != "not_planned" && reason != "duplicate" && reason != "completed" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "reason must be 'not_planned' or 'duplicate'"})
		return
	}
	if reason == "duplicate" && req.DuplicateOf <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "duplicate_of is required when reason is 'duplicate'"})
		return
	}
	if reason == "duplicate" && req.DuplicateOf == number {
		c.JSON(http.StatusBadRequest, gin.H{"error": "duplicate_of cannot be the same issue"})
		return
	}

	userToken := strings.TrimSpace(req.UserToken)
	if !isValidUserToken(userToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token is required"})
		return
	}
	hash := deriveHash(owner, repo, number, userToken)
	if !isThreadAuthor(c.Request.Context(), "issue", owner, repo, number, hash) {
		c.JSON(http.StatusForbidden, gin.H{"error": "only the anonymous issue author can close this issue"})
		return
	}

	prov := providerFromPath(c.Request.URL.Path)
	if req.GitHubToken != "" {
		if _, ok := prov.(*ghprovider.GitHubProvider); ok {
			issueURL, err := github.CloseAnonymousIssueWithToken(owner, repo, number, reason, req.DuplicateOf, req.GitHubToken)
			if err != nil && !strings.Contains(err.Error(), "issue closed but failed to add duplicate comment") {
				utils.Log("Error closing issue: %v", err)
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			if err != nil {
				utils.Log("Issue closed with warning: %v", err)
			}
			resp := gin.H{
				"issue_url": issueURL,
				"number":    number,
				"state":     "closed",
				"reason":    reason,
				"hash":      hash,
			}
			if reason == "duplicate" {
				resp["duplicate_of"] = req.DuplicateOf
			}
			c.JSON(http.StatusOK, withIdentityToken(resp, identity))
			return
		}
	}

	if err := prov.CloseAnonymousIssue(owner, repo, number, reason, req.DuplicateOf); err != nil {
		utils.Log("Error closing issue: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	resp := gin.H{
		"number": number,
		"state":  "closed",
		"reason": reason,
		"hash":   hash,
	}
	if reason == "duplicate" {
		resp["duplicate_of"] = req.DuplicateOf
	}
	c.JSON(http.StatusOK, withIdentityToken(resp, identity))
}

func DeleteAnonymousIssueHandler(c *gin.Context) {
	if isPanicMode() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily suspended"})
		return
	}
	owner := c.Param("owner")
	repo := c.Param("repo")
	var req deleteIssueRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	identity, _, _, ok := resolveIdentityForAction(c, req.IdentityToken, owner, repo)
	if !ok {
		return
	}
	_ = identity
	if policyRejected(c, "issues") {
		return
	}
	number, err := strconv.Atoi(c.Param("number"))
	if err != nil || number <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid issue number"})
		return
	}

	userToken := strings.TrimSpace(req.UserToken)
	if !isValidUserToken(userToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token is required"})
		return
	}
	hash := deriveHash(owner, repo, number, userToken)
	if !isThreadAuthor(c.Request.Context(), "issue", owner, repo, number, hash) {
		c.JSON(http.StatusForbidden, gin.H{"error": "only the anonymous issue author can delete this issue"})
		return
	}

	prov := providerFromPath(c.Request.URL.Path)
	if req.GitHubToken != "" {
		if _, ok := prov.(*ghprovider.GitHubProvider); ok {
			if err := github.DeleteAnonymousIssueWithToken(owner, repo, number, req.GitHubToken); err != nil {
				utils.Log("Error deleting issue: %v", err)
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, withIdentityToken(gin.H{"number": number, "deleted": true, "hash": hash}, identity))
			return
		}
	}

	if err := prov.DeleteAnonymousIssue(owner, repo, number); err != nil {
		utils.Log("Error deleting issue: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, withIdentityToken(gin.H{"number": number, "deleted": true, "hash": hash}, identity))
}

func DeleteAnonymousCommentHandler(c *gin.Context) {
	if isPanicMode() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily suspended"})
		return
	}
	owner := c.Param("owner")
	repo := c.Param("repo")
	identity, publicHash, _, ok := resolveIdentityForAction(c, "", owner, repo)
	if !ok {
		return
	}
	_ = identity
	_ = publicHash
	if policyRejected(c, "comments") {
		return
	}

	var req deleteCommentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	if strings.TrimSpace(req.IdentityToken) != "" {
		identity, publicHash, _, ok = resolveIdentityForAction(c, req.IdentityToken, owner, repo)
		if !ok {
			return
		}
		_ = identity
		_ = publicHash
	}
	number, err := strconv.Atoi(c.Param("number"))
	if err != nil || number <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid issue number"})
		return
	}
	commentURL := strings.TrimSpace(req.CommentURL)
	if commentURL == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "comment_url is required"})
		return
	}
	userToken := strings.TrimSpace(req.UserToken)
	if !isValidUserToken(userToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token is required"})
		return
	}

	hash := deriveHash(owner, repo, number, userToken)
	// Ownership is proven by the hash embedded in the comment body (checked by provider implementation).
	prov := providerFromPath(c.Request.URL.Path)
	if req.GitHubToken != "" {
		if _, ok := prov.(*ghprovider.GitHubProvider); ok {
			if err := github.DeleteAnonymousCommentWithToken(owner, repo, commentURL, hash, req.GitHubToken); err != nil {
				utils.Log("Error deleting comment: %v", err)
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusOK, withIdentityToken(gin.H{"deleted": true, "hash": hash}, identity))
			return
		}
	}

	if err := prov.DeleteAnonymousComment(owner, repo, number, commentURL, hash); err != nil {
		utils.Log("Error deleting comment: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, withIdentityToken(gin.H{"deleted": true, "hash": hash}, identity))
}

type editIssueRequest struct {
	Title         string `json:"title,omitempty"`
	Body          string `json:"body"`
	UserToken     string `json:"user_token"`
	GitHubToken   string `json:"github_token,omitempty"`
	CaptchaToken  string `json:"captcha_token"`
	IdentityToken string `json:"identity_token"`
}

type editCommentRequest struct {
	Body          string `json:"body"`
	UserToken     string `json:"user_token"`
	GitHubToken   string `json:"github_token,omitempty"`
	CaptchaToken  string `json:"captcha_token"`
	IdentityToken string `json:"identity_token"`
}

// editHashCandidates returns the ownership hashes a client may prove with.
// Creation stores the identity's public hash when an identity is present and
// the token-derived hash otherwise, so both are accepted here.
func editHashCandidates(owner, repo string, number int, userToken, publicHash string) []string {
	derived := deriveHash(owner, repo, number, userToken)
	if publicHash != "" && publicHash != derived {
		return []string{publicHash, derived}
	}
	return []string{derived}
}

// EditAnonymousIssueHandler updates the body (and optionally the title) of an
// anonymous issue. Only the thread author may edit.
func EditAnonymousIssueHandler(c *gin.Context) {
	if isPanicMode() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily suspended"})
		return
	}
	owner := c.Param("owner")
	repo := c.Param("repo")
	var req editIssueRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	identity, publicHash, _, ok := resolveIdentityForAction(c, req.IdentityToken, owner, repo)
	if !ok {
		return
	}
	if policyRejected(c, "issues") {
		return
	}
	number, err := strconv.Atoi(c.Param("number"))
	if err != nil || number <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid issue number"})
		return
	}
	if strings.TrimSpace(req.Body) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body is required"})
		return
	}
	userToken := strings.TrimSpace(req.UserToken)
	if !isValidUserToken(userToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token is required"})
		return
	}

	var hash string
	for _, candidate := range editHashCandidates(owner, repo, number, userToken, publicHash) {
		if isThreadAuthor(c.Request.Context(), "issue", owner, repo, number, candidate) {
			hash = candidate
			break
		}
	}
	if hash == "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "only the anonymous issue author can edit this issue"})
		return
	}

	prov := providerFromPath(c.Request.URL.Path)
	editor, ok := prov.(provider.AnonymousEditor)
	if !ok {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "editing is not supported on this provider"})
		return
	}
	if err := editor.EditAnonymousIssue(owner, repo, number, req.Title, req.Body, req.GitHubToken); err != nil {
		utils.Log("Error editing issue: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, withIdentityToken(gin.H{"number": number, "edited": true, "hash": hash}, identity))
}

// EditAnonymousCommentHandler replaces the body of an anonymous comment. The
// comment must carry the caller's ownership hash.
func EditAnonymousCommentHandler(c *gin.Context) {
	if isPanicMode() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily suspended"})
		return
	}
	owner := c.Param("owner")
	repo := c.Param("repo")
	var req editCommentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	identity, publicHash, _, ok := resolveIdentityForAction(c, req.IdentityToken, owner, repo)
	if !ok {
		return
	}
	if policyRejected(c, "comments") {
		return
	}
	number, err := strconv.Atoi(c.Param("number"))
	if err != nil || number <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid issue number"})
		return
	}
	commentID, err := strconv.ParseInt(c.Param("comment_id"), 10, 64)
	if err != nil || commentID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid comment id"})
		return
	}
	if strings.TrimSpace(req.Body) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body is required"})
		return
	}
	userToken := strings.TrimSpace(req.UserToken)
	if !isValidUserToken(userToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token is required"})
		return
	}

	prov := providerFromPath(c.Request.URL.Path)
	editor, ok := prov.(provider.AnonymousEditor)
	if !ok {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "editing is not supported on this provider"})
		return
	}

	// The legend is rebuilt with the same hash so the ownership marker survives
	// the edit. Karma is read, not incremented: an edit is not a new contribution.
	var editErr error
	var usedHash string
	for _, hash := range editHashCandidates(owner, repo, number, userToken, publicHash) {
		reports := getReportCountWithWindow(c.Request.Context(), hash)
		if reports > 5 {
			blockedIdentityResponse(c, hash)
			return
		}
		karma := getKarma(c.Request.Context(), hash)
		reportURL := fmt.Sprintf("%s://%s/v1/moderation/report?hash=%s", getScheme(c.Request), c.Request.Host, hash)
		isOP := isThreadAuthor(c.Request.Context(), "issue", owner, repo, number, hash)
		legend := formatCommentLegend(hash, karma, reportURL, isOP, commentAvatarURL(hash, prov))

		editErr = editor.EditAnonymousComment(owner, repo, number, commentID, hash, req.Body+legend, req.GitHubToken)
		if editErr == nil {
			usedHash = hash
			break
		}
		if !errors.Is(editErr, github.ErrCommentNotOwned) {
			break
		}
	}
	if editErr != nil {
		utils.Log("Error editing comment: %v", editErr)
		status := http.StatusBadRequest
		if errors.Is(editErr, github.ErrCommentNotOwned) {
			status = http.StatusForbidden
		}
		c.JSON(status, gin.H{"error": editErr.Error()})
		return
	}
	c.JSON(http.StatusOK, withIdentityToken(gin.H{"comment_id": commentID, "edited": true, "hash": usedHash}, identity))
}

// withIdentityToken adds the caller's identity token to a response so later
// requests can reuse the same anonymous identity (for example, to comment as
// the same contributor across threads). The token is echoed back only; the
// server does not reveal tokens belonging to other identities.
func withIdentityToken(resp gin.H, identity *anonymousIdentity) gin.H {
	if identity != nil && identity.Token != "" {
		resp["identity_token"] = identity.Token
	}
	return resp
}

func CreateAnonymousCommentHandler(c *gin.Context) {
	if isPanicMode() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily suspended"})
		return
	}
	owner := c.Param("owner")
	repo := c.Param("repo")
	numberStr := c.Param("number")
	number, err := strconv.Atoi(numberStr)
	if err != nil || number <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid issue number"})
		return
	}
	var req anonymousCommentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	identity, publicHash, _, ok := resolveIdentityForAction(c, req.IdentityToken, owner, repo)
	if !ok {
		return
	}
	if policyRejected(c, "comments") {
		return
	}
	if policy, _ := repoActionAllowed(c, "comments"); policyLimitReached(c, "comments", policy) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "repository has reached its anonymous comment limit"})
		return
	}

	if strings.TrimSpace(req.Body) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body is required"})
		return
	}

	if strings.TrimSpace(req.UserToken) != "" && !isValidUserToken(req.UserToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token too weak: minimum 12 printable characters"})
		return
	}

	userToken := req.UserToken
	if strings.TrimSpace(userToken) != "" && !isValidUserToken(userToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token too weak: minimum 12 printable characters"})
		return
	}
	if strings.TrimSpace(userToken) == "" {
		var tokenErr error
		if userToken, tokenErr = generateUserToken(); tokenErr != nil {
			utils.Log("generateUserToken: %v", tokenErr)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "token generation failed"})
			return
		}
	}
	threadHash := deriveHash(owner, repo, number, userToken)
	hash := publicHash
	if hash == "" {
		hash = threadHash
	}
	reports := getReportCountWithWindow(c.Request.Context(), hash)
	if reports > 5 {
		blockIdentityByPublicHash(c.Request.Context(), hash)
		blockedIdentityResponse(c, hash)
		return
	}
	if reports > 2 {
		if blocked := isFlaggedCooldown(hash); blocked {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "cooldown active due to reports"})
			return
		}
	}
	currentKarma := getKarma(c.Request.Context(), hash)
	karma := currentKarma + 1
	if reports > 2 {
		karma = 0
	}
	updateKarma(c.Request.Context(), hash, karma)
	if reports > 2 {
		markFlaggedAction(hash)
		if err := github.UpdateCommentsKarmaByHash(hash, 0); err != nil {
			utils.Log("Error updating comment karma for hash %s: %v", hash, err)
		}
	}
	reportURL := fmt.Sprintf("%s://%s/v1/moderation/report?hash=%s", getScheme(c.Request), c.Request.Host, hash)

	isOP := isThreadAuthor(c.Request.Context(), "issue", owner, repo, number, hash) || isThreadAuthor(c.Request.Context(), "issue", owner, repo, number, threadHash)
	prov := providerFromPath(c.Request.URL.Path)
	legend := formatCommentLegend(hash, karma, reportURL, isOP, commentAvatarURL(hash, prov))
	bodyWithLegend := req.Body + legend
	_ = identity

	if req.GitHubToken != "" {
		if _, ok := prov.(*ghprovider.GitHubProvider); ok {
			commentURL, err := github.CreateAnonymousCommentWithToken(owner, repo, number, bodyWithLegend, req.GitHubToken)
			if err != nil {
				utils.Log("Error creating comment: %v", err)
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			if dbClient != nil {
				if err := dbClient.InsertComment(c.Request.Context(), owner, repo, commentURL); err != nil {
					utils.Log("Error recording comment in DB: %v", err)
				}
			}
			publishIssueCommentNtfy(owner, repo, number, commentURL)
			c.JSON(http.StatusOK, withIdentityToken(gin.H{
				"comment_url":  commentURL,
				"hash":         hash,
				"karma":        karma,
				"alias":        gosterAlias(hash),
				"is_op":        isOP,
				"user_token":   userToken,
				"appeal_token": generateAppealToken(hash),
			}, identity))
			return
		}
	}
	commentURL, err := prov.CreateAnonymousComment(owner, repo, number, bodyWithLegend)
	if err != nil {
		utils.Log("Error creating comment: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if dbClient != nil {
		if err := dbClient.InsertComment(c.Request.Context(), owner, repo, commentURL); err != nil {
			utils.Log("Error recording comment in DB: %v", err)
		}
	}
	publishIssueCommentNtfy(owner, repo, number, commentURL)

	resp := gin.H{
		"comment_url":  commentURL,
		"hash":         hash,
		"karma":        karma,
		"alias":        gosterAlias(hash),
		"is_op":        isOP,
		"user_token":   userToken,
		"appeal_token": generateAppealToken(hash),
	}

	c.JSON(http.StatusOK, withIdentityToken(resp, identity))
}

func publishIssueCommentNtfy(owner, repo string, number int, commentURL string) {
	go func() {
		topic := github.NtfyTopicForIssue(owner, repo, strconv.Itoa(number))
		title := fmt.Sprintf("New comment · %s/%s#%d", owner, repo, number)
		msg := fmt.Sprintf("An anonymous comment was posted on the issue.\nComment: %s\nTopic: %s/%s", commentURL, github.NtfyBaseURL(), topic)
		actionBtn := fmt.Sprintf("http, View issue, %s/%s/%s/issues/%d, clear=true, method=GET", github.NtfyServiceURL(), owner, repo, number)
		if err := github.PublishNtfyIssueComment(owner, repo, strconv.Itoa(number), title, msg, actionBtn); err != nil {
			utils.Log("ntfy issue publish error %s/%s#%d: %v", owner, repo, number, err)
		} else {
			utils.Log("ntfy issue publish ok %s/%s#%d topic=%s", owner, repo, number, topic)
		}
	}()
}

func CreateAnonymousPRCommentHandler(c *gin.Context) {
	if isPanicMode() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily suspended"})
		return
	}
	owner := c.Param("owner")
	repo := c.Param("repo")
	numberStr := c.Param("number")
	number, err := strconv.Atoi(numberStr)
	if err != nil || number <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid PR number"})
		return
	}
	var req anonymousCommentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	identity, publicHash, _, ok := resolveIdentityForAction(c, req.IdentityToken, owner, repo)
	if !ok {
		return
	}
	if policyRejected(c, "comments") {
		return
	}
	if policy, _ := repoActionAllowed(c, "comments"); policyLimitReached(c, "comments", policy) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "repository has reached its anonymous comment limit"})
		return
	}

	if strings.TrimSpace(req.Body) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body is required"})
		return
	}

	if strings.TrimSpace(req.UserToken) != "" && !isValidUserToken(req.UserToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token too weak: minimum 12 printable characters"})
		return
	}

	userToken := req.UserToken
	if strings.TrimSpace(userToken) != "" && !isValidUserToken(userToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token too weak: minimum 12 printable characters"})
		return
	}
	if strings.TrimSpace(userToken) == "" {
		var tokenErr error
		if userToken, tokenErr = generateUserToken(); tokenErr != nil {
			utils.Log("generateUserToken: %v", tokenErr)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "token generation failed"})
			return
		}
	}
	threadHash := deriveHash(owner, repo, number, userToken)
	hash := publicHash
	if hash == "" {
		hash = threadHash
	}
	reports := getReportCountWithWindow(c.Request.Context(), hash)
	if reports > 5 {
		blockIdentityByPublicHash(c.Request.Context(), hash)
		blockedIdentityResponse(c, hash)
		return
	}
	if reports > 2 {
		if blocked := isFlaggedCooldown(hash); blocked {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "cooldown active due to reports"})
			return
		}
	}
	currentKarma := getKarma(c.Request.Context(), hash)
	karma := currentKarma + 1
	if reports > 2 {
		karma = 0
	}
	updateKarma(c.Request.Context(), hash, karma)
	if reports > 2 {
		markFlaggedAction(hash)
		if err := github.UpdateCommentsKarmaByHash(hash, 0); err != nil {
			utils.Log("Error updating PR comment karma for hash %s: %v", hash, err)
		}
	}
	reportURL := fmt.Sprintf("%s://%s/v1/moderation/report?hash=%s", getScheme(c.Request), c.Request.Host, hash)

	isOP := isThreadAuthor(c.Request.Context(), "pr", owner, repo, number, hash) || isThreadAuthor(c.Request.Context(), "pr", owner, repo, number, threadHash)
	prov := providerFromPath(c.Request.URL.Path)
	legend := formatCommentLegend(hash, karma, reportURL, isOP, commentAvatarURL(hash, prov))
	bodyWithLegend := req.Body + legend
	_ = identity

	if req.GitHubToken != "" {
		if _, ok := prov.(*ghprovider.GitHubProvider); ok {
			commentURL, err := github.CreateAnonymousPRCommentWithToken(owner, repo, number, bodyWithLegend, req.GitHubToken)
			if err != nil {
				utils.Log("Error creating PR comment: %v", err)
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			if dbClient != nil {
				if err := dbClient.InsertComment(c.Request.Context(), owner, repo, commentURL); err != nil {
					utils.Log("Error recording PR comment in DB: %v", err)
				}
			}
			c.JSON(http.StatusOK, withIdentityToken(gin.H{
				"comment_url":  commentURL,
				"hash":         hash,
				"karma":        karma,
				"alias":        gosterAlias(hash),
				"is_op":        isOP,
				"user_token":   userToken,
				"appeal_token": generateAppealToken(hash),
			}, identity))
			return
		}
	}
	commentURL, err := prov.CreateAnonymousPRComment(owner, repo, number, bodyWithLegend)
	if err != nil {
		utils.Log("Error creating PR comment: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if dbClient != nil {
		if err := dbClient.InsertComment(c.Request.Context(), owner, repo, commentURL); err != nil {
			utils.Log("Error recording PR comment in DB: %v", err)
		}
	}

	c.JSON(http.StatusOK, withIdentityToken(gin.H{
		"comment_url":  commentURL,
		"hash":         hash,
		"karma":        karma,
		"alias":        gosterAlias(hash),
		"is_op":        isOP,
		"user_token":   userToken,
		"appeal_token": generateAppealToken(hash),
	}, identity))
}

func CreateAnonymousDiscussionCommentHandler(c *gin.Context) {
	if isPanicMode() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily suspended"})
		return
	}
	owner := c.Param("owner")
	repo := c.Param("repo")
	numberStr := c.Param("number")
	number, err := strconv.Atoi(numberStr)
	if err != nil || number <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid discussion number"})
		return
	}
	var req anonymousCommentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	identity, publicHash, _, ok := resolveIdentityForAction(c, req.IdentityToken, owner, repo)
	if !ok {
		return
	}
	if policyRejected(c, "comments") {
		return
	}
	if policy, _ := repoActionAllowed(c, "comments"); policyLimitReached(c, "comments", policy) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "repository has reached its anonymous comment limit"})
		return
	}

	if strings.TrimSpace(req.Body) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body is required"})
		return
	}

	if strings.TrimSpace(req.UserToken) != "" && !isValidUserToken(req.UserToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token too weak: minimum 12 printable characters"})
		return
	}

	userToken := req.UserToken
	if strings.TrimSpace(userToken) != "" && !isValidUserToken(userToken) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user_token too weak: minimum 12 printable characters"})
		return
	}
	if strings.TrimSpace(userToken) == "" {
		var tokenErr error
		if userToken, tokenErr = generateUserToken(); tokenErr != nil {
			utils.Log("generateUserToken: %v", tokenErr)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "token generation failed"})
			return
		}
	}
	threadHash := deriveHash(owner, repo, number, userToken)
	hash := publicHash
	if hash == "" {
		hash = threadHash
	}
	reports := getReportCountWithWindow(c.Request.Context(), hash)
	if reports > 5 {
		blockIdentityByPublicHash(c.Request.Context(), hash)
		blockedIdentityResponse(c, hash)
		return
	}
	if reports > 2 {
		if blocked := isFlaggedCooldown(hash); blocked {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "cooldown active due to reports"})
			return
		}
	}
	currentKarma := getKarma(c.Request.Context(), hash)
	karma := currentKarma + 1
	if reports > 2 {
		karma = 0
	}
	updateKarma(c.Request.Context(), hash, karma)
	if reports > 2 {
		markFlaggedAction(hash)
	}
	reportURL := fmt.Sprintf("%s://%s/v1/moderation/report?hash=%s", getScheme(c.Request), c.Request.Host, hash)

	isOP := isThreadAuthor(c.Request.Context(), "discussion", owner, repo, number, hash) || isThreadAuthor(c.Request.Context(), "discussion", owner, repo, number, threadHash)
	prov := providerFromPath(c.Request.URL.Path)
	legend := formatCommentLegend(hash, karma, reportURL, isOP, commentAvatarURL(hash, prov))
	bodyWithLegend := req.Body + legend
	_ = identity

	if req.GitHubToken != "" {
		if _, ok := prov.(*ghprovider.GitHubProvider); ok {
			commentURL, err := github.CreateAnonymousDiscussionCommentWithToken(owner, repo, number, bodyWithLegend, req.GitHubToken)
			if err != nil {
				utils.Log("Error creating discussion comment: %v", err)
				c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
				return
			}
			if dbClient != nil {
				if err := dbClient.InsertComment(c.Request.Context(), owner, repo, commentURL); err != nil {
					utils.Log("Error recording discussion comment in DB: %v", err)
				}
			}
			c.JSON(http.StatusOK, withIdentityToken(gin.H{
				"comment_url":  commentURL,
				"hash":         hash,
				"karma":        karma,
				"alias":        gosterAlias(hash),
				"is_op":        isOP,
				"user_token":   userToken,
				"appeal_token": generateAppealToken(hash),
			}, identity))
			return
		}
	}
	commentURL, err := prov.CreateAnonymousDiscussionComment(owner, repo, number, bodyWithLegend)
	if err != nil {
		utils.Log("Error creating discussion comment: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	if dbClient != nil {
		if err := dbClient.InsertComment(c.Request.Context(), owner, repo, commentURL); err != nil {
			utils.Log("Error recording discussion comment in DB: %v", err)
		}
	}

	c.JSON(http.StatusOK, withIdentityToken(gin.H{
		"comment_url":  commentURL,
		"hash":         hash,
		"karma":        karma,
		"alias":        gosterAlias(hash),
		"is_op":        isOP,
		"user_token":   userToken,
		"appeal_token": generateAppealToken(hash),
	}, identity))
}

func renderReportForm(c *gin.Context, hash string, reports int, state, err, reportToken string) {
	c.Header("Content-Type", "text/html; charset=utf-8")
	_ = reportFormTmpl.Execute(c.Writer, gin.H{
		"Hash":        hash,
		"Reports":     reports,
		"State":       state,
		"Error":       err,
		"PolicyHTML":  reportPolicyHTML,
		"ReportToken": reportToken,
	})
}

func checkReportRateLimit(ip string) bool {
	count := windowAdd(reportRateLimitStore, ip, time.Now(), reportRateLimitWindow, reportRateLimitMax)
	return count > reportRateLimitMax
}

func newReportToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	token := hex.EncodeToString(b)
	reportTokens.Set(token, time.Now().Add(reportTokenTTL))
	return token
}

func consumeReportToken(token string) bool {
	if strings.TrimSpace(token) == "" {
		return false
	}
	expiry, ok := reportTokens.Get(token)
	if !ok {
		return false
	}
	reportTokens.Delete(token)
	return time.Now().Before(expiry)
}

func ReportHashHandler(c *gin.Context) {
	if c.Request.Method == http.MethodGet {
		hash := strings.TrimSpace(c.Query("hash"))
		if hash == "" {
			renderReportForm(c, "", 0, "no data", "Hash is required", newReportToken())
			return
		}
		if !isValidContentHash(hash) {
			renderReportForm(c, hash, 0, "invalid", "The hash format is not valid.", newReportToken())
			return
		}
		if isBlockedHash(hash) {
			renderReportForm(c, hash, 6, "blocked", "This hash is already banned/removed.", newReportToken())
			return
		}
		reports := getReportCountWithWindow(c.Request.Context(), hash)
		renderReportForm(c, hash, reports, reportStateLabel(reports), "", newReportToken())
		return
	}

	hash := strings.TrimSpace(c.PostForm("hash"))
	if hash == "" {
		renderReportForm(c, "", 0, "no data", "Hash is required.", newReportToken())
		return
	}

	if !isValidContentHash(hash) {
		renderReportForm(c, hash, 0, "invalid", "The hash format is not valid.", newReportToken())
		return
	}

	if isBlockedHash(hash) {
		renderReportForm(c, hash, 6, "blocked", "This hash is already banned/removed.", newReportToken())
		return
	}

	currentReports := getReportCountWithWindow(c.Request.Context(), hash)
	currentState := reportStateLabel(currentReports)
	ip := clientip.Key(c)
	if checkReportRateLimit(ip) {
		renderReportForm(c, hash, currentReports, currentState, fmt.Sprintf("Rate limit exceeded: max %d reports per hour per IP.", reportRateLimitMax), newReportToken())
		return
	}

	reportToken := strings.TrimSpace(c.PostForm("report_token"))
	if !consumeReportToken(reportToken) {
		renderReportForm(c, hash, currentReports, currentState, "Invalid or expired report token. Please reload the page.", newReportToken())
		return
	}

	reports := recordReport(c.Request.Context(), hash, ip)
	if reports >= 6 {
		blockIdentityByPublicHash(c.Request.Context(), hash)
		go func(h string) {
			if err := github.DeleteCommentsByHash(h); err != nil {
				utils.Log("Error deleting comments for hash %s: %v", h, err)
			}
		}(hash)
	}

	c.Header("Content-Type", "text/html; charset=utf-8")
	_ = reportThanksTmpl.Execute(c.Writer, gin.H{"Hash": hash, "Reports": reports, "State": reportStateLabel(reports)})
}

func recordReport(ctx context.Context, hash, ip string) int {
	reports := 0
	if dbClient != nil {
		_ = dbClient.DeleteOldReports(ctx, hash, time.Now().Add(-reportWindow))
		if exists, err := dbClient.HasReportFromIP(ctx, hash, ip); err == nil && exists {
			if count, err := dbClient.GetReportCount(ctx, hash); err == nil {
				return count
			}
			return 0
		}
		if err := dbClient.InsertReport(ctx, hash, ip); err == nil {
			if count, err := dbClient.GetReportCount(ctx, hash); err == nil {
				reports = count
			}
		}
	}

	if reports == 0 {
		now := time.Now()
		state := reportStore.Update(hash, func(s reportState, ok bool) reportState {
			if !ok || time.Since(s.First) > reportWindow {
				if ip == "" {
					return reportState{Count: 1, First: now}
				}
				return reportState{Count: 1, First: now, IPs: map[string]time.Time{ip: now}}
			}
			if ip != "" {
				if s.IPs == nil {
					s.IPs = make(map[string]time.Time)
				}
				if t, ok := s.IPs[ip]; ok && time.Since(t) <= reportWindow {
					return s
				}
				s.IPs[ip] = now
			}
			s.Count++
			return s
		})
		reports = state.Count
	}

	if reports >= 3 && reports <= 5 {
		updateKarma(ctx, hash, 0)
		markFlaggedAction(hash)
		if err := github.UpdateCommentsKarmaByHash(hash, 0); err != nil {
			utils.Log("Error updating comment karma for hash %s: %v", hash, err)
		}
	}

	return reports
}

func getReportCountWithWindow(ctx context.Context, hash string) int {
	if hash == "" {
		return 0
	}
	if dbClient != nil {
		_ = dbClient.DeleteOldReports(ctx, hash, time.Now().Add(-reportWindow))
		if count, err := dbClient.GetReportCount(ctx, hash); err == nil {
			if s, ok := reportStore.Get(hash); ok && s.Count > count {
				return s.Count
			}
			return count
		}
	}

	if s, ok := reportStore.Get(hash); ok {
		return s.Count
	}
	return 0
}

func reportStateLabel(count int) string {
	switch {
	case count >= 6:
		return "blocked"
	case count >= 3:
		return "flagged"
	default:
		return "logged"
	}
}

func blockIdentityByPublicHash(ctx context.Context, hash string) {
	if hash == "" {
		return
	}
	blockedStore.Set(hash, true)
	if dbClient == nil {
		return
	}
	id, err := getIdentityByPublicHash(ctx, hash)
	if err != nil || id == nil || id.TokenHash == "" {
		return
	}
	if err := dbClient.BlockAnonymousIdentity(ctx, id.TokenHash, "too many abuse reports"); err != nil {
		utils.Log("Error blocking identity for hash %s: %v", hash, err)
	}
}

func unblockIdentityByPublicHash(ctx context.Context, hash string) {
	if hash == "" {
		return
	}
	blockedStore.Delete(hash)
	reportStore.Delete(hash)
	if dbClient == nil {
		return
	}
	id, err := getIdentityByPublicHash(ctx, hash)
	if err != nil || id == nil || id.TokenHash == "" {
		return
	}
	if err := dbClient.UnblockAnonymousIdentity(ctx, id.TokenHash); err != nil {
		utils.Log("Error unblocking identity for hash %s: %v", hash, err)
		return
	}
	if err := dbClient.DeleteReportsByHash(ctx, hash); err != nil {
		utils.Log("Error deleting reports for hash %s: %v", hash, err)
	}
}

func setBlockedHash(hash string) {
	blockIdentityByPublicHash(context.Background(), hash)
}

func isBlockedHash(hash string) bool {
	if hash == "" {
		return false
	}
	blocked, _ := blockedStore.Peek(hash)
	if blocked {
		return true
	}
	if dbClient == nil {
		return false
	}
	id, err := getIdentityByPublicHash(context.Background(), hash)
	if err != nil || id == nil {
		return false
	}
	if id.Status == "blocked" {
		blockedStore.Set(hash, true)
		return true
	}
	return false
}

func isFlaggedCooldown(hash string) bool {
	if hash == "" {
		return false
	}
	last, ok := flaggedStore.Peek(hash)
	if !ok {
		return false
	}
	return time.Since(last) < flaggedCooldown
}

func markFlaggedAction(hash string) {
	if hash == "" {
		return
	}
	flaggedStore.Set(hash, time.Now())
}

func getSecretKey() []byte {
	identityMu.Lock()
	defer identityMu.Unlock()
	if secretKey != nil {
		return secretKey
	}
	for range 3 {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err == nil {
			secretKey = b
			return secretKey
		}
	}
	panic("crypto/rand unavailable: cannot derive moderation identity key")
}

func deriveHash(owner, repo string, number int, userToken string) string {
	input := fmt.Sprintf("%s/%s#%d|%s", owner, repo, number, userToken)
	h := hmac.New(sha256.New, getSecretKey())
	h.Write([]byte(input))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func generateUserToken() (string, error) {
	buf := make([]byte, 10)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("csprng failure: %w", err)
	}
	return strings.ToUpper(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(buf)), nil
}

func getKarma(ctx context.Context, hash string) int {
	if hash == "" {
		return 0
	}
	if karma, ok := karmaStore.Get(hash); ok {
		return karma
	}

	if dbClient != nil {
		if karma, err := dbClient.GetKarma(ctx, hash); err == nil {
			karmaStore.Set(hash, karma)
			return karma
		}
	}

	karmaStore.Set(hash, 0)
	return 0
}

func updateKarma(ctx context.Context, hash string, karma int) {
	karmaStore.Set(hash, karma)
	if dbClient != nil {
		_ = dbClient.UpsertKarma(ctx, hash, karma)
	}
}

func getScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	if scheme := r.Header.Get("X-Forwarded-Proto"); scheme == "https" && isTrustedProxyHost(r.Host) {
		return scheme
	}
	return "http"
}

func isTrustedProxyHost(host string) bool {
	serviceURL := os.Getenv("SERVICE_URL")
	if serviceURL == "" {
		serviceURL = "https://gitgost.livrasand.com"
	}
	if u, err := url.Parse(serviceURL); err == nil {
		return strings.EqualFold(host, u.Host)
	}
	return false
}

func BadgeHandler(c *gin.Context) {
	badge := c.Param("badge")
	switch badge {
	case "anonymous-friendly.svg":
		serveAnonymousFriendlyBadge(c)
	case "deployed.svg":
		if isPanicMode() {
			serveSuspendedBadge(c)
			return
		}
		serveDeployedBadge(c)
	default:
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "Badge not found"})
	}
}

func serveSuspendedBadge(c *gin.Context) {
	label := "gitGost"
	value := "suspended"
	labelW := 56
	valueW := 76
	totalW := labelW + valueW
	labelMid := labelW / 2
	valueMid := labelW + valueW/2

	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="20" role="img" aria-label="%s: %s" viewBox="0 0 %d 20">
  <title>%s: %s</title>
  <linearGradient id="s" x2="0" y2="100%%">
    <stop offset="0" stop-color="#bbb" stop-opacity=".1"/>
    <stop offset="1" stop-opacity=".1"/>
  </linearGradient>
  <clipPath id="r">
    <rect width="%d" height="20" rx="3" fill="#fff"/>
  </clipPath>
  <g clip-path="url(#r)">
    <rect width="%d" height="20" fill="#555"/>
    <rect x="%d" width="%d" height="20" fill="#e05d44"/>
    <rect width="%d" height="20" fill="url(#s)"/>
  </g>
  <g fill="#fff" text-anchor="middle" font-family="DejaVu Sans,Verdana,Geneva,sans-serif" font-size="110">
    <text x="%d" y="150" fill="#010101" fill-opacity=".3" transform="scale(.1)" textLength="%d" lengthAdjust="spacing">%s</text>
    <text x="%d" y="140" transform="scale(.1)" textLength="%d" lengthAdjust="spacing">%s</text>
    <text x="%d" y="150" fill="#010101" fill-opacity=".3" transform="scale(.1)" textLength="%d" lengthAdjust="spacing">%s</text>
    <text x="%d" y="140" transform="scale(.1)" textLength="%d" lengthAdjust="spacing">%s</text>
  </g>
</svg>`,
		totalW, label, value, totalW,
		label, value,
		totalW,
		labelW,
		labelW, valueW,
		totalW,
		labelMid*10, (labelW-10)*10, label,
		labelMid*10, (labelW-10)*10, label,
		valueMid*10, (valueW-6)*10, value,
		valueMid*10, (valueW-6)*10, value,
	)

	c.Header("Content-Type", "image/svg+xml")
	c.Header("Cache-Control", "no-cache, no-store")
	c.String(http.StatusOK, svg)
}

func serveAnonymousFriendlyBadge(c *gin.Context) {
	repo := c.Query("repo")
	verified := false
	if repo != "" {
		parts := strings.Split(repo, "/")
		if len(parts) == 2 || (c.Query("provider") == "gl" && len(parts) >= 2) {
			owner, repoName := strings.Join(parts[:len(parts)-1], "/"), parts[len(parts)-1]
			if c.Query("provider") == "gl" {
				verified = glprovider.New().IsRepoVerified(owner, repoName)
			} else if c.Query("provider") == "gt" {
				verified = gtprovider.New().IsRepoVerified(owner, repoName)
			} else {
				verified = github.IsRepoVerified(owner, repoName)
			}
		}
	}

	fillColor := "#4CAF50"
	if repo != "" && !verified {
		fillColor = "#9E9E9E"
	}

	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="230" height="20.909" role="img" aria-label="Anonymous Contributor Friendly" viewBox="0 0 230 20.909"><title>Anonymous Contributor Friendly</title><path id="s" x2="0" y2="100%%" d=""><stop offset="0" stop-color="#bbb" stop-opacity=".1"/><stop offset="1" stop-opacity=".1"/></path><clipPath id="r"><path width="220" height="20" rx="3" fill="#fff" d="M3.136 0H226.864A3.136 3.136 0 0 1 230 3.136V17.773A3.136 3.136 0 0 1 226.864 20.909H3.136A3.136 3.136 0 0 1 0 17.773V3.136A3.136 3.136 0 0 1 3.136 0z"/></clipPath><a href="https://gitgost.livrasand.com/" target="_blank" rel="noreferrer"><g clip-path="url(#r)"><path width="28" height="20" fill="black" d="M0 0H29.273V20.909H0V0z"/><path x="28" width="192" height="20" fill="%s" d="M29.273 0H230V20.909H29.273V0z"/><path width="220" height="20" fill="url(#s)" d="M0 0H230V20.909H0V0z"/></g><g fill="#fff" text-anchor="middle" font-family="Verdana,Geneva,DejaVu Sans,sans-serif" text-rendering="geometricPrecision" font-size="110"><g transform="matrix(.13 0 0 .13 8 3)"><path fill="#fff" d="M52.273 8.711c-19.219 0 -34.847 15.628 -34.847 34.851v43.558c0 4.786 3.925 8.715 8.711 8.715 3.582 0 6.534 -2.952 6.534 -6.534V84.943c0 -1.229 0.947 -2.177 2.177 -2.177s2.181 0.947 2.181 2.177v4.357c0 3.582 2.948 6.534 6.534 6.534 3.582 0 6.534 -2.952 6.534 -6.534V84.943c0 -1.229 0.947 -2.177 2.177 -2.177s2.177 0.947 2.177 2.177v4.357c0 3.582 2.952 6.534 6.534 6.534 3.586 0 6.534 -2.952 6.534 -6.534V84.943c0 -1.229 0.951 -2.177 2.181 -2.177s2.177 0.947 2.177 2.177v4.357c0 3.582 2.952 6.534 6.534 6.534 4.786 0 8.711 -3.929 8.711 -8.715V43.562c0 -19.223 -15.63 -34.851 -34.847 -34.851zM30.322 37.036c0.27 -0.024 0.539 0.008 0.801 0.086L52.273 43.468l21.142 -6.346a2.175 2.175 0 0 1 2.222 0.592c0.568 0.605 0.742 1.479 0.45 2.255l-6.534 17.426a2.175 2.175 0 0 1 -2.63 1.328L52.273 54.534l-14.649 4.186a2.175 2.175 0 0 1 -2.639 -1.328l-6.534 -17.425a2.17 2.17 0 0 1 1.871 -2.933z"/></g><text aria-hidden="true" x="1290" y="150" fill="#010101" fill-opacity=".3" transform="scale(.1)" textLength="1900">Anonymous Contributor Friendly</text><text x="1290" y="140" transform="scale(.1)" fill="#fff" textLength="1900">Anonymous Contributor Friendly</text></g></a></svg>`, fillColor)

	c.Header("Content-Type", "image/svg+xml")
	c.String(http.StatusOK, svg)
}

func serveDeployedBadge(c *gin.Context) {
	commit := c.Query("commit")
	if commit == "" {
		commit = commitHash
	}
	if len(commit) > 7 {
		commit = commit[:7]
	}

	c.Header("Content-Type", "image/svg+xml")
	c.Header("Cache-Control", "public, max-age=3600")

	label := "deployed"
	labelW := 64
	valueW := len(commit)*7 + 10
	if valueW < 30 {
		valueW = 30
	}
	totalW := labelW + valueW
	labelMidX := labelW / 2
	valueMidX := labelW + valueW/2

	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="20" role="img" aria-label="%s: %s" viewBox="0 0 %d 20">
  <title>%s: %s</title>
  <linearGradient id="s" x2="0" y2="100%%">
    <stop offset="0" stop-color="#bbb" stop-opacity=".1"/>
    <stop offset="1" stop-opacity=".1"/>
  </linearGradient>
  <clipPath id="r">
    <rect width="%d" height="20" rx="3" fill="#fff"/>
  </clipPath>
  <g clip-path="url(#r)">
    <rect width="%d" height="20" fill="#555"/>
    <rect x="%d" width="%d" height="20" fill="#0ea5e9"/>
    <rect width="%d" height="20" fill="url(#s)"/>
  </g>
  <g fill="#fff" text-anchor="middle" font-family="DejaVu Sans,Verdana,Geneva,sans-serif" font-size="110">
    <text x="%d" y="150" fill="#010101" fill-opacity=".3" transform="scale(.1)" textLength="%d" lengthAdjust="spacing">%s</text>
    <text x="%d" y="140" transform="scale(.1)" textLength="%d" lengthAdjust="spacing">%s</text>
    <text x="%d" y="150" fill="#010101" fill-opacity=".3" transform="scale(.1)" textLength="%d" lengthAdjust="spacing">%s</text>
    <text x="%d" y="140" transform="scale(.1)" textLength="%d" lengthAdjust="spacing">%s</text>
  </g>
</svg>`,
		totalW, label, commit, totalW,
		label, commit,
		totalW,
		labelW,
		labelW, valueW,
		totalW,
		labelMidX*10, (labelW-10)*10, label,
		labelMidX*10, (labelW-10)*10, label,
		valueMidX*10, (valueW-6)*10, commit,
		valueMidX*10, (valueW-6)*10, commit,
	)

	c.String(http.StatusOK, svg)
}

var (
	badgeCache = newBoundedMap[int](badgeCacheMax, 5*time.Minute)
)

func BadgePRCountHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")

	if !isValidRepoName(owner) || !isValidRepoName(repo) {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "Invalid owner or repo"})
		return
	}

	cacheKey := owner + "/" + repo
	count, ok := badgeCache.Get(cacheKey)
	if !ok {
		if dbClient != nil {
			if n, err := dbClient.GetPRCountByRepo(c.Request.Context(), owner, repo); err == nil {
				count = n
				badgeCache.Set(cacheKey, count)
			}
		}
	}

	label := "Anonymous PRs"
	value := fmt.Sprintf("%d", count)
	valueWidth := len(value)*7 + 16
	if valueWidth < 30 {
		valueWidth = 30
	}
	totalWidth := 100 + valueWidth
	labelMid := 50
	valueMid := 100 + valueWidth/2

	svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="20" role="img" aria-label="%s: %s" viewBox="0 0 %d 20">
  <title>%s: %s</title>
  <linearGradient id="s" x2="0" y2="100%%">
    <stop offset="0" stop-color="#bbb" stop-opacity=".1"/>
    <stop offset="1" stop-opacity=".1"/>
  </linearGradient>
  <clipPath id="r">
    <rect width="%d" height="20" rx="3" fill="#fff"/>
  </clipPath>
  <g clip-path="url(#r)">
    <rect width="100" height="20" fill="#555"/>
    <rect x="100" width="%d" height="20" fill="#4CAF50"/>
    <rect width="%d" height="20" fill="url(#s)"/>
  </g>
  <g fill="#fff" text-anchor="middle" font-family="DejaVu Sans,Verdana,Geneva,sans-serif" font-size="110">
    <text x="%d" y="150" fill="#010101" fill-opacity=".3" transform="scale(.1)" textLength="860" lengthAdjust="spacing">%s</text>
    <text x="%d" y="140" transform="scale(.1)" textLength="860" lengthAdjust="spacing">%s</text>
    <text x="%d" y="150" fill="#010101" fill-opacity=".3" transform="scale(.1)" textLength="%d" lengthAdjust="spacing">%s</text>
    <text x="%d" y="140" transform="scale(.1)" textLength="%d" lengthAdjust="spacing">%s</text>
  </g>
</svg>`,
		totalWidth, label, value, totalWidth,
		label, value,
		totalWidth,
		valueWidth,
		totalWidth,
		labelMid, label,
		labelMid, label,
		valueMid, (valueWidth - 16), value,
		valueMid, (valueWidth - 16), value,
	)

	c.Header("Content-Type", "image/svg+xml")
	c.Header("Cache-Control", "public, max-age=300")
	c.String(http.StatusOK, svg)
}

func PRStatusHandler(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	hash := strings.TrimSpace(c.Param("hash"))
	if hash == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "hash is required"})
		return
	}

	topic := github.NtfyTopicForPR(hash)
	subscribeURL := fmt.Sprintf("%s/%s", github.NtfyBaseURL(), topic)

	c.JSON(http.StatusOK, gin.H{
		"hash":          hash,
		"ntfy_topic":    topic,
		"subscribe_url": subscribeURL,
	})
}

func IssueStatusHandler(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	owner := strings.TrimSpace(c.Param("owner"))
	repo := strings.TrimSpace(c.Param("repo"))
	number := strings.TrimSpace(c.Param("number"))
	if owner == "" || repo == "" || number == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "owner, repo and number are required"})
		return
	}

	topic := github.NtfyTopicForIssue(owner, repo, number)
	subscribeURL := fmt.Sprintf("%s/%s", github.NtfyBaseURL(), topic)

	c.JSON(http.StatusOK, gin.H{
		"owner":         owner,
		"repo":          repo,
		"number":        number,
		"ntfy_topic":    topic,
		"subscribe_url": subscribeURL,
	})
}

func PRCheckHandler(c *gin.Context) {
	hash := strings.TrimSpace(c.Param("hash"))
	if hash == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "hash is required"})
		return
	}

	track, ok := getPRTrack(hash)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{
			"hash":    hash,
			"tracked": false,
			"error":   "PR not found. This endpoint only tracks PRs created through gitGost.",
		})
		return
	}

	prov := providerFromName(track.Provider)
	status, err := prov.GetMRStatus(track.Owner, track.Repo, track.Number)
	if err != nil {
		utils.Log("Error fetching MR status for %s/%s#%d: %v", track.Owner, track.Repo, track.Number, err)
		c.JSON(http.StatusOK, gin.H{
			"hash":      hash,
			"tracked":   true,
			"pr_number": track.Number,
			"owner":     track.Owner,
			"repo":      track.Repo,
			"pr_url":    track.PRURL,
			"error":     "could not fetch status from provider",
		})
		return
	}

	events := status.Events
	total := len(events)
	if total > 0 {
		provider.SortEvents(events)
	}
	if len(events) > 25 {
		events = events[len(events)-25:]
	}

	response := gin.H{
		"hash":         hash,
		"tracked":      true,
		"pr_number":    status.Number,
		"owner":        track.Owner,
		"repo":         track.Repo,
		"pr_url":       track.PRURL,
		"provider":     track.Provider,
		"state":        status.State,
		"title":        status.Title,
		"comments":     status.Comments,
		"updated_at":   status.UpdatedAt,
		"events_total": total,
	}

	if events != nil {
		response["events"] = events
	}

	if status.ETag != "" && status.ETag != track.LastETag {
		prTrackMu.Lock()
		if t, ok := prTrackStore[hash]; ok {
			t.LastETag = status.ETag
		}
		prTrackMu.Unlock()
	}

	c.JSON(http.StatusOK, response)
}

func VerifyHandler(c *gin.Context) {
	shortHash := commitHash
	if len(shortHash) > 7 {
		shortHash = shortHash[:7]
	}

	baseURL := fmt.Sprintf("%s://%s", getScheme(c.Request), c.Request.Host)

	repoSlug := strings.TrimPrefix(sourceRepo, "https://github.com/")
	githubCommitURL := fmt.Sprintf("https://github.com/%s/commit/%s", repoSlug, commitHash)
	githubAttestURL := fmt.Sprintf("https://github.com/%s/attestations", repoSlug)
	sigstoreSearchURL := fmt.Sprintf("https://search.sigstore.dev/?hash=%s", commitHash)
	rekorSearchURL := fmt.Sprintf("https://rekor.sigstore.dev/api/v1/log/entries?logIndex=0&limit=1&search=%s", commitHash)

	body := fmt.Sprintf(`# gitGost Verification

## Currently Deployed Commit

%s

Full source: %s/health

## Independent Third-Party Verification (no trust in operator required)

The CI pipeline signs every build via Sigstore (Rekor transparency log).
These records are IMMUTABLE and controlled by neither gitGost nor Leapcell.

### 1. GitHub Attestations (easiest)

Every build on main generates a cryptographic attestation via actions/attest-build-provenance.
The attestation is anchored in Sigstore's public transparency log.

`+"```bash"+`
# Requires GitHub CLI (gh)
curl -o gitgost-server %s/gitgost-bin
gh attestation verify gitgost-server --repo %s
# Expected: ✓ Verification succeeded
`+"```"+`

Browse all attestations: %s

### 2. Sigstore / Rekor Transparency Log (independent)

The build provenance is recorded in Rekor, a public append-only log auditable by anyone.
No operator action can remove or alter it.

Search for this commit's entry:
  %s

Rekor API (raw):
  %s

### 3. Source Code Verification (always available)

Confirm that the deployed commit exists and is public on GitHub:

`+"```bash"+`
# 1. Get the deployed commit
curl %s/health
# → {"deployedCommit": "%s", ...}

# 2. Verify the commit exists in the public repo
# Visit: %s
`+"```"+`

If the commit exists on GitHub → the running code is 100%% auditable.

### 4. Local Binary Rebuild (deepest verification)

Reproduce the exact binary with the same environment used in CI (Linux amd64, CGO disabled):

`+"```bash"+`
# Requires Docker
git clone %s
cd gitGost
git checkout %s

docker run --rm \
  -v "$(pwd)":/src \
  -w /src \
  -e CGO_ENABLED=0 \
  -e GOOS=linux \
  -e GOARCH=amd64 \
  golang:alpine \
  go build -trimpath \
    -ldflags="-s -w -X 'github.com/livrasand/gitGost/internal/http.commitHash=%s'" \
    -o gitgost-local ./cmd/server

curl -o gitgost-server %s/gitgost-bin
sha256sum gitgost-local gitgost-server
# Hashes must be identical
`+"```"+`

Note: -trimpath and identical ldflags are required for reproducibility.
Compiling on macOS produces a different binary due to OS/arch differences.

## Known Limitation

Binary verification confirms the binary on disk matches the source.
It cannot cryptographically prove the running process in Leapcell's environment
has not been patched in memory. This is an inherent limit of any hosted service.
If this threat model is unacceptable, self-host gitGost: it is fully open source.

## Complete Source Code

%s

## Security

This endpoint exposes only public data: commit hash and repository URL.
It does not expose environment variables, tokens, keys, or internal configuration.
`,
		commitHash, baseURL,
		baseURL, repoSlug, githubAttestURL,
		sigstoreSearchURL, rekorSearchURL,
		baseURL, commitHash, githubCommitURL,
		sourceRepo, shortHash, commitHash, baseURL,
		sourceRepo)

	c.Header("Content-Type", "text/plain; charset=utf-8")
	c.String(http.StatusOK, body)
}

func InstallScriptHandler(c *gin.Context) {
	c.Header("Content-Type", "text/x-shellscript; charset=utf-8")
	c.Header("Content-Disposition", "inline; filename=\"install.sh\"")
	c.File("./web/install.sh")
}

func BinaryHandler(c *gin.Context) {
	exePath, err := os.Readlink("/proc/self/exe")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "binary not accessible on this platform"})
		return
	}

	f, err := os.Open(exePath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not open binary"})
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not stat binary"})
		return
	}

	c.Header("Content-Disposition", "attachment; filename=\"gitgost\"")
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Length", fmt.Sprintf("%d", info.Size()))
	c.Header("X-Deployed-Commit", commitHash)
	c.Header("X-Source-Repo", sourceRepo)
	c.Status(http.StatusOK)
	io.Copy(c.Writer, f)
}

func forgejoProxyHandler(c *gin.Context, name, baseURL, tokenEnv, prefix string) {
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.AbortWithStatusJSON(http.StatusMethodNotAllowed, gin.H{"error": "only GET/HEAD allowed"})
		return
	}

	path := strings.TrimPrefix(c.Request.URL.Path, prefix)
	if path == "" || strings.Contains(path, "..") {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid " + name + " API path"})
		return
	}

	allowedAPIPath := strings.HasPrefix(path, "api/v1/")
	allowedRawPath := strings.Contains(path, "/raw/branch/")
	if !allowedAPIPath && !allowedRawPath {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "path not allowed"})
		return
	}

	target := strings.TrimRight(baseURL, "/") + "/" + path
	if c.Request.URL.RawQuery != "" {
		target += "?" + c.Request.URL.RawQuery
	}

	req, err := http.NewRequest(c.Request.Method, target, nil)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "failed to build request"})
		return
	}

	if allowedAPIPath {
		if token := strings.TrimSpace(os.Getenv(tokenEnv)); token != "" {
			req.Header.Set("Authorization", "token "+token)
		} else if auth := c.GetHeader("Authorization"); auth != "" {
			req.Header.Set("Authorization", auth)
		}
	}
	req.Header.Set("User-Agent", "gitGost/1.0")
	if accept := c.GetHeader("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}

	client := newSafeHTTPClient(45 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		time.Sleep(500 * time.Millisecond)
		resp, err = client.Do(req)
	}
	if err != nil {
		utils.Log("%s proxy error: %v", name, err)
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "failed to reach " + name})
		return
	}
	if allowedAPIPath && resp.StatusCode == http.StatusForbidden && req.Header.Get("Authorization") != "" {
		anonReq := req.Clone(c.Request.Context())
		anonReq.Header.Del("Authorization")
		if anonResp, anonErr := client.Do(anonReq); anonErr == nil {
			resp.Body.Close()
			resp = anonResp
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound && strings.HasSuffix(path, "/contributors") {
		c.Writer.Header().Set("Content-Type", "application/json")
		c.Writer.WriteHeader(http.StatusOK)
		c.Writer.Write([]byte("[]"))
		return
	}

	for _, h := range []string{"Content-Type", "Content-Length", "Cache-Control", "ETag", "Link", "X-Total-Count", "X-Total", "X-Page", "X-PerPage", "X-PageCount", "X-HasMore"} {
		if v := resp.Header.Get(h); v != "" {
			c.Writer.Header().Set(h, v)
		}
	}
	if expose := resp.Header.Get("Access-Control-Expose-Headers"); expose != "" {
		c.Writer.Header().Set("Access-Control-Expose-Headers", expose)
	}
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(c.Writer, resp.Body); err != nil {
		utils.Log("%s proxy copy error: %v", name, err)
	}
}

func CodebergProxyHandler(c *gin.Context) {
	forgejoProxyHandler(c, "Codeberg", "https://codeberg.org", "CODEBERG_TOKEN", "/api/cb-proxy/")
}

func GiteaProxyHandler(c *gin.Context) {
	forgejoProxyHandler(c, "Gitea", giteaconf.BaseURL(), giteaconf.TokenEnvVar, "/api/gt-proxy/")
}

func GitLabProxyHandler(c *gin.Context) {
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.AbortWithStatusJSON(http.StatusMethodNotAllowed, gin.H{"error": "only GET/HEAD allowed"})
		return
	}

	escapedPath := c.Request.URL.EscapedPath()
	if c.Request.URL.RawPath != "" {
		escapedPath = c.Request.URL.RawPath
	}
	path := strings.TrimPrefix(escapedPath, "/api/gl-proxy/")
	if path == "" || strings.Contains(path, "..") || (!strings.HasPrefix(path, "api/v4/") && !strings.Contains(path, "/-/raw/")) {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid GitLab API path"})
		return
	}

	target := "https://gitlab.com/" + path
	if c.Request.URL.RawQuery != "" {
		target += "?" + c.Request.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(c.Request.Context(), c.Request.Method, target, nil)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "failed to build request"})
		return
	}
	if token := os.Getenv("GITLAB_TOKEN"); token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	} else if auth := c.GetHeader("Authorization"); auth != "" {
		req.Header.Set("PRIVATE-TOKEN", strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(auth, "token "), "Bearer ")))
	}
	req.Header.Set("Accept", c.GetHeader("Accept"))
	req.Header.Set("User-Agent", "gitGost/1.0")

	resp, err := (newSafeHTTPClient(45 * time.Second)).Do(req)
	if err != nil {
		utils.Log("GitLab proxy error: %v", err)
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "failed to reach GitLab"})
		return
	}
	defer resp.Body.Close()
	for _, header := range []string{"Content-Type", "Cache-Control", "ETag", "Link", "X-Total", "X-Total-Pages", "X-Page", "X-Per-Page"} {
		if value := resp.Header.Get(header); value != "" {
			c.Writer.Header().Set(header, value)
		}
	}
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(c.Writer, resp.Body); err != nil {
		utils.Log("GitLab proxy copy error: %v", err)
	}
}

func GitHubRawProxyHandler(c *gin.Context) {
	githubMediaProxy(c, "https://raw.githubusercontent.com/", "raw.githubusercontent.com", "/api/gh-raw/")
}

func githubMediaProxy(c *gin.Context, host, name, prefix string) {
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.AbortWithStatusJSON(http.StatusMethodNotAllowed, gin.H{"error": "only GET/HEAD allowed"})
		return
	}
	_ = name
	path := strings.TrimPrefix(c.Request.URL.Path, prefix)
	if path == "" || strings.Contains(path, "..") {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid media path"})
		return
	}

	target := host + path
	if c.Request.URL.RawQuery != "" {
		target += "?" + c.Request.URL.RawQuery
	}

	req, err := http.NewRequestWithContext(c.Request.Context(), c.Request.Method, target, nil)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "failed to build request"})
		return
	}
	req.Header.Set("User-Agent", "gitGost/1.0")
	req.Header.Set("Accept", c.GetHeader("Accept"))

	client := newSafeHTTPClient(45 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitHub %s proxy error: %v", name, err)
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "failed to reach " + name})
		return
	}
	defer resp.Body.Close()

	for _, h := range []string{"Content-Type", "Content-Length", "Cache-Control", "ETag"} {
		if v := resp.Header.Get(h); v != "" {
			c.Writer.Header().Set(h, v)
		}
	}
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(c.Writer, resp.Body); err != nil {
		utils.Log("GitHub %s proxy copy error: %v", name, err)
	}
}

func GitHubCamoProxyHandler(c *gin.Context) {
	githubMediaProxy(c, "https://camo.githubusercontent.com/", "camo.githubusercontent.com", "/api/gh-camo/")
}

func GitHubImagesProxyHandler(c *gin.Context) {
	githubMediaProxy(c, "https://user-images.githubusercontent.com/", "user-images.githubusercontent.com", "/api/gh-img/")
}

func GitHubAvatarProxyHandler(c *gin.Context) {
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		c.AbortWithStatusJSON(http.StatusMethodNotAllowed, gin.H{"error": "only GET/HEAD allowed"})
		return
	}

	path := strings.TrimPrefix(c.Request.URL.Path, "/api/gh-avatar/")
	if path == "" || strings.Contains(path, "..") {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid avatar path"})
		return
	}

	target := "https://avatars.githubusercontent.com/" + path
	if c.Request.URL.RawQuery != "" {
		target += "?" + c.Request.URL.RawQuery
	}

	req, err := http.NewRequestWithContext(c.Request.Context(), c.Request.Method, target, nil)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "failed to build request"})
		return
	}
	req.Header.Set("User-Agent", "gitGost/1.0")

	client := newSafeHTTPClient(45 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitHub avatar proxy error: %v", err)
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "failed to reach avatars.githubusercontent.com"})
		return
	}
	defer resp.Body.Close()

	for _, h := range []string{"Content-Type", "Content-Length", "Cache-Control", "ETag"} {
		if v := resp.Header.Get(h); v != "" {
			c.Writer.Header().Set(h, v)
		}
	}
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(c.Writer, resp.Body); err != nil {
		utils.Log("GitHub avatar proxy copy error: %v", err)
	}
}

type ghProxyCacheEntry struct {
	body        []byte
	contentType string
	etag        string
	cachedAt    time.Time
}

const (
	ghProxyCacheMaxEntries = 1000
	ghProxyCacheMaxBody    = 2 << 20
)

var (
	ghProxyCacheMu sync.Mutex
	ghProxyCache   = map[string]ghProxyCacheEntry{}
)

func ghProxyCacheGet(key string) (ghProxyCacheEntry, bool) {
	ghProxyCacheMu.Lock()
	defer ghProxyCacheMu.Unlock()
	e, ok := ghProxyCache[key]
	return e, ok
}

func ghProxyCachePut(key string, e ghProxyCacheEntry) {
	ghProxyCacheMu.Lock()
	defer ghProxyCacheMu.Unlock()
	if len(ghProxyCache) >= ghProxyCacheMaxEntries {
		var oldestKey string
		var oldest time.Time
		for k, v := range ghProxyCache {
			if oldestKey == "" || v.cachedAt.Before(oldest) {
				oldestKey, oldest = k, v.cachedAt
			}
		}
		delete(ghProxyCache, oldestKey)
	}
	ghProxyCache[key] = e
}

func GitHubAPIProxyHandler(c *gin.Context) {
	path := strings.TrimPrefix(c.Request.URL.Path, "/api/gh-proxy/")
	if path == "" || strings.Contains(path, "..") {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid GitHub API path"})
		return
	}

	target := "https://api.github.com/" + path
	if c.Request.URL.RawQuery != "" {
		target += "?" + c.Request.URL.RawQuery
	}
	fallbackToken := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(c.GetHeader("Authorization"), "token "), "Bearer "))
	cacheKey := target
	if fallbackToken != "" {
		sum := sha256.Sum256([]byte(fallbackToken))
		cacheKey += "|" + hex.EncodeToString(sum[:8])
	}
	entry, hasEntry := ghProxyCacheGet(cacheKey)
	resp, err := doGitHubWithTokenRotation(newSafeHTTPClient(15*time.Second), func(token string) (*http.Request, error) {
		req, requestErr := http.NewRequestWithContext(c.Request.Context(), c.Request.Method, target, nil)
		if requestErr != nil {
			return nil, requestErr
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		if hasEntry && entry.etag != "" {
			req.Header.Set("If-None-Match", entry.etag)
		}
		req.Header.Set("Accept", c.GetHeader("Accept"))
		req.Header.Set("User-Agent", "gitGost")
		return req, nil
	}, fallbackToken)
	if err != nil {
		utils.Log("GitHub API proxy error: %v", err)
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "failed to reach GitHub"})
		return
	}
	defer resp.Body.Close()

	if hasEntry && (resp.StatusCode == http.StatusNotModified ||
		resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests) {
		if resp.StatusCode != http.StatusNotModified {
			utils.Log("GitHub API proxy rate-limited for %s; serving cached copy from %s", path, entry.cachedAt.Format(time.RFC3339))
		}
		c.Writer.Header().Set("Content-Type", entry.contentType)
		c.Writer.Header().Set("X-GitGost-Cache", "hit")
		c.Writer.WriteHeader(http.StatusOK)
		c.Writer.Write(entry.body)
		return
	}

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, ghProxyCacheMaxBody+1))
	if readErr == nil && resp.StatusCode == http.StatusOK && len(body) <= ghProxyCacheMaxBody {
		ghProxyCachePut(cacheKey, ghProxyCacheEntry{
			body:        body,
			contentType: resp.Header.Get("Content-Type"),
			etag:        resp.Header.Get("ETag"),
			cachedAt:    time.Now(),
		})
	}

	for _, header := range []string{"Content-Type", "Cache-Control", "ETag", "Link", "X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset"} {
		if value := resp.Header.Get(header); value != "" {
			c.Writer.Header().Set(header, value)
		}
	}
	c.Writer.WriteHeader(resp.StatusCode)
	if readErr != nil {
		io.Copy(c.Writer, resp.Body)
		return
	}
	if _, err := c.Writer.Write(body); err != nil {
		utils.Log("GitHub API proxy write error: %v", err)
	}
}

func starsAsInt(v interface{}) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func SearchHandler(c *gin.Context) {
	query := c.Query("q")
	provider := c.Query("provider")
	topicParam := c.Query("topic")

	if query == "" && topicParam == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "query parameter required"})
		return
	}

	results := []gin.H{}

	if topicParam == "" && strings.HasPrefix(query, "topic:") {
		if topic := strings.TrimSpace(strings.TrimPrefix(query, "topic:")); topic != "" {
			topicParam = topic
		}
	}

	ghQuery := query
	glQuery := query
	cbQuery := query
	if topicParam != "" {
		ghQuery = "topic:" + topicParam
		glQuery = topicParam
		cbQuery = topicParam
	}
	gtQuery := cbQuery

	if provider == "gh" || provider == "all" || provider == "" {
		ghResults := searchGitHub(ghQuery)
		results = append(results, ghResults...)
	}

	if provider == "gl" || provider == "all" || provider == "" {
		glResults := searchGitLab(glQuery)
		results = append(results, glResults...)
	}

	if provider == "cb" || provider == "all" || provider == "" {
		cbResults := searchCodeberg(cbQuery, topicParam)
		results = append(results, cbResults...)
	}

	if provider == "gt" || provider == "all" || provider == "" {
		gtResults := searchGitea(gtQuery, topicParam)
		results = append(results, gtResults...)
	}

	sort.Slice(results, func(i, j int) bool {
		si := starsAsInt(results[i]["stars"])
		sj := starsAsInt(results[j]["stars"])
		return si > sj
	})

	c.JSON(http.StatusOK, gin.H{
		"query":   query,
		"results": results,
	})
}

func searchGitHub(query string) []gin.H {
	results := []gin.H{}

	apiURL := fmt.Sprintf("https://api.github.com/search/repositories?q=%s&sort=stars&order=desc&per_page=100", url.QueryEscape(query))

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return results
	}
	if token := tokenpool.NextGitHubToken(); token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitHub search error: %v", err)
		return results
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitHub search returned status: %d", resp.StatusCode)
		return results
	}

	var data struct {
		Items []struct {
			Name     string `json:"name"`
			FullName string `json:"full_name"`
			Owner    struct {
				Login string `json:"login"`
			} `json:"owner"`
			Description string   `json:"description"`
			Stargazers  int      `json:"stargazers_count"`
			Forks       int      `json:"forks_count"`
			Language    string   `json:"language"`
			Topics      []string `json:"topics"`
		} `json:"items"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		utils.Log("GitHub search decode error: %v", err)
		return results
	}

	for _, item := range data.Items {
		results = append(results, gin.H{
			"provider":    "github",
			"name":        item.Name,
			"full_name":   item.FullName,
			"owner":       item.Owner.Login,
			"description": item.Description,
			"stars":       item.Stargazers,
			"forks":       item.Forks,
			"language":    item.Language,
			"topics":      item.Topics,
			"url":         fmt.Sprintf("/gh/%s/%s", item.Owner.Login, item.Name),
		})
	}

	return results
}

func searchForgejo(query, topic, apiBase, tokenEnv, providerName, urlPrefix string) []gin.H {
	results := []gin.H{}

	q := query
	if topic != "" {
		q = topic
	}

	params := url.Values{}
	params.Set("q", q)
	params.Set("sort", "stars")
	params.Set("order", "desc")
	params.Set("limit", "100")
	if topic != "" {
		params.Set("topic", "true")
	}

	apiURL := strings.TrimRight(apiBase, "/") + "/repos/search?" + params.Encode()

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return results
	}
	if token := os.Getenv(tokenEnv); token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("%s search error: %v", providerName, err)
		return results
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("%s search returned status: %d", providerName, resp.StatusCode)
		return results
	}

	var data struct {
		Data []struct {
			Name        string `json:"name"`
			FullName    string `json:"full_name"`
			Description string `json:"description"`
			Stars       int    `json:"stars_count"`
			Forks       int    `json:"forks_count"`
			Language    string `json:"language"`
			Owner       struct {
				Login string `json:"login"`
			} `json:"owner"`
		} `json:"data"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		utils.Log("%s search decode error: %v", providerName, err)
		return results
	}

	for _, item := range data.Data {
		owner := item.Owner.Login
		if owner == "" {
			parts := strings.Split(item.FullName, "/")
			if len(parts) >= 2 {
				owner = parts[0]
			}
		}
		results = append(results, gin.H{
			"provider":    providerName,
			"name":        item.Name,
			"full_name":   item.FullName,
			"owner":       owner,
			"description": item.Description,
			"stars":       item.Stars,
			"forks":       item.Forks,
			"language":    item.Language,
			"url":         fmt.Sprintf("%s/%s/%s", urlPrefix, owner, item.Name),
		})
	}

	return results
}

func searchCodeberg(query, topic string) []gin.H {
	return searchForgejo(query, topic, "https://codeberg.org/api/v1", "CODEBERG_TOKEN", "codeberg", "/cb")
}

func searchGitea(query, topic string) []gin.H {
	return searchForgejo(query, topic, giteaconf.APIBase(), giteaconf.TokenEnvVar, "gitea", "/gt")
}

type gitLabLangCacheEntry struct {
	language string
	at       time.Time
}

var gitLabLanguageCache sync.Map

const gitLabLanguageCacheTTL = 24 * time.Hour

func getGitLabPrimaryLanguage(projectID int, token string) string {
	if projectID == 0 {
		return ""
	}
	if v, ok := gitLabLanguageCache.Load(projectID); ok {
		if entry := v.(gitLabLangCacheEntry); time.Since(entry.at) < gitLabLanguageCacheTTL {
			return entry.language
		}
	}
	client := newSafeHTTPClient(3 * time.Second)
	url := fmt.Sprintf("https://gitlab.com/api/v4/projects/%d/languages", projectID)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return ""
	}
	if token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var langs map[string]float64
	if err := json.NewDecoder(resp.Body).Decode(&langs); err != nil {
		return ""
	}
	var primary string
	var maxPct float64
	for lang, pct := range langs {
		if pct > maxPct {
			maxPct = pct
			primary = lang
		}
	}
	gitLabLanguageCache.Store(projectID, gitLabLangCacheEntry{language: primary, at: time.Now()})
	return primary
}

func searchGitLab(query string) []gin.H {
	results := []gin.H{}

	url := fmt.Sprintf("https://gitlab.com/api/v4/projects?search=%s&order_by=star_count&sort=desc&per_page=100", url.QueryEscape(query))

	glToken := os.Getenv("GITLAB_TOKEN")
	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return results
	}
	if glToken != "" {
		req.Header.Set("PRIVATE-TOKEN", glToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitLab search error: %v", err)
		return results
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitLab search returned status: %d", resp.StatusCode)
		return results
	}

	var data []struct {
		ID                int    `json:"id"`
		Name              string `json:"name"`
		PathWithNamespace string `json:"path_with_namespace"`
		Description       string `json:"description"`
		StarCount         int    `json:"star_count"`
		ForksCount        int    `json:"forks_count"`
		Language          string `json:"language"`
		Namespace         struct {
			Path string `json:"path"`
		} `json:"namespace"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		utils.Log("GitLab search decode error: %v", err)
		return results
	}

	langs := make([]string, len(data))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 10)
	for i, item := range data {
		if item.Language != "" {
			continue
		}
		wg.Add(1)
		go func(idx, id int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			langs[idx] = getGitLabPrimaryLanguage(id, glToken)
		}(i, item.ID)
	}
	wg.Wait()

	for i, item := range data {
		parts := strings.Split(item.PathWithNamespace, "/")
		if len(parts) < 2 {
			continue
		}
		owner := strings.Join(parts[:len(parts)-1], "/")
		language := item.Language
		if language == "" {
			language = langs[i]
		}

		results = append(results, gin.H{
			"provider":    "gitlab",
			"name":        item.Name,
			"full_name":   item.PathWithNamespace,
			"owner":       owner,
			"description": item.Description,
			"stars":       item.StarCount,
			"forks":       item.ForksCount,
			"language":    language,
			"url":         fmt.Sprintf("/gl/%s", item.PathWithNamespace),
		})
	}

	return results
}

func UsersSearchHandler(c *gin.Context) {
	query := strings.TrimSpace(c.Query("q"))
	provider := c.Query("provider")

	if query == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "query parameter required"})
		return
	}

	clientToken := ""
	if auth := c.GetHeader("Authorization"); auth != "" {
		clientToken = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(auth, "token "), "Bearer "))
	}

	type searchResult struct {
		results []gin.H
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 45*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	ghChan := make(chan searchResult, 1)
	glChan := make(chan searchResult, 1)
	cbChan := make(chan searchResult, 1)
	gtChan := make(chan searchResult, 1)

	if provider == "gh" || provider == "all" || provider == "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ghChan <- searchResult{results: searchGitHubUsers(query, clientToken)}
		}()
	} else {
		ghChan <- searchResult{results: []gin.H{}}
	}

	if provider == "gl" || provider == "all" || provider == "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			glChan <- searchResult{results: searchGitLabUsers(query, clientToken)}
		}()
	} else {
		glChan <- searchResult{results: []gin.H{}}
	}

	if provider == "cb" || provider == "all" || provider == "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cbChan <- searchResult{results: searchCodebergUsers(query, clientToken)}
		}()
	} else {
		cbChan <- searchResult{results: []gin.H{}}
	}

	if provider == "gt" || provider == "all" || provider == "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gtChan <- searchResult{results: searchGiteaUsers(query, clientToken)}
		}()
	} else {
		gtChan <- searchResult{results: []gin.H{}}
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "upstream search timed out"})
		return
	}
	close(ghChan)
	close(glChan)
	close(cbChan)
	close(gtChan)

	results := []gin.H{}
	results = append(results, (<-ghChan).results...)
	results = append(results, (<-glChan).results...)
	results = append(results, (<-cbChan).results...)
	results = append(results, (<-gtChan).results...)

	c.JSON(http.StatusOK, gin.H{
		"query":   query,
		"results": results,
	})
}

func CodeSearchHandler(c *gin.Context) {
	query := strings.TrimSpace(c.Query("q"))
	owner := strings.TrimSpace(c.Query("owner"))
	repo := strings.TrimSpace(c.Query("repo"))
	provider := c.DefaultQuery("provider", "gh")
	if query == "" || owner == "" || repo == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "q, owner and repo parameters are required"})
		return
	}
	if provider != "gh" {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "provider code search is not available"})
		return
	}

	clientToken := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(c.GetHeader("Authorization"), "token "), "Bearer "))
	token := tokenpool.NextGitHubToken()
	if token == "" {
		token = clientToken
	}
	if token == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "GitHub code search requires the bot token or a user token"})
		return
	}

	apiURL := fmt.Sprintf("https://api.github.com/search/code?q=%s&per_page=100", url.QueryEscape(fmt.Sprintf("%s repo:%s/%s", query, owner, repo)))
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create GitHub code search request"})
		return
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gitGost")
	resp, err := (newSafeHTTPClient(10 * time.Second)).Do(req)
	if err != nil {
		utils.Log("GitHub code search error: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "GitHub code search is unavailable"})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		utils.Log("GitHub code search returned status: %d", resp.StatusCode)
		c.JSON(http.StatusBadGateway, gin.H{"error": "GitHub code search failed"})
		return
	}

	var data struct {
		Items []struct {
			Name string `json:"name"`
			Path string `json:"path"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not read GitHub code search results"})
		return
	}
	results := make([]gin.H, 0, len(data.Items))
	for _, item := range data.Items {
		results = append(results, gin.H{"name": item.Name, "path": item.Path})
	}
	c.JSON(http.StatusOK, gin.H{"results": results})
}

func GitHubPackagesHandler(c *gin.Context) {
	owner := strings.TrimSpace(c.Param("owner"))
	if owner == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "owner parameter is required"})
		return
	}
	clientToken := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(c.GetHeader("Authorization"), "token "), "Bearer "))
	token := tokenpool.NextGitHubToken()
	if token == "" {
		token = clientToken
	}
	if token == "" {
		c.JSON(http.StatusOK, []gin.H{})
		return
	}

	client := newSafeHTTPClient(10 * time.Second)
	for _, kind := range []string{"users", "orgs"} {
		apiURL := fmt.Sprintf("https://api.github.com/%s/%s/packages?per_page=100", kind, url.PathEscape(owner))
		req, err := http.NewRequest("GET", apiURL, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "token "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "gitGost")
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			utils.Log("GitHub packages returned status: %d", resp.StatusCode)
			c.JSON(resp.StatusCode, gin.H{"error": "GitHub packages request failed"})
			return
		}
		var packages []gin.H
		err = json.NewDecoder(resp.Body).Decode(&packages)
		resp.Body.Close()
		if err != nil {
			c.JSON(http.StatusBadGateway, gin.H{"error": "could not read GitHub packages"})
			return
		}
		c.JSON(http.StatusOK, packages)
		return
	}
	c.JSON(http.StatusNotFound, gin.H{"error": "GitHub packages owner was not found"})
}

func searchGitHubUsers(query, clientToken string) []gin.H {
	results := []gin.H{}

	apiURL := fmt.Sprintf("https://api.github.com/search/users?q=%s&per_page=100", url.QueryEscape(query))

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return results
	}
	token := tokenpool.NextGitHubToken()
	if token == "" {
		token = clientToken
	}
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitHub users search error: %v", err)
		return results
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitHub users search returned status: %d", resp.StatusCode)
		return results
	}

	var data struct {
		Items []struct {
			Login   string `json:"login"`
			Avatar  string `json:"avatar_url"`
			HTMLURL string `json:"html_url"`
		} `json:"items"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		utils.Log("GitHub users search decode error: %v", err)
		return results
	}

	for _, item := range data.Items {
		results = append(results, gin.H{
			"provider":   "github",
			"username":   item.Login,
			"name":       "",
			"avatar_url": item.Avatar,
			"url":        item.HTMLURL,
		})
	}

	return results
}

func searchGitLabUsers(query, clientToken string) []gin.H {
	results := []gin.H{}

	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/users?search=%s&per_page=100", url.QueryEscape(query))

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return results
	}
	token := os.Getenv("GITLAB_TOKEN")
	if token == "" {
		token = clientToken
	}
	if token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitLab users search error: %v", err)
		return results
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitLab users search returned status: %d", resp.StatusCode)
		return results
	}

	var data []struct {
		Username string `json:"username"`
		Name     string `json:"name"`
		Avatar   string `json:"avatar_url"`
		WebURL   string `json:"web_url"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		utils.Log("GitLab users search decode error: %v", err)
		return results
	}

	for _, item := range data {
		results = append(results, gin.H{
			"provider":   "gitlab",
			"username":   item.Username,
			"name":       item.Name,
			"avatar_url": item.Avatar,
			"url":        item.WebURL,
		})
	}

	return results
}

func searchForgejoUsers(query, clientToken, apiBase, tokenEnv, providerName string) []gin.H {
	results := []gin.H{}

	params := url.Values{}
	params.Set("q", query)
	params.Set("limit", "100")
	apiURL := strings.TrimRight(apiBase, "/") + "/users/search?" + params.Encode()

	client := newSafeHTTPClient(45 * time.Second)

	token := os.Getenv(tokenEnv)
	if token == "" {
		token = clientToken
	}

	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequest("GET", apiURL, nil)
		if err != nil {
			return results
		}
		req.Header.Set("User-Agent", "gitGost/1.0")
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			var data struct {
				Data []struct {
					Login    string `json:"login"`
					FullName string `json:"full_name"`
					Avatar   string `json:"avatar_url"`
					HTMLURL  string `json:"html_url"`
				} `json:"data"`
			}

			if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
				resp.Body.Close()
				utils.Log("%s users search decode error: %v", providerName, err)
				return results
			}
			resp.Body.Close()

			for _, item := range data.Data {
				results = append(results, gin.H{
					"provider":   providerName,
					"username":   item.Login,
					"name":       item.FullName,
					"avatar_url": item.Avatar,
					"url":        item.HTMLURL,
				})
			}
			return results
		}
		if resp != nil {
			resp.Body.Close()
		}
		if err != nil {
			utils.Log("%s users search error: %v", providerName, err)
		} else {
			utils.Log("%s users search returned status: %d", providerName, resp.StatusCode)
		}
		token = ""
	}

	return results
}

func searchCodebergUsers(query, clientToken string) []gin.H {
	return searchForgejoUsers(query, clientToken, "https://codeberg.org/api/v1", "CODEBERG_TOKEN", "codeberg")
}

func searchGiteaUsers(query, clientToken string) []gin.H {
	return searchForgejoUsers(query, clientToken, giteaconf.APIBase(), giteaconf.TokenEnvVar, "gitea")
}

var (
	reposCacheMu   sync.Mutex
	reposCacheData = map[string]reposCacheEntry{}
)

type reposCacheEntry struct {
	repos     []gin.H
	expiresAt time.Time
}

func reposCacheKey(provider, username, userType string) string {
	return provider + "|" + username + "|" + userType
}

func reposCacheGet(provider, username, userType string) ([]gin.H, bool) {
	reposCacheMu.Lock()
	defer reposCacheMu.Unlock()
	entry, ok := reposCacheData[reposCacheKey(provider, username, userType)]
	if !ok || time.Now().After(entry.expiresAt) {
		return nil, false
	}
	return entry.repos, true
}

func reposCacheSet(provider, username, userType string, repos []gin.H, ttl time.Duration) {
	reposCacheMu.Lock()
	defer reposCacheMu.Unlock()
	reposCacheData[reposCacheKey(provider, username, userType)] = reposCacheEntry{
		repos:     repos,
		expiresAt: time.Now().Add(ttl),
	}
}

type reposResult struct {
	repos       []gin.H
	rateLimited bool
}

type profileResult struct {
	profile    gin.H
	notFound   bool
	rateLimit  bool
	retryAfter int
}

func rateLimitRetryAfter(resp *http.Response) int {
	if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		if secs := int(reset - time.Now().Unix()); secs > 0 && secs < 3600 {
			return secs
		}
		return 60
	}
	return 60
}

var (
	profileCacheMu   sync.Mutex
	profileCacheData = map[string]profileCacheEntry{}
)

type profileCacheEntry struct {
	profile   gin.H
	expiresAt time.Time
}

func profileCacheKey(provider, username string) string {
	return provider + "|" + username
}

func profileCacheGet(provider, username string) (gin.H, bool) {
	profileCacheMu.Lock()
	defer profileCacheMu.Unlock()
	key := profileCacheKey(provider, username)
	entry, ok := profileCacheData[key]
	if !ok || time.Now().After(entry.expiresAt) {
		return nil, false
	}
	return entry.profile, true
}

func profileCacheSet(provider, username string, profile gin.H, ttl time.Duration) {
	profileCacheMu.Lock()
	defer profileCacheMu.Unlock()
	profileCacheData[profileCacheKey(provider, username)] = profileCacheEntry{
		profile:   profile,
		expiresAt: time.Now().Add(ttl),
	}
}

func UserProfileHandler(c *gin.Context) {
	provider := c.Query("provider")
	username := strings.TrimSpace(c.Query("user"))

	if username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user parameter required"})
		return
	}

	clientToken := ""
	if auth := c.GetHeader("Authorization"); auth != "" {
		clientToken = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(auth, "token "), "Bearer "))
	}

	var result profileResult
	switch provider {
	case "gl":
		result = gitLabUserProfile(username, clientToken)
		if result.profile == nil && !result.notFound {
			result = gitLabGroupProfile(username, clientToken)
		}
	case "cb":
		result = codebergUserProfile(username, clientToken)
		if result.profile == nil && !result.notFound {
			result = codebergOrgProfile(username, clientToken)
		}
	case "gt":
		result = giteaUserProfile(username, clientToken)
		if result.profile == nil && !result.notFound {
			result = giteaOrgProfile(username, clientToken)
		}
	default:
		result = gitHubUserProfile(username, clientToken)
	}

	if result.profile == nil {
		if result.notFound {
			c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		} else if result.rateLimit {
			if cached, ok := profileCacheGet(provider, username); ok {
				c.JSON(http.StatusOK, cached)
				return
			}
			if result.retryAfter > 0 {
				c.Header("Retry-After", strconv.Itoa(result.retryAfter))
			}
			c.JSON(http.StatusTooManyRequests, gin.H{
				"error":   "rate limited upstream",
				"retries": result.retryAfter,
			})
		} else {
			c.JSON(http.StatusBadGateway, gin.H{"error": "upstream service error"})
		}
		return
	}
	profileCacheSet(provider, username, result.profile, time.Hour)
	c.JSON(http.StatusOK, result.profile)
}

func gitHubUserProfile(username, clientToken string) profileResult {
	apiURL := fmt.Sprintf("https://api.github.com/users/%s", url.PathEscape(username))

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return profileResult{profile: nil, notFound: false}
	}
	token := tokenpool.NextGitHubToken()
	if token == "" {
		token = clientToken
	}
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitHub user profile error: %v", err)
		return profileResult{profile: nil, notFound: false}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitHub user profile returned status: %d", resp.StatusCode)
		notFound := resp.StatusCode == http.StatusNotFound
		rateLimit := resp.StatusCode == http.StatusTooManyRequests ||
			(resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0")
		retryAfter := 0
		if rateLimit {
			retryAfter = rateLimitRetryAfter(resp)
		}
		return profileResult{profile: nil, notFound: notFound, rateLimit: rateLimit, retryAfter: retryAfter}
	}

	var d struct {
		Login       string `json:"login"`
		Name        string `json:"name"`
		Avatar      string `json:"avatar_url"`
		Bio         string `json:"bio"`
		Location    string `json:"location"`
		Followers   int    `json:"followers"`
		Following   int    `json:"following"`
		PublicRepos int    `json:"public_repos"`
		HTMLURL     string `json:"html_url"`
		CreatedAt   string `json:"created_at"`
		Blog        string `json:"blog"`
		Type        string `json:"type"`
		Twitter     string `json:"twitter_username"`
		Email       string `json:"email"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		utils.Log("GitHub user profile decode error: %v", err)
		return profileResult{profile: nil, notFound: false}
	}

	userType := "user"
	if d.Type == "Organization" {
		userType = "org"
	}

	socials := map[string]string{}
	if d.Type != "Organization" {
		socials = githubSocialAccounts(d.Login, token)
	}
	linkedin := socials["linkedin"]
	youtube := socials["youtube"]
	instagram := socials["instagram"]

	return profileResult{
		profile: gin.H{
			"provider":     "github",
			"username":     d.Login,
			"name":         d.Name,
			"avatar_url":   d.Avatar,
			"bio":          d.Bio,
			"location":     d.Location,
			"followers":    d.Followers,
			"following":    d.Following,
			"public_repos": d.PublicRepos,
			"url":          d.HTMLURL,
			"type":         userType,
			"joined_at":    d.CreatedAt,
			"website":      d.Blog,
			"twitter":      d.Twitter,
			"email":        d.Email,
			"linkedin":     linkedin,
			"youtube":      youtube,
			"instagram":    instagram,
		},
		notFound: false,
	}
}

func githubSocialAccounts(username, token string) map[string]string {
	accounts := map[string]string{}
	apiURL := fmt.Sprintf("https://api.github.com/users/%s/social_accounts?per_page=100", url.PathEscape(username))
	client := newSafeHTTPClient(5 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return accounts
	}
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return accounts
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return accounts
	}
	var items []struct {
		Provider string `json:"provider"`
		URL      string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return accounts
	}
	for _, a := range items {
		if a.URL != "" {
			accounts[a.Provider] = a.URL
		}
	}
	return accounts
}

func UserStarredHandler(c *gin.Context) {
	username := strings.TrimSpace(c.Query("user"))
	provider := strings.TrimSpace(c.Query("provider"))
	if username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user parameter required"})
		return
	}
	clientToken := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(c.GetHeader("Authorization"), "token "), "Bearer "))

	if provider == "cb" || provider == "gt" {
		api := codebergAPI()
		if provider == "gt" {
			api = giteaAPI()
		}
		token := os.Getenv(api.tokenEnv)
		if token == "" {
			token = clientToken
		}
		starred := []json.RawMessage{}
		for page := 1; page <= 10; page++ {
			body, status, _ := forgejoAPIGet(api, fmt.Sprintf("/users/%s/starred?limit=50&page=%d", url.PathEscape(username), page), token)
			if status != http.StatusOK || len(body) == 0 {
				break
			}
			var items []json.RawMessage
			if json.Unmarshal(body, &items) != nil {
				break
			}
			if len(items) == 0 {
				break
			}
			starred = append(starred, items...)
			if len(items) < 50 {
				break
			}
		}
		c.JSON(http.StatusOK, starred)
		return
	}

	token := tokenpool.NextGitHubToken()
	if token == "" {
		token = clientToken
	}
	client := newSafeHTTPClient(15 * time.Second)
	starred := []json.RawMessage{}
	for page := 1; page <= 10; page++ {
		apiURL := fmt.Sprintf("https://api.github.com/users/%s/starred?per_page=100&page=%d", url.PathEscape(username), page)
		req, err := http.NewRequest("GET", apiURL, nil)
		if err != nil {
			break
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "gitGost")
		resp, err := client.Do(req)
		if err != nil {
			break
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			break
		}
		var items []json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
			resp.Body.Close()
			break
		}
		resp.Body.Close()
		if len(items) == 0 {
			break
		}
		starred = append(starred, items...)
		if !strings.Contains(resp.Header.Get("Link"), `rel="next"`) {
			break
		}
	}
	c.JSON(http.StatusOK, starred)
}

func UserOrgsHandler(c *gin.Context) {
	username := strings.TrimSpace(c.Query("user"))
	provider := strings.TrimSpace(c.Query("provider"))
	if username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user parameter required"})
		return
	}
	clientToken := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(c.GetHeader("Authorization"), "token "), "Bearer "))
	orgs := []gin.H{}

	if provider == "cb" || provider == "gt" {
		api := codebergAPI()
		if provider == "gt" {
			api = giteaAPI()
		}
		token := os.Getenv(api.tokenEnv)
		if token == "" {
			token = clientToken
		}
		body, status, _ := forgejoAPIGet(api, "/users/"+url.PathEscape(username)+"/orgs?limit=50", token)
		if status == http.StatusOK {
			var items []struct {
				Username string `json:"username"`
				Avatar   string `json:"avatar_url"`
			}
			if json.Unmarshal(body, &items) == nil {
				for _, o := range items {
					if o.Username != "" {
						orgs = append(orgs, gin.H{"login": o.Username, "avatar_url": o.Avatar})
					}
				}
			}
		}
		c.JSON(http.StatusOK, orgs)
		return
	}

	token := tokenpool.NextGitHubToken()
	if token == "" {
		token = clientToken
	}
	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", fmt.Sprintf("https://api.github.com/users/%s/orgs?per_page=100", url.PathEscape(username)), nil)
	if err == nil {
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "gitGost")
		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			var items []struct {
				Login  string `json:"login"`
				Avatar string `json:"avatar_url"`
			}
			if json.NewDecoder(resp.Body).Decode(&items) == nil {
				for _, o := range items {
					if o.Login != "" {
						orgs = append(orgs, gin.H{"login": o.Login, "avatar_url": o.Avatar})
					}
				}
			}
			resp.Body.Close()
		} else if resp != nil {
			resp.Body.Close()
		}
	}
	c.JSON(http.StatusOK, orgs)
}

func UserEventsHandler(c *gin.Context) {
	username := strings.TrimSpace(c.Query("user"))
	if username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user parameter required"})
		return
	}
	clientToken := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(c.GetHeader("Authorization"), "token "), "Bearer "))
	token := tokenpool.NextGitHubToken()
	if token == "" {
		token = clientToken
	}
	client := newSafeHTTPClient(15 * time.Second)
	events := []json.RawMessage{}
	for page := 1; page <= 3; page++ {
		apiURL := fmt.Sprintf("https://api.github.com/users/%s/events?per_page=100&page=%d", url.PathEscape(username), page)
		req, err := http.NewRequest("GET", apiURL, nil)
		if err != nil {
			break
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "gitGost")
		resp, err := client.Do(req)
		if err != nil {
			break
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			if page == 1 {
				c.JSON(resp.StatusCode, gin.H{"error": "GitHub events request failed"})
				return
			}
			break
		}
		var items []json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
			resp.Body.Close()
			break
		}
		resp.Body.Close()
		if len(items) == 0 {
			break
		}
		events = append(events, items...)
		if !strings.Contains(resp.Header.Get("Link"), `rel="next"`) {
			break
		}
	}
	c.JSON(http.StatusOK, events)
}

func UserContributionsHandler(c *gin.Context) {
	username := strings.TrimSpace(c.Query("user"))
	if username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user parameter required"})
		return
	}
	clientToken := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(c.GetHeader("Authorization"), "token "), "Bearer "))
	token := tokenpool.NextGitHubToken()
	if token == "" {
		token = clientToken
	}
	if token != "" {
		if result, ok := ghContributionsGraphQL(username, token); ok {
			c.JSON(http.StatusOK, result)
			return
		}
	}
	result, err := ghContributionsScrape(username)
	if err != nil {
		if strings.Contains(err.Error(), "status 404") {
			c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
			return
		}
		// GitHub's profile page no longer exposes the contribution calendar
		// in server-rendered HTML, so scraping can fail. Return an empty
		// result instead of a 502 to avoid noisy client-side errors.
		c.JSON(http.StatusOK, gin.H{"total": 0, "days": []map[string]any{}})
		return
	}
	c.JSON(http.StatusOK, result)
}

var ghTotalContributionsRe = regexp.MustCompile(`([\d,]+)\s+contributions in the last year`)
var ghContributionCellRe = regexp.MustCompile(`data-date="([0-9]{4}-[0-9]{2}-[0-9]{2})"[^>]*data-level="([0-4])"`)

func ghContributionsGraphQL(username, token string) (map[string]any, bool) {
	body, err := json.Marshal(map[string]any{
		"query":     `query($login:String!){user(login:$login){contributionsCollection{restrictedContributionsCount contributionCalendar{totalContributions weeks{contributionDays{date contributionCount}}}}}}`,
		"variables": map[string]any{"login": username},
	})
	if err != nil {
		return nil, false
	}
	req, err := http.NewRequest("POST", "https://api.github.com/graphql", bytes.NewReader(body))
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "token "+token)
	req.Header.Set("User-Agent", "gitGost")
	client := newSafeHTTPClient(15 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var gql struct {
		Data struct {
			User struct {
				ContributionsCollection struct {
					RestrictedContributionsCount int `json:"restrictedContributionsCount"`
					ContributionCalendar         struct {
						TotalContributions int `json:"totalContributions"`
						Weeks              []struct {
							ContributionDays []struct {
								Date              string `json:"date"`
								ContributionCount int    `json:"contributionCount"`
							} `json:"contributionDays"`
						} `json:"weeks"`
					} `json:"contributionCalendar"`
				} `json:"contributionsCollection"`
			} `json:"user"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&gql); err != nil {
		return nil, false
	}
	cc := gql.Data.User.ContributionsCollection
	if len(gql.Errors) > 0 || cc.ContributionCalendar.Weeks == nil {
		return nil, false
	}
	days := make([]map[string]any, 0, 370)
	for _, w := range cc.ContributionCalendar.Weeks {
		for _, d := range w.ContributionDays {
			days = append(days, map[string]any{"date": d.Date, "count": d.ContributionCount})
		}
	}
	return map[string]any{
		"total":   cc.ContributionCalendar.TotalContributions,
		"private": cc.RestrictedContributionsCount,
		"days":    days,
	}, true
}

func ghContributionsScrape(username string) (map[string]any, error) {
	apiURL := fmt.Sprintf("https://github.com/%s", url.PathEscape(username))
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "gitGost")
	req.Header.Set("Accept", "text/html")
	client := newSafeHTTPClient(15 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub profile returned status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	html := string(raw)
	total := 0
	if m := ghTotalContributionsRe.FindStringSubmatch(html); m != nil {
		total, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
	}
	cells := ghContributionCellRe.FindAllStringSubmatch(html, -1)
	if len(cells) == 0 {
		return nil, fmt.Errorf("contribution calendar not found in profile page")
	}
	days := make([]map[string]any, 0, len(cells))
	for _, m := range cells {
		level, _ := strconv.Atoi(m[2])
		days = append(days, map[string]any{"date": m[1], "level": level})
	}
	return map[string]any{"total": total, "days": days}, nil
}

func gitLabUserProfile(username, clientToken string) profileResult {
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/users?username=%s", url.QueryEscape(username))

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return profileResult{profile: nil, notFound: false}
	}
	token := os.Getenv("GITLAB_TOKEN")
	if token == "" {
		token = clientToken
	}
	if token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitLab user profile error: %v", err)
		return profileResult{profile: nil, notFound: false}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitLab user profile returned status: %d", resp.StatusCode)
		notFound := resp.StatusCode == http.StatusNotFound
		return profileResult{profile: nil, notFound: notFound}
	}

	var data []struct {
		ID       int    `json:"id"`
		Username string `json:"username"`
		Name     string `json:"name"`
		Avatar   string `json:"avatar_url"`
		Bio      string `json:"bio"`
		Location string `json:"location"`
		WebURL   string `json:"web_url"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		utils.Log("GitLab user profile decode error: %v", err)
		return profileResult{profile: nil, notFound: false}
	}
	if len(data) == 0 {
		return profileResult{profile: nil, notFound: true}
	}

	u := data[0]
	return profileResult{
		profile: gin.H{
			"provider":   "gitlab",
			"username":   u.Username,
			"name":       u.Name,
			"avatar_url": u.Avatar,
			"bio":        u.Bio,
			"location":   u.Location,
			"followers":  gitLabUserCount(u.ID, "followers", clientToken),
			"following":  gitLabUserCount(u.ID, "following", clientToken),
			"url":        u.WebURL,
			"type":       "user",
		},
		notFound: false,
	}
}

func gitLabGroupProfile(username, clientToken string) profileResult {
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/groups/%s", url.PathEscape(username))

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return profileResult{profile: nil, notFound: false}
	}
	token := os.Getenv("GITLAB_TOKEN")
	if token == "" {
		token = clientToken
	}
	if token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitLab group profile error: %v", err)
		return profileResult{profile: nil, notFound: false}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitLab group profile returned status: %d", resp.StatusCode)
		notFound := resp.StatusCode == http.StatusNotFound
		return profileResult{profile: nil, notFound: notFound}
	}

	var g struct {
		Path        string `json:"path"`
		Name        string `json:"name"`
		Avatar      string `json:"avatar_url"`
		Description string `json:"description"`
		WebURL      string `json:"web_url"`
		CreatedAt   string `json:"created_at"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&g); err != nil {
		utils.Log("GitLab group profile decode error: %v", err)
		return profileResult{profile: nil, notFound: false}
	}

	return profileResult{
		profile: gin.H{
			"provider":   "gitlab",
			"username":   g.Path,
			"name":       g.Name,
			"avatar_url": g.Avatar,
			"bio":        g.Description,
			"url":        g.WebURL,
			"type":       "org",
			"joined_at":  g.CreatedAt,
		},
		notFound: false,
	}
}

func gitLabUserCount(userID int, kind, clientToken string) int {
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/users/%d/%s?per_page=1", userID, kind)

	client := newSafeHTTPClient(5 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return 0
	}
	token := os.Getenv("GITLAB_TOKEN")
	if token == "" {
		token = clientToken
	}
	if token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0
	}
	if total := resp.Header.Get("X-Total"); total != "" {
		if n, err := strconv.Atoi(total); err == nil {
			return n
		}
	}
	return 0
}

type forgejoAPI struct {
	name        string
	baseURL     string
	apiBase     string
	tokenEnv    string
	membersPath string
}

func codebergAPI() forgejoAPI {
	return forgejoAPI{
		name:        "codeberg",
		baseURL:     "https://codeberg.org",
		apiBase:     "https://codeberg.org/api/v1",
		tokenEnv:    "CODEBERG_TOKEN",
		membersPath: "/public_members",
	}
}

func giteaAPI() forgejoAPI {
	return forgejoAPI{
		name:        "gitea",
		baseURL:     giteaconf.BaseURL(),
		apiBase:     giteaconf.APIBase(),
		tokenEnv:    giteaconf.TokenEnvVar,
		membersPath: "/members",
	}
}

func forgejoAPIGet(api forgejoAPI, apiPath, token string) ([]byte, int, int) {
	client := newSafeHTTPClient(10 * time.Second)
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequest("GET", strings.TrimRight(api.apiBase, "/")+apiPath, nil)
		if err != nil {
			return nil, 0, 0
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		req.Header.Set("User-Agent", "gitGost/1.0")
		resp, err := client.Do(req)
		if err != nil {
			token = ""
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		total := 0
		if h := resp.Header.Get("X-Total-Count"); h != "" {
			fmt.Sscanf(h, "%d", &total)
		}
		resp.Body.Close()
		if readErr != nil {
			return nil, resp.StatusCode, 0
		}
		if resp.StatusCode == http.StatusOK || attempt == 1 {
			return body, resp.StatusCode, total
		}
		token = ""
	}
	return nil, 0, 0
}

func forgejoUserProfile(api forgejoAPI, username, clientToken string) profileResult {
	apiURL := fmt.Sprintf("%s/users/%s", strings.TrimRight(api.apiBase, "/"), url.PathEscape(username))

	client := newSafeHTTPClient(10 * time.Second)

	token := os.Getenv(api.tokenEnv)
	if token == "" {
		token = clientToken
	}
	authToken := token

	var lastStatusCode int
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequest("GET", apiURL, nil)
		if err != nil {
			return profileResult{profile: nil, notFound: false}
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		req.Header.Set("User-Agent", "gitGost/1.0")
		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			defer resp.Body.Close()

			var d struct {
				Login       string `json:"login"`
				FullName    string `json:"full_name"`
				Avatar      string `json:"avatar_url"`
				Description string `json:"description"`
				Location    string `json:"location"`
				Followers   int    `json:"followers_count"`
				Following   int    `json:"following_count"`
				HTMLURL     string `json:"html_url"`
				CreatedAt   string `json:"created"`
				Website     string `json:"website"`
				Type        string `json:"type"`
			}

			if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
				utils.Log("%s user profile decode error: %v", api.name, err)
				return profileResult{profile: nil, notFound: false}
			}

			if d.Login == "" {
				return profileResult{profile: nil, notFound: false}
			}

			if d.Type == "organization" {
				return forgejoOrgProfile(api, d.Login, clientToken)
			}
			if _, status, _ := forgejoAPIGet(api, "/orgs/"+url.PathEscape(d.Login), authToken); status == http.StatusOK {
				return forgejoOrgProfile(api, d.Login, clientToken)
			}

			reposTotal, packagesTotal := 0, 0
			if d.Login != "" {
				esc := url.PathEscape(d.Login)
				_, _, reposTotal = forgejoAPIGet(api, "/users/"+esc+"/repos?limit=1", authToken)
				_, _, packagesTotal = forgejoAPIGet(api, "/packages/"+esc+"?limit=1", authToken)
			}

			return profileResult{
				profile: gin.H{
					"provider":     api.name,
					"username":     d.Login,
					"name":         d.FullName,
					"avatar_url":   d.Avatar,
					"bio":          d.Description,
					"location":     d.Location,
					"followers":    d.Followers,
					"following":    d.Following,
					"public_repos": reposTotal,
					"packages":     packagesTotal,
					"url":          d.HTMLURL,
					"type":         "user",
					"joined_at":    d.CreatedAt,
					"website":      d.Website,
				},
				notFound: false,
			}
		}
		if resp != nil {
			if resp.StatusCode != 0 {
				lastStatusCode = resp.StatusCode
			}
			resp.Body.Close()
		}
		if err != nil {
			utils.Log("%s user profile error: %v", api.name, err)
		} else {
			utils.Log("%s user profile returned status: %d", api.name, resp.StatusCode)
		}
		token = ""
	}

	notFound := lastStatusCode == http.StatusNotFound
	return profileResult{profile: nil, notFound: notFound}
}

func forgejoOrgProfile(api forgejoAPI, username, clientToken string) profileResult {
	apiURL := fmt.Sprintf("%s/orgs/%s", strings.TrimRight(api.apiBase, "/"), url.PathEscape(username))

	client := newSafeHTTPClient(10 * time.Second)

	token := os.Getenv(api.tokenEnv)
	if token == "" {
		token = clientToken
	}
	authToken := token

	var lastStatusCode int
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequest("GET", apiURL, nil)
		if err != nil {
			return profileResult{profile: nil, notFound: false}
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		req.Header.Set("User-Agent", "gitGost/1.0")
		resp, err := client.Do(req)
		if err == nil && resp.StatusCode == http.StatusOK {
			defer resp.Body.Close()

			var o struct {
				Username    string `json:"username"`
				FullName    string `json:"full_name"`
				Avatar      string `json:"avatar_url"`
				Description string `json:"description"`
				Location    string `json:"location"`
				HTMLURL     string `json:"html_url"`
				CreatedAt   string `json:"created"`
				Website     string `json:"website"`
			}

			if err := json.NewDecoder(resp.Body).Decode(&o); err != nil {
				utils.Log("%s org profile decode error: %v", api.name, err)
				return profileResult{profile: nil, notFound: false}
			}

			reposTotal, packagesTotal := 0, 0
			var members []gin.H
			if o.Username != "" {
				esc := url.PathEscape(o.Username)
				_, _, reposTotal = forgejoAPIGet(api, "/orgs/"+esc+"/repos?limit=1", authToken)
				_, _, packagesTotal = forgejoAPIGet(api, "/packages/"+esc+"?limit=1", authToken)
				body, status, _ := forgejoAPIGet(api, "/orgs/"+esc+api.membersPath+"?limit=50", authToken)
				if status == http.StatusOK {
					var users []struct {
						Login  string `json:"login"`
						Avatar string `json:"avatar_url"`
					}
					if json.Unmarshal(body, &users) == nil {
						for _, u := range users {
							if u.Login != "" {
								members = append(members, gin.H{"login": u.Login, "avatar_url": u.Avatar})
							}
						}
					}
				}
			}

			return profileResult{
				profile: gin.H{
					"provider":     api.name,
					"username":     o.Username,
					"name":         o.FullName,
					"avatar_url":   o.Avatar,
					"bio":          o.Description,
					"location":     o.Location,
					"url":          o.HTMLURL,
					"type":         "org",
					"joined_at":    o.CreatedAt,
					"website":      o.Website,
					"public_repos": reposTotal,
					"packages":     packagesTotal,
					"members":      members,
				},
				notFound: false,
			}
		}
		if resp != nil {
			if resp.StatusCode != 0 {
				lastStatusCode = resp.StatusCode
			}
			resp.Body.Close()
		}
		if err != nil {
			utils.Log("%s org profile error: %v", api.name, err)
		} else {
			utils.Log("%s org profile returned status: %d", api.name, resp.StatusCode)
		}
		token = ""
	}

	notFound := lastStatusCode == http.StatusNotFound
	return profileResult{profile: nil, notFound: notFound}
}

func codebergUserProfile(username, clientToken string) profileResult {
	return forgejoUserProfile(codebergAPI(), username, clientToken)
}

func codebergOrgProfile(username, clientToken string) profileResult {
	return forgejoOrgProfile(codebergAPI(), username, clientToken)
}

func giteaUserProfile(username, clientToken string) profileResult {
	return forgejoUserProfile(giteaAPI(), username, clientToken)
}

func giteaOrgProfile(username, clientToken string) profileResult {
	return forgejoOrgProfile(giteaAPI(), username, clientToken)
}

func UserReadmeHandler(c *gin.Context) {
	provider := c.Query("provider")
	username := strings.TrimSpace(c.Query("user"))

	if username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user parameter required"})
		return
	}

	clientToken := ""
	if auth := c.GetHeader("Authorization"); auth != "" {
		clientToken = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(auth, "token "), "Bearer "))
	}

	var refs []string
	var basePrefixes []string
	switch provider {
	case "gl":
		refs = []string{"HEAD", "master", "main"}
		basePrefixes = []string{fmt.Sprintf("https://gitlab.com/%s/%s/-/raw/", url.PathEscape(username), url.PathEscape(username))}
	case "cb":
		refs = []string{"main", "master"}
		basePrefixes = []string{
			fmt.Sprintf("https://codeberg.org/%s/.profile/raw/branch/", url.PathEscape(username)),
			fmt.Sprintf("https://codeberg.org/%s/%s/raw/branch/", url.PathEscape(username), url.PathEscape(username)),
		}
	case "gt":
		base := strings.TrimRight(giteaconf.BaseURL(), "/")
		refs = []string{"main", "master"}
		basePrefixes = []string{
			fmt.Sprintf("%s/%s/.profile/raw/branch/", base, url.PathEscape(username)),
			fmt.Sprintf("%s/%s/%s/raw/branch/", base, url.PathEscape(username), url.PathEscape(username)),
		}
	default:
		refs = []string{"HEAD", "master", "main"}
		basePrefixes = []string{fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/", url.PathEscape(username), url.PathEscape(username))}
	}

	client := &http.Client{
		Timeout: 10 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	for _, basePrefix := range basePrefixes {
		for _, ref := range refs {
			req, err := http.NewRequest(http.MethodGet, basePrefix+url.PathEscape(ref)+"/README.md", nil)
			if err != nil {
				continue
			}
			req.Header.Set("User-Agent", "gitGost/1.0")
			if provider == "gl" {
				if token := os.Getenv("GITLAB_TOKEN"); token != "" {
					req.Header.Set("PRIVATE-TOKEN", token)
				} else if clientToken != "" {
					req.Header.Set("PRIVATE-TOKEN", clientToken)
				}
			}
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
			resp.Body.Close()
			if readErr != nil {
				continue
			}
			contentType := strings.ToLower(resp.Header.Get("Content-Type"))
			if resp.StatusCode >= 200 && resp.StatusCode < 300 &&
				!strings.Contains(contentType, "html") &&
				len(bytes.TrimSpace(body)) > 0 {
				c.JSON(http.StatusOK, gin.H{
					"content":  string(body),
					"base_url": basePrefix + url.PathEscape(ref) + "/",
				})
				return
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{"content": "", "base_url": ""})
}

func UserReposHandler(c *gin.Context) {
	provider := c.Query("provider")
	username := strings.TrimSpace(c.Query("user"))
	userType := strings.TrimSpace(c.Query("type"))

	if username == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "user parameter required"})
		return
	}

	clientToken := ""
	if auth := c.GetHeader("Authorization"); auth != "" {
		clientToken = strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(auth, "token "), "Bearer "))
	}

	var rr reposResult
	switch provider {
	case "gl":
		rr.repos = gitLabUserRepos(username, userType, clientToken)
	case "cb":
		rr.repos = codebergUserRepos(username, userType, clientToken)
	case "gt":
		rr.repos = giteaUserRepos(username, userType, clientToken)
	default:
		rr = gitHubUserRepos(username, clientToken)
	}

	if rr.repos == nil {
		if rr.rateLimited {
			if cached, ok := reposCacheGet(provider, username, userType); ok {
				c.Header("X-Cache-Stale", "1")
				c.JSON(http.StatusOK, gin.H{"repos": cached})
				return
			}
			c.Header("Retry-After", "60")
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "rate limited upstream"})
			return
		}
		c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
		return
	}
	reposCacheSet(provider, username, userType, rr.repos, time.Hour)
	c.JSON(http.StatusOK, gin.H{"repos": rr.repos})
}

func gitHubUserRepos(username, clientToken string) reposResult {
	apiURL := fmt.Sprintf("https://api.github.com/users/%s/repos?per_page=30&sort=updated&type=all", url.PathEscape(username))

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return reposResult{}
	}
	token := tokenpool.NextGitHubToken()
	if token == "" {
		token = clientToken
	}
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitHub user repos error: %v", err)
		return reposResult{}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitHub user repos returned status: %d", resp.StatusCode)
		rateLimited := resp.StatusCode == http.StatusTooManyRequests ||
			(resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-RateLimit-Remaining") == "0")
		return reposResult{repos: nil, rateLimited: rateLimited}
	}

	var d []struct {
		Name        string `json:"name"`
		FullName    string `json:"full_name"`
		Description string `json:"description"`
		Language    string `json:"language"`
		Stars       int    `json:"stargazers_count"`
		Forks       int    `json:"forks_count"`
		Fork        bool   `json:"fork"`
		HTMLURL     string `json:"html_url"`
		UpdatedAt   string `json:"updated_at"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		utils.Log("GitHub user repos decode error: %v", err)
		return reposResult{}
	}

	repos := make([]gin.H, 0, len(d))
	for _, r := range d {
		repos = append(repos, gin.H{
			"provider":    "github",
			"full_name":   r.FullName,
			"name":        r.Name,
			"description": r.Description,
			"language":    r.Language,
			"stars":       r.Stars,
			"forks":       r.Forks,
			"fork":        r.Fork,
			"html_url":    r.HTMLURL,
			"updated_at":  r.UpdatedAt,
		})
	}
	return reposResult{repos: repos}
}

func gitLabUserRepos(username, userType, clientToken string) []gin.H {
	apiURL := ""
	if userType == "org" {
		apiURL = fmt.Sprintf("https://gitlab.com/api/v4/groups/%s/projects?per_page=30&order_by=updated_at&include_subgroups=false", url.PathEscape(username))
	} else {
		userID := gitLabUserID(username, clientToken)
		if userID > 0 {
			apiURL = fmt.Sprintf("https://gitlab.com/api/v4/users/%d/projects?per_page=30&order_by=updated_at", userID)
		} else {
			apiURL = fmt.Sprintf("https://gitlab.com/api/v4/groups/%s/projects?per_page=30&order_by=updated_at&include_subgroups=false", url.PathEscape(username))
		}
	}

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return nil
	}
	token := os.Getenv("GITLAB_TOKEN")
	if token == "" {
		token = clientToken
	}
	if token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitLab user repos error: %v", err)
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitLab user repos returned status: %d", resp.StatusCode)
		return nil
	}

	var d []struct {
		ID                int             `json:"id"`
		Name              string          `json:"name"`
		PathWithNamespace string          `json:"path_with_namespace"`
		Description       string          `json:"description"`
		Stars             int             `json:"star_count"`
		Forks             int             `json:"forks_count"`
		ForkedFromProject json.RawMessage `json:"forked_from_project"`
		WebURL            string          `json:"web_url"`
		LastActivityAt    string          `json:"last_activity_at"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		utils.Log("GitLab user repos decode error: %v", err)
		return nil
	}

	langs := make([]string, len(d))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 10)
	for i, r := range d {
		wg.Add(1)
		go func(idx, id int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			langs[idx] = getGitLabPrimaryLanguage(id, token)
		}(i, r.ID)
	}
	wg.Wait()

	repos := make([]gin.H, 0, len(d))
	for i, r := range d {
		repos = append(repos, gin.H{
			"provider":    "gitlab",
			"full_name":   r.PathWithNamespace,
			"name":        r.Name,
			"description": r.Description,
			"language":    langs[i],
			"stars":       r.Stars,
			"forks":       r.Forks,
			"fork":        len(r.ForkedFromProject) > 0,
			"html_url":    r.WebURL,
			"updated_at":  r.LastActivityAt,
		})
	}
	return repos
}

func gitLabUserID(username, clientToken string) int {
	apiURL := fmt.Sprintf("https://gitlab.com/api/v4/users?username=%s", url.QueryEscape(username))

	client := newSafeHTTPClient(5 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return 0
	}
	token := os.Getenv("GITLAB_TOKEN")
	if token == "" {
		token = clientToken
	}
	if token != "" {
		req.Header.Set("PRIVATE-TOKEN", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0
	}

	var data []struct {
		ID int `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil || len(data) == 0 {
		return 0
	}
	return data[0].ID
}

func forgejoUserRepos(api forgejoAPI, username, userType, clientToken string) []gin.H {
	apiBase := strings.TrimRight(api.apiBase, "/")
	apiURL := ""
	if userType == "org" {
		apiURL = fmt.Sprintf("%s/orgs/%s/repos?limit=30&sort=updated", apiBase, url.PathEscape(username))
	} else {
		apiURL = fmt.Sprintf("%s/users/%s/repos?limit=30&sort=updated", apiBase, url.PathEscape(username))
	}

	client := newSafeHTTPClient(10 * time.Second)

	token := os.Getenv(api.tokenEnv)
	if token == "" {
		token = clientToken
	}

	doReq := func(url, token string) (*http.Response, error) {
		req, err := http.NewRequest("GET", url, nil)
		if err != nil {
			return nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "token "+token)
		}
		return client.Do(req)
	}

	resp, err := doReq(apiURL, token)
	if err == nil && resp.StatusCode == http.StatusForbidden {
		resp.Body.Close()
		token = ""
		resp, err = doReq(apiURL, token)
	}
	if err != nil {
		utils.Log("%s user repos error: %v", api.name, err)
		return nil
	}

	if resp.StatusCode != http.StatusOK && userType != "org" {
		resp.Body.Close()
		apiURL = fmt.Sprintf("%s/orgs/%s/repos?limit=30&sort=updated", apiBase, url.PathEscape(username))
		resp, err = doReq(apiURL, token)
		if err != nil {
			utils.Log("%s org repos error: %v", api.name, err)
			return nil
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("%s user repos returned status: %d", api.name, resp.StatusCode)
		return nil
	}

	var d []struct {
		Name        string `json:"name"`
		FullName    string `json:"full_name"`
		Description string `json:"description"`
		Language    string `json:"language"`
		Stars       int    `json:"stars_count"`
		Forks       int    `json:"forks_count"`
		Fork        bool   `json:"fork"`
		HTMLURL     string `json:"html_url"`
		UpdatedAt   string `json:"updated_at"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		utils.Log("%s user repos decode error: %v", api.name, err)
		return nil
	}

	repos := make([]gin.H, 0, len(d))
	for _, r := range d {
		repos = append(repos, gin.H{
			"provider":    api.name,
			"full_name":   r.FullName,
			"name":        r.Name,
			"description": r.Description,
			"language":    r.Language,
			"stars":       r.Stars,
			"forks":       r.Forks,
			"fork":        r.Fork,
			"html_url":    r.HTMLURL,
			"updated_at":  r.UpdatedAt,
		})
	}
	return repos
}

func codebergUserRepos(username, userType, clientToken string) []gin.H {
	return forgejoUserRepos(codebergAPI(), username, userType, clientToken)
}

func giteaUserRepos(username, userType, clientToken string) []gin.H {
	return forgejoUserRepos(giteaAPI(), username, userType, clientToken)
}

func TrendingHandler(c *gin.Context) {
	provider := c.Param("provider")
	sort := c.Query("sort")

	if provider == "" {
		provider = "gh"
	}
	if sort == "" {
		sort = "trending"
	}

	perPage, err := strconv.Atoi(c.Query("per_page"))
	if err != nil || perPage < 1 || perPage > 100 {
		perPage = 10
	}
	page, err := strconv.Atoi(c.Query("page"))
	if err != nil || page < 1 {
		page = 1
	}

	var results []gin.H

	switch provider {
	case "gh":
		results = getTrendingGitHub(sort, perPage, page)
	case "gl":
		results = getTrendingGitLab(sort, perPage, page)
	case "cb":
		results = getTrendingCodeberg(sort, perPage, page)
	case "gt":
		results = getTrendingGitea(sort, perPage, page)
	case "all":
		results = append(getTrendingGitHub(sort, perPage, page), getTrendingGitLab(sort, perPage, page)...)
		results = append(results, getTrendingCodeberg(sort, perPage, page)...)
		results = append(results, getTrendingGitea(sort, perPage, page)...)
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid provider, use 'gh', 'gl', 'cb', 'gt' or 'all'"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"provider": provider,
		"results":  results,
	})
}

func getTrendingGitHub(sort string, perPage, page int) []gin.H {
	results := []gin.H{}

	now := time.Now()
	var dateCutoff string
	if sort == "new" {
		dateCutoff = now.AddDate(0, 0, -7).Format("2006-01-02")
	} else {
		dateCutoff = now.AddDate(0, 0, -30).Format("2006-01-02")
	}

	var url string
	switch sort {
	case "new":
		url = fmt.Sprintf("https://api.github.com/search/repositories?q=created:>%s&sort=updated&order=desc&per_page=%d&page=%d", dateCutoff, perPage, page)
	case "updated":
		url = fmt.Sprintf("https://api.github.com/search/repositories?q=pushed:>%s&sort=updated&order=desc&per_page=%d&page=%d", dateCutoff, perPage, page)
	default:
		url = fmt.Sprintf("https://api.github.com/search/repositories?q=created:>%s&sort=stars&order=desc&per_page=%d&page=%d", dateCutoff, perPage, page)
	}

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return results
	}
	if token := tokenpool.NextGitHubToken(); token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitHub trending error: %v", err)
		return results
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitHub trending returned status: %d", resp.StatusCode)
		return results
	}

	var data struct {
		Items []struct {
			Name     string `json:"name"`
			FullName string `json:"full_name"`
			Owner    struct {
				Login string `json:"login"`
			} `json:"owner"`
			Description string `json:"description"`
			Stargazers  int    `json:"stargazers_count"`
			Forks       int    `json:"forks_count"`
			Language    string `json:"language"`
			CreatedAt   string `json:"created_at"`
			UpdatedAt   string `json:"updated_at"`
			PushedAt    string `json:"pushed_at"`
		} `json:"items"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		utils.Log("GitHub trending decode error: %v", err)
		return results
	}

	for _, item := range data.Items {
		results = append(results, gin.H{
			"provider":    "github",
			"name":        item.Name,
			"full_name":   item.FullName,
			"owner":       item.Owner.Login,
			"description": item.Description,
			"stars":       item.Stargazers,
			"forks":       item.Forks,
			"language":    item.Language,
			"created_at":  item.CreatedAt,
			"updated_at":  item.UpdatedAt,
			"pushed_at":   item.PushedAt,
			"url":         fmt.Sprintf("/gh/%s/%s", item.Owner.Login, item.Name),
		})
	}

	return results
}

func getTrendingGitLab(sort string, perPage, page int) []gin.H {
	results := []gin.H{}

	var apiURL string
	switch sort {
	case "new":
		apiURL = fmt.Sprintf("https://gitlab.com/api/v4/projects?order_by=created_at&sort=desc&per_page=%d&page=%d", perPage, page)
	case "updated":
		since := time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339)
		apiURL = fmt.Sprintf("https://gitlab.com/api/v4/projects?order_by=last_activity_at&sort=desc&last_activity_after=%s&per_page=%d&page=%d", url.QueryEscape(since), perPage, page)
	default:
		apiURL = fmt.Sprintf("https://gitlab.com/api/v4/projects?order_by=star_count&sort=desc&per_page=%d&page=%d", perPage, page)
	}

	glToken := os.Getenv("GITLAB_TOKEN")
	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return results
	}
	if glToken != "" {
		req.Header.Set("PRIVATE-TOKEN", glToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("GitLab trending error: %v", err)
		return results
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("GitLab trending returned status: %d", resp.StatusCode)
		return results
	}

	var data []struct {
		ID                int    `json:"id"`
		Name              string `json:"name"`
		PathWithNamespace string `json:"path_with_namespace"`
		Description       string `json:"description"`
		StarCount         int    `json:"star_count"`
		ForksCount        int    `json:"forks_count"`
		Language          string `json:"language"`
		Namespace         struct {
			Path string `json:"path"`
		} `json:"namespace"`
		CreatedAt      string `json:"created_at"`
		UpdatedAt      string `json:"updated_at"`
		LastActivityAt string `json:"last_activity_at"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		utils.Log("GitLab trending decode error: %v", err)
		return results
	}

	langs := make([]string, len(data))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 10)
	for i, item := range data {
		wg.Add(1)
		go func(idx, id int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			langs[idx] = getGitLabPrimaryLanguage(id, glToken)
		}(i, item.ID)
	}
	wg.Wait()

	for i, item := range data {
		parts := strings.Split(item.PathWithNamespace, "/")
		if len(parts) < 2 {
			continue
		}
		owner := strings.Join(parts[:len(parts)-1], "/")
		language := item.Language
		if language == "" {
			language = langs[i]
		}

		updatedAt := item.UpdatedAt
		if item.LastActivityAt != "" {
			updatedAt = item.LastActivityAt
		}
		results = append(results, gin.H{
			"provider":    "gitlab",
			"name":        item.Name,
			"full_name":   item.PathWithNamespace,
			"owner":       owner,
			"description": item.Description,
			"stars":       item.StarCount,
			"forks":       item.ForksCount,
			"language":    language,
			"created_at":  item.CreatedAt,
			"updated_at":  updatedAt,
			"url":         fmt.Sprintf("/gl/%s", item.PathWithNamespace),
		})
	}

	return results
}

func getTrendingForgejo(sort string, perPage, page int, apiBase, tokenEnv, providerName, urlPrefix string) []gin.H {
	results := []gin.H{}

	params := url.Values{}
	params.Set("limit", strconv.Itoa(perPage))
	if page > 1 {
		params.Set("page", strconv.Itoa(page))
	}
	switch sort {
	case "new":
		params.Set("sort", "created")
		params.Set("order", "desc")
	case "updated":
		params.Set("sort", "updated")
		params.Set("order", "desc")
	default:
		params.Set("sort", "stars")
		params.Set("order", "desc")
	}

	apiURL := strings.TrimRight(apiBase, "/") + "/repos/search?" + params.Encode()

	client := newSafeHTTPClient(10 * time.Second)
	req, err := http.NewRequest("GET", apiURL, nil)
	if err != nil {
		return results
	}
	if token := os.Getenv(tokenEnv); token != "" {
		req.Header.Set("Authorization", "token "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		utils.Log("%s trending error: %v", providerName, err)
		return results
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		utils.Log("%s trending returned status: %d", providerName, resp.StatusCode)
		return results
	}

	var data struct {
		Data []struct {
			Name        string `json:"name"`
			FullName    string `json:"full_name"`
			Description string `json:"description"`
			Stars       int    `json:"stars_count"`
			Forks       int    `json:"forks_count"`
			Language    string `json:"language"`
			Owner       struct {
				Login string `json:"login"`
			} `json:"owner"`
			CreatedAt string `json:"created_at"`
			UpdatedAt string `json:"updated_at"`
		} `json:"data"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		utils.Log("%s trending decode error: %v", providerName, err)
		return results
	}

	for _, item := range data.Data {
		owner := item.Owner.Login
		if owner == "" {
			parts := strings.Split(item.FullName, "/")
			if len(parts) >= 2 {
				owner = parts[0]
			}
		}
		results = append(results, gin.H{
			"provider":    providerName,
			"name":        item.Name,
			"full_name":   item.FullName,
			"owner":       owner,
			"description": item.Description,
			"stars":       item.Stars,
			"forks":       item.Forks,
			"language":    item.Language,
			"created_at":  item.CreatedAt,
			"updated_at":  item.UpdatedAt,
			"url":         fmt.Sprintf("%s/%s/%s", urlPrefix, owner, item.Name),
		})
	}

	return results
}

func getTrendingCodeberg(sort string, perPage, page int) []gin.H {
	return getTrendingForgejo(sort, perPage, page, "https://codeberg.org/api/v1", "CODEBERG_TOKEN", "codeberg", "/cb")
}

func getTrendingGitea(sort string, perPage, page int) []gin.H {
	return getTrendingForgejo(sort, perPage, page, giteaconf.APIBase(), giteaconf.TokenEnvVar, "gitea", "/gt")
}

// writeMarkdownAttachment sends markdown as a file download. The file name is
// reduced to safe characters and always ends in .md.
func writeMarkdownAttachment(c *gin.Context, baseName, content string) {
	var safe strings.Builder
	for _, r := range strings.TrimSuffix(strings.TrimSuffix(baseName, ".markdown"), ".md") {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			safe.WriteRune(r)
		}
	}
	name := safe.String()
	if name == "" {
		name = "template"
	}
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.md"`, name))
	c.Data(http.StatusOK, "text/markdown; charset=utf-8", []byte(content))
}

// GetIssueTemplateMarkdownHandler downloads one issue template as markdown.
func GetIssueTemplateMarkdownHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")
	filename := c.Param("filename")

	prov := providerFromPath(c.Request.URL.Path)
	if _, ok := prov.(*ghprovider.GitHubProvider); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "issue templates only supported for GitHub"})
		return
	}

	content, err := github.GetIssueTemplateMarkdown(owner, repo, filename)
	switch {
	case errors.Is(err, github.ErrInvalidTemplateName):
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid template name"})
		return
	case errors.Is(err, github.ErrTemplateNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "template not found"})
		return
	case err != nil:
		utils.Log("Error fetching issue template: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to fetch template"})
		return
	}
	writeMarkdownAttachment(c, filename, content)
}

// GetPullRequestTemplateMarkdownHandler downloads the repository's PR template as markdown.
func GetPullRequestTemplateMarkdownHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")

	prov := providerFromPath(c.Request.URL.Path)
	if _, ok := prov.(*ghprovider.GitHubProvider); !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "pull request templates only supported for GitHub"})
		return
	}

	content, err := github.GetPullRequestTemplate(owner, repo)
	switch {
	case errors.Is(err, github.ErrTemplateNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "pull request template not found"})
		return
	case err != nil:
		utils.Log("Error fetching pull request template: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to fetch template"})
		return
	}
	writeMarkdownAttachment(c, "PULL_REQUEST_TEMPLATE", content)
}

func GetIssueTemplatesHandler(c *gin.Context) {
	owner := c.Param("owner")
	repo := c.Param("repo")

	prov := providerFromPath(c.Request.URL.Path)

	_, ok := prov.(*ghprovider.GitHubProvider)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "issue templates only supported for GitHub"})
		return
	}

	templates, err := github.GetIssueTemplates(owner, repo)
	if err != nil {
		utils.Log("Error fetching issue templates: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, templates)
}
