package http

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/livrasand/gitGost/internal/database"
	"github.com/livrasand/gitGost/internal/repomgmt"
	"github.com/livrasand/gitGost/internal/utils"
)

const (
	maxActiveReposPerIdentity = 1
	repoCreatesPerHour        = 5
)

// repoForgeRegistry holds the forges enabled for public repositories. A forge is
// enabled only when it is listed in GITGOST_REPO_FORGES and has a service-account
// token configured. GitLab and Gitea are deliberately absent until their terms are
// reviewed (docs/LEGAL.md section 11.3).
var repoForgeRegistry = map[string]repomgmt.Forge{}

var repoCreateStore = newBoundedMap[[]time.Time](10000, time.Hour)

var identityHashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// initRepoForges builds the forge registry from the environment.
func initRepoForges() {
	repoForgeRegistry = map[string]repomgmt.Forge{}
	for _, name := range strings.Split(os.Getenv("GITGOST_REPO_FORGES"), ",") {
		switch strings.TrimSpace(strings.ToLower(name)) {
		case "github":
			if tok := strings.TrimSpace(os.Getenv("GITGOST_REPO_GITHUB_TOKEN")); tok != "" {
				repoForgeRegistry["github"] = repomgmt.NewGitHub(tok)
			}
		case "codeberg":
			if tok := strings.TrimSpace(os.Getenv("GITGOST_REPO_CODEBERG_TOKEN")); tok != "" {
				repoForgeRegistry["codeberg"] = repomgmt.NewCodeberg(tok)
			}
		}
	}
}

func randomRepoID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// repoIdentity authenticates a request with the X-GitGost-Identity header. Unlike
// other endpoints it never creates an identity implicitly: repository management
// requires a credential the client already holds.
func repoIdentity(c *gin.Context) (*anonymousIdentity, bool) {
	token := strings.TrimSpace(c.GetHeader("X-GitGost-Identity"))
	if !isValidIdentityToken(token) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid X-GitGost-Identity header"})
		return nil, false
	}
	id, _, err := resolveAnonymousIdentity(c.Request.Context(), token)
	if err != nil {
		utils.Log("repo identity lookup: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "identity lookup failed"})
		return nil, false
	}
	if id == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unknown identity"})
		return nil, false
	}
	if id.Status == "blocked" {
		c.JSON(http.StatusForbidden, gin.H{"error": "identity is blocked"})
		return nil, false
	}
	return id, true
}

// repoForge returns the enabled forge named in a repository record.
func repoForge(c *gin.Context, name string) (repomgmt.Forge, bool) {
	f, ok := repoForgeRegistry[name]
	if !ok {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "forge is not available for repositories"})
		return nil, false
	}
	return f, true
}

func repoForgeURL(forge, owner, repo string) string {
	switch forge {
	case "github":
		return fmt.Sprintf("https://github.com/%s/%s", owner, repo)
	case "codeberg":
		return fmt.Sprintf("https://codeberg.org/%s/%s", owner, repo)
	}
	return ""
}

func repoView(rec database.AnonymousRepoRecord) gin.H {
	return gin.H{
		"id":          rec.ID,
		"forge":       rec.Forge,
		"owner":       rec.ForgeOwner,
		"repo":        rec.ForgeRepo,
		"url":         repoForgeURL(rec.Forge, rec.ForgeOwner, rec.ForgeRepo),
		"description": rec.Description,
		"license":     rec.License,
		"visibility":  rec.Visibility,
		"created_at":  rec.CreatedAt,
		"updated_at":  rec.UpdatedAt,
	}
}

