package http

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/livrasand/gitGost/internal/github"
)

func TestAttachmentContentType(t *testing.T) {
	tests := []struct {
		filename string
		want     string
		ok       bool
	}{
		{"shot.png", "image/png", true},
		{"PHOTO.JPEG", "image/jpeg", true},
		{"clip.mp4", "video/mp4", true},
		{"notes.txt", "", false},
		{".png", "", false},
		{"../../shot.png", "image/png", true},
	}
	for _, tt := range tests {
		got, ok := github.AttachmentContentType(tt.filename)
		if got != tt.want || ok != tt.ok {
			t.Errorf("AttachmentContentType(%q) = (%q, %v), want (%q, %v)", tt.filename, got, ok, tt.want, tt.ok)
		}
	}
}

func TestAttachmentMarkdown(t *testing.T) {
	url := "https://github.com/user-attachments/assets/abc"
	if got := github.AttachmentMarkdown("shot.png", url); got != "![]("+url+")" {
		t.Errorf("image markdown = %q", got)
	}
	if got := github.AttachmentMarkdown("clip.mp4", url); got != url {
		t.Errorf("video markdown = %q", got)
	}
}

func multipartRequest(t *testing.T, path, field, filename string, content []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if field != "" {
		fw, err := w.CreateFormFile(field, filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func TestUploadAttachmentHandlerValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/gh/:owner/:repo/attachments", UploadAttachmentHandler)
	r.POST("/v1/gl/:owner/:repo/attachments", UploadAttachmentHandler)
	r.POST("/v1/cb/:owner/:repo/attachments", UploadAttachmentHandler)
	r.POST("/v1/cb/:owner/:repo/issues/:number/attachments", UploadAttachmentHandler)
	r.POST("/v1/gt/:owner/:repo/issues/:number/attachments", UploadAttachmentHandler)

	tests := []struct {
		name     string
		path     string
		field    string
		filename string
		want     int
	}{
		{"missing file github", "/v1/gh/owner/repo/attachments", "", "", http.StatusBadRequest},
		{"missing file gitlab", "/v1/gl/owner/repo/attachments", "", "", http.StatusBadRequest},
		{"unsupported type", "/v1/gh/owner/repo/attachments", "file", "notes.txt", http.StatusBadRequest},
		{"codeberg needs issue number", "/v1/cb/owner/repo/attachments", "file", "shot.png", http.StatusNotImplemented},
		{"invalid issue number", "/v1/cb/owner/repo/issues/0/attachments", "file", "shot.png", http.StatusBadRequest},
		{"non numeric issue number", "/v1/gt/owner/repo/issues/abc/attachments", "file", "shot.png", http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, multipartRequest(t, tt.path, tt.field, tt.filename, []byte("data")))
			if w.Code != tt.want {
				t.Errorf("status = %d, want %d (%s)", w.Code, tt.want, w.Body.String())
			}
		})
	}
}
