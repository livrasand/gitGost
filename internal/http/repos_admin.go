package http

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/livrasand/gitGost/internal/database"
	"github.com/livrasand/gitGost/internal/repomgmt"
	"github.com/livrasand/gitGost/internal/utils"
)

const maxAdminCommentChars = 65536

// ownedAdmin authenticates the caller, loads their repository and returns the
// forge's issue/PR admin interface. It writes the error response itself.
func ownedAdmin(c *gin.Context) (*database.AnonymousRepoRecord, repomgmt.RepoAdmin, bool) {
	if dbClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "storage is not configured"})
		return nil, nil, false
	}
	id, ok := repoIdentity(c)
	if !ok {
		return nil, nil, false
	}
	rec, ok := loadOwnedRepo(c, id)
	if !ok {
		return nil, nil, false
	}
	forge, ok := repoForge(c, rec.Forge)
	if !ok {
		return nil, nil, false
	}
	admin, ok := forge.(repomgmt.RepoAdmin)
	if !ok {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "this forge does not support issue or pull request management"})
		return nil, nil, false
	}
	return rec, admin, true
}

// adminNumber parses the :number path parameter.
func adminNumber(c *gin.Context) (int, bool) {
	n, err := strconv.Atoi(c.Param("number"))
	if err != nil || n <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid number"})
		return 0, false
	}
	return n, true
}

// writeAdminError maps forge errors to HTTP responses without leaking forge details.
func writeAdminError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, repomgmt.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	case errors.Is(err, repomgmt.ErrNotMergeable):
		c.JSON(http.StatusConflict, gin.H{"error": "pull request cannot be merged; resolve conflicts or checks first"})
	case errors.Is(err, repomgmt.ErrNotConfigured):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "forge is not configured"})
	default:
		utils.Log("repo admin: %v", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "forge request failed"})
	}
}

func listState(c *gin.Context) (string, bool) {
	state := c.DefaultQuery("state", "open")
	if state != "open" && state != "closed" && state != "all" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "state must be open, closed or all"})
		return "", false
	}
	return state, true
}

func stateBody(c *gin.Context, allowed ...string) (string, bool) {
	var req struct {
		State string `json:"state"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return "", false
	}
	for _, a := range allowed {
		if req.State == a {
			return req.State, true
		}
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": "state must be " + strings.Join(allowed, " or ")})
	return "", false
}

// ListIssuesHandler lists issues of the caller's repository (issues only, not pull requests).
func ListIssuesHandler(c *gin.Context) {
	rec, admin, ok := ownedAdmin(c)
	if !ok {
		return
	}
	state, ok := listState(c)
	if !ok {
		return
	}
	issues, err := admin.ListIssues(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo, state)
	if err != nil {
		writeAdminError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"issues": issues})
}

// GetIssueHandler returns one issue.
func GetIssueHandler(c *gin.Context) {
	rec, admin, ok := ownedAdmin(c)
	if !ok {
		return
	}
	n, ok := adminNumber(c)
	if !ok {
		return
	}
	issue, err := admin.GetIssue(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo, n)
	if err != nil {
		writeAdminError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"issue": issue})
}

// ListIssueCommentsHandler returns the comments on an issue or pull request.
func ListIssueCommentsHandler(c *gin.Context) {
	rec, admin, ok := ownedAdmin(c)
	if !ok {
		return
	}
	n, ok := adminNumber(c)
	if !ok {
		return
	}
	comments, err := admin.ListIssueComments(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo, n)
	if err != nil {
		writeAdminError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"comments": comments})
}

// CommentIssueHandler adds a comment to an issue or pull request.
func CommentIssueHandler(c *gin.Context) {
	rec, admin, ok := ownedAdmin(c)
	if !ok {
		return
	}
	n, ok := adminNumber(c)
	if !ok {
		return
	}
	var req struct {
		Body string `json:"body"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
		return
	}
	body := strings.TrimSpace(req.Body)
	if body == "" || len(body) > maxAdminCommentChars {
		c.JSON(http.StatusBadRequest, gin.H{"error": "comment must be between 1 and 65536 characters"})
		return
	}
	if err := admin.CommentOnIssue(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo, n, body); err != nil {
		writeAdminError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"ok": true})
}

// PatchIssueHandler opens or closes an issue.
func PatchIssueHandler(c *gin.Context) {
	rec, admin, ok := ownedAdmin(c)
	if !ok {
		return
	}
	n, ok := adminNumber(c)
	if !ok {
		return
	}
	state, ok := stateBody(c, "open", "closed")
	if !ok {
		return
	}
	if err := admin.SetIssueState(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo, n, state); err != nil {
		writeAdminError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "state": state})
}

// ListPullsHandler lists pull requests of the caller's repository.
func ListPullsHandler(c *gin.Context) {
	rec, admin, ok := ownedAdmin(c)
	if !ok {
		return
	}
	state, ok := listState(c)
	if !ok {
		return
	}
	pulls, err := admin.ListPulls(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo, state)
	if err != nil {
		writeAdminError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"pulls": pulls})
}

// GetPullHandler returns one pull request.
func GetPullHandler(c *gin.Context) {
	rec, admin, ok := ownedAdmin(c)
	if !ok {
		return
	}
	n, ok := adminNumber(c)
	if !ok {
		return
	}
	pull, err := admin.GetPull(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo, n)
	if err != nil {
		writeAdminError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"pull": pull})
}

// MergePullHandler accepts a pull request by merging it.
func MergePullHandler(c *gin.Context) {
	rec, admin, ok := ownedAdmin(c)
	if !ok {
		return
	}
	n, ok := adminNumber(c)
	if !ok {
		return
	}
	if err := admin.MergePull(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo, n); err != nil {
		writeAdminError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "merged": true})
}

// PatchPullHandler rejects (closes) or reopens a pull request without merging it.
func PatchPullHandler(c *gin.Context) {
	rec, admin, ok := ownedAdmin(c)
	if !ok {
		return
	}
	n, ok := adminNumber(c)
	if !ok {
		return
	}
	state, ok := stateBody(c, "open", "closed")
	if !ok {
		return
	}
	if err := admin.SetIssueState(c.Request.Context(), rec.ForgeOwner, rec.ForgeRepo, n, state); err != nil {
		writeAdminError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "state": state})
}