// RegisterIdentityHandler stores the hash of a client-generated credential. The
// server never receives or stores the credential itself: the client keeps the
// secret and sends sha256(secret). Later requests present the secret, which the
// server hashes and looks up.
func RegisterIdentityHandler(c *gin.Context) {
	var req struct {
		TokenHash string `json:"token_hash"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	hash := strings.TrimSpace(req.TokenHash)
	if !identityHashRE.MatchString(hash) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "token_hash must be the 64-character lowercase hex SHA-256 of the credential"})
		return
	}
	if dbClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "storage is not configured"})
		return
	}
	existing, err := dbClient.GetAnonymousIdentityByTokenHash(c.Request.Context(), hash)
	if err != nil {
		utils.Log("register identity lookup: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "registration failed"})
		return
	}
	if existing != nil {
		c.JSON(http.StatusConflict, gin.H{"error": "credential already registered"})
		return
	}
	if err := dbClient.InsertAnonymousIdentity(c.Request.Context(), hash); err != nil {
		utils.Log("register identity insert: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "registration failed"})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"status": "registered"})
}

// ListRepoForgesHandler reports which forges, licenses and limits apply.
func ListRepoForgesHandler(c *gin.Context) {
	forges := make([]string, 0, len(repoForgeRegistry))
	for name := range repoForgeRegistry {
		forges = append(forges, name)
	}
	sort.Strings(forges)
	c.JSON(http.StatusOK, gin.H{
		"forges":                forges,
		"licenses":              repomgmt.AllowedLicenses,
		"visibility":            []string{"public"},
		"max_active_repos":      maxActiveReposPerIdentity,
		"max_description_chars": repomgmt.MaxDescriptionLength,
	})
}

// CreateRepoHandler creates a public repository owned by a service account.
func CreateRepoHandler(c *gin.Context) {
	if dbClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "storage is not configured"})
		return
	}
	id, ok := repoIdentity(c)
	if !ok {
		return
	}
	var req struct {
		Forge       string `json:"forge"`
		Name        string `json:"name"`
		Description string `json:"description"`
		License     string `json:"license"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	forge, ok := repoForge(c, strings.ToLower(strings.TrimSpace(req.Forge)))
	if !ok {
		return
	}
	spec := repomgmt.Spec{Name: req.Name, Description: req.Description, License: req.License}
	if err := repomgmt.ValidateSpec(spec); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	existing, err := dbClient.ListAnonymousRepos(c.Request.Context(), id.TokenHash)
	if err != nil {
		utils.Log("list repos before create: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not check repository limit"})
		return
	}
	if len(existing) >= maxActiveReposPerIdentity {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "repository limit reached for this identity"})
		return
	}
	if count := windowAdd(repoCreateStore, id.TokenHash, time.Now(), time.Hour, repoCreatesPerHour); count > repoCreatesPerHour {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "too many repository creations; try again later"})
		return
	}

	owner, name, err := forge.Create(c.Request.Context(), spec)
	if errors.Is(err, repomgmt.ErrRepoExists) {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		utils.Log("create repo on %s: %v", forge.Name(), err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not create repository on the forge"})
		return
	}

	repoID, err := randomRepoID()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "id generation failed"})
		return
	}
	now := time.Now().UTC()
	rec := database.AnonymousRepoRecord{
		ID:             repoID,
		OwnerTokenHash: id.TokenHash,
		Forge:          forge.Name(),
		ForgeOwner:     owner,
		ForgeRepo:      name,
		Description:    req.Description,
		License:        req.License,
		Visibility:     "public",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := dbClient.InsertAnonymousRepo(c.Request.Context(), rec); err != nil {
		// Roll back so the forge does not keep a repository gitGost cannot manage.
		utils.Log("record repo: %v", err)
		if rbErr := forge.Delete(c.Request.Context(), owner, name); rbErr != nil {
			utils.Log("rollback repo %s/%s on %s failed: %v", owner, name, forge.Name(), rbErr)
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not record repository"})
		return
	}
	c.JSON(http.StatusCreated, repoView(rec))
}

// ListReposHandler lists the caller's active repositories.
func ListReposHandler(c *gin.Context) {
	if dbClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "storage is not configured"})
		return
	}
	id, ok := repoIdentity(c)
	if !ok {
		return
	}
	rows, err := dbClient.ListAnonymousRepos(c.Request.Context(), id.TokenHash)
	if err != nil {
		utils.Log("list repos: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not list repositories"})
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, rec := range rows {
		out = append(out, repoView(rec))
	}
	c.JSON(http.StatusOK, gin.H{"repositories": out})
}

