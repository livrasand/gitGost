package http

import (
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/livrasand/gitGost/internal/github"
	cbprovider "github.com/livrasand/gitGost/internal/provider/codeberg"
	gtprovider "github.com/livrasand/gitGost/internal/provider/gitea"
	glprovider "github.com/livrasand/gitGost/internal/provider/gitlab"
	"github.com/livrasand/gitGost/internal/utils"
)

const maxAttachmentSize = 50 * 1024 * 1024

func UploadAttachmentHandler(c *gin.Context) {
	if isPanicMode() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "service temporarily suspended"})
		return
	}
	slug := providerSlugFromPath(c.Request.URL.Path)
	if slug != "gh" && slug != "gl" && slug != "cb" && slug != "gt" {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "attachments are not supported on this provider"})
		return
	}
	if (slug == "cb" || slug == "gt") && c.Param("number") == "" {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "use /v1/" + slug + "/:owner/:repo/issues/:number/attachments for this provider"})
		return
	}
	number := 0
	if slug == "cb" || slug == "gt" {
		var err error
		number, err = strconv.Atoi(c.Param("number"))
		if err != nil || number <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "valid issue number is required"})
			return
		}
	}
	fileHeader, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "file is required"})
		return
	}
	filename := filepath.Base(strings.ReplaceAll(fileHeader.Filename, "\\", "/"))
	contentType, ok := github.AttachmentContentType(filename)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unsupported file type; use PNG, JPEG, GIF, WebP, SVG, MP4, MOV or WebM"})
		return
	}
	if fileHeader.Size > maxAttachmentSize {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "attachment too large"})
		return
	}
	file, err := fileHeader.Open()
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "could not read file"})
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxAttachmentSize+1))
	if err != nil || len(data) > maxAttachmentSize {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "attachment too large"})
		return
	}

	owner := c.Param("owner")
	repo := c.Param("repo")
	var assetURL string
	switch slug {
	case "gh":
		assetURL, err = github.UploadAttachment(owner, repo, filename, contentType, data, c.PostForm("github_token"))
	case "gl":
		assetURL, err = glprovider.New().UploadAttachment(owner, repo, filename, data)
	case "cb":
		assetURL, err = cbprovider.New().UploadIssueAttachment(owner, repo, number, filename, data)
	case "gt":
		assetURL, err = gtprovider.New().UploadIssueAttachment(owner, repo, number, filename, data)
	}
	if err != nil {
		utils.Log("Error uploading attachment: %v", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"url":      assetURL,
		"markdown": github.AttachmentMarkdown(filename, assetURL),
	})
}
