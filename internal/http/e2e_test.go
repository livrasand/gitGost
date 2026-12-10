package http

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/livrasand/gitGost/internal/config"
)

func TestE2E_CloneAndFetchDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := SetupRouter(&config.Config{})
	srv := httptest.NewServer(r)
	defer srv.Close()

	providers := []string{"gh", "gl", "cb"}
	routes := make(map[string]bool)
	for _, route := range r.Routes() {
		routes[route.Method+" "+route.Path] = true
	}

	for _, provider := range providers {
		t.Run(provider, func(t *testing.T) {
			base := "/v1/" + provider + "/owner/repo"
			resp, err := http.Get(srv.URL + base + "/info/refs?service=git-upload-pack")
			if err != nil {
				t.Fatalf("GET info/refs failed: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusGone {
				t.Errorf("GET info/refs status = %d, want %d", resp.StatusCode, http.StatusGone)
			}

			resp, err = http.Post(srv.URL+base+"/git-upload-pack", "application/x-git-upload-pack-request", strings.NewReader(""))
			if err != nil {
				t.Fatalf("POST git-upload-pack failed: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusGone {
				t.Errorf("POST git-upload-pack status = %d, want %d", resp.StatusCode, http.StatusGone)
			}

			if !routes["GET /v1/"+provider+"/:owner/:repo/info/refs"] {
				t.Errorf("push discovery route for provider %s is missing", provider)
			}
			if !routes["POST /v1/"+provider+"/:owner/:repo/git-receive-pack"] {
				t.Errorf("push route for provider %s is missing", provider)
			}
		})
	}

	for _, path := range []string{"POST /v2/jobs", "GET /v2/jobs/:id", "DELETE /v2/jobs/:id"} {
		if routes[path] {
			t.Errorf("remote clone job route %q should not be registered", path)
		}
	}
}

func TestE2E_GitLabNestedGroupEncodedOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := SetupRouter(&config.Config{})
	srv := httptest.NewServer(r)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/v1/gl/a%2Fb/c/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatalf("GET info/refs failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Errorf("GET info/refs status = %d, want %d", resp.StatusCode, http.StatusGone)
	}
}

func TestE2E_InfoRefs_UnsupportedService(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := SetupRouter(&config.Config{})
	srv := httptest.NewServer(r)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/v1/gh/owner/repo/info/refs?service=git-unknown-service")
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected 400 for unknown service, got %d", resp.StatusCode)
	}
}

func TestE2E_ReactionsNoLongerReturn501(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GITLAB_TOKEN", "")
	t.Setenv("CODEBERG_TOKEN", "")

	gin.SetMode(gin.TestMode)
	r := SetupRouter(&config.Config{})
	srv := httptest.NewServer(r)
	defer srv.Close()

	cases := []struct {
		name       string
		path       string
		wantStatus int
		wantBody   string
	}{
		{
			name:       "github issue reaction",
			path:       "/v1/gh/owner/repo/issues/5/reactions",
			wantStatus: http.StatusInternalServerError,
			wantBody:   "GITHUB_TOKEN not set",
		},
		{
			name:       "github comment reaction",
			path:       "/v1/gh/owner/repo/issues/5/comments/12/reactions",
			wantStatus: http.StatusInternalServerError,
			wantBody:   "GITHUB_TOKEN not set",
		},
		{
			name:       "codeberg issue reaction",
			path:       "/v1/cb/owner/repo/issues/5/reactions",
			wantStatus: http.StatusInternalServerError,
			wantBody:   "CODEBERG_TOKEN not set",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Post(srv.URL+tc.path, "application/json", strings.NewReader(`{"content":"+1"}`))
			if err != nil {
				t.Fatalf("Request failed: %v", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)

			if resp.StatusCode == http.StatusNotImplemented {
				t.Fatalf("reaction endpoint still returns 501 (provider not derived from route); got body %q", body)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("expected status %d, got %d (body: %s)", tc.wantStatus, resp.StatusCode, body)
			}
			if !strings.Contains(string(body), tc.wantBody) {
				t.Errorf("expected body containing %q, got %q", tc.wantBody, body)
			}
		})
	}
}