// loadOwnedRepo returns the caller's repository named by :id, writing 404 otherwise.
func loadOwnedRepo(c *gin.Context, id *anonymousIdentity) (*database.AnonymousRepoRecord, bool) {
	rec, err := dbClient.GetAnonymousRepo(c.Request.Context(), c.Param("id"), id.TokenHash)
	if err != nil {
		utils.Log("get repo: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not load repository"})
		return nil, false
	}
	if rec == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "repository not found"})
		return nil, false
	}
	return rec, true
}

// GetRepoHandler returns one of the caller's repositories.
func GetRepoHandler(c *gin.Context) {
	if dbClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "storage is not configured"})
		return
	}
	id, ok := repoIdentity(c)
	if !ok {
		return
	}
	rec, ok := loadOwnedRepo(c, id)
	if !ok {
		return
	}
	c.JSON(http.StatusOK, repoView(*rec))
}

// UpdateRepoHandler changes the name and/or description of one of the caller's repositories.
func UpdateRepoHandler(c *gin.Context) {
	if dbClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "storage is not configured"})
		return
	}
	id, ok := repoIdentity(c)
	if !ok {
		return
	}
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	if req.Name == nil && req.Description == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name or description is required"})
		return
	}
	if req.Name != nil {
		if err := repomgmt.ValidateName(*req.Name); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
	}
	if req.Description != nil && len([]rune(*req.Description)) > repomgmt.MaxDescriptionLength {
		c.JSON(http.StatusBadRequest, gin.H{"error": repomgmt.ErrInvalidDescription.Error()})
		return
	}
	rec, ok := loadOwnedRepo(c, id)
	if !ok {
		return
	}
	forge, ok := repoForge(c, rec.Forge)
	if !ok {
		return
	}

	newName, err := forge.Update(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo, repomgmt.Patch{Name: req.Name, Description: req.Description})
	if errors.Is(err, repomgmt.ErrRepoExists) {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		utils.Log("update repo on %s: %v", forge.Name(), err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not update repository on the forge"})
		return
	}

	fields := map[string]interface{}{"updated_at": time.Now().UTC(), "forge_repo": newName}
	rec.ForgeRepo = newName
	if req.Description != nil {
		fields["description"] = *req.Description
		rec.Description = *req.Description
	}
	rec.UpdatedAt = time.Now().UTC()
	if err := dbClient.UpdateAnonymousRepo(c.Request.Context(), rec.ID, id.TokenHash, fields); err != nil {
		// The forge already changed; report the mismatch instead of hiding it.
		utils.Log("update repo record %s: %v", rec.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "repository changed on the forge but the record could not be updated"})
		return
	}
	c.JSON(http.StatusOK, repoView(*rec))
}

// DeleteRepoHandler deletes one of the caller's repositories. The request must
// repeat the repository name in "confirm" to prevent accidental deletion.
func DeleteRepoHandler(c *gin.Context) {
	if dbClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "storage is not configured"})
		return
	}
	id, ok := repoIdentity(c)
	if !ok {
		return
	}
	var req struct {
		Confirm string `json:"confirm"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid payload"})
		return
	}
	rec, ok := loadOwnedRepo(c, id)
	if !ok {
		return
	}
	if req.Confirm != rec.ForgeRepo {
		c.JSON(http.StatusBadRequest, gin.H{"error": "confirm must equal the repository name"})
		return
	}
	forge, ok := repoForge(c, rec.Forge)
	if !ok {
		return
	}
	if err := forge.Delete(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo); err != nil {
		utils.Log("delete repo on %s: %v", forge.Name(), err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not delete repository on the forge"})
		return
	}
	if err := dbClient.MarkAnonymousRepoDeleted(c.Request.Context(), rec.ID, id.TokenHash); err != nil {
		utils.Log("mark repo deleted %s: %v", rec.ID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "repository deleted on the forge but the record could not be updated"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": rec.ID, "deleted": true})
}
