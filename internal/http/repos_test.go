package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func repoTestRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/identity/register", RegisterIdentityHandler)
	r.GET("/v1/repos", ListReposHandler)
	r.POST("/v1/repos", CreateRepoHandler)
	return r
}

func TestRegisterIdentityRejectsMalformedHash(t *testing.T) {
	for _, body := range []string{
		`{"token_hash":"not-hex"}`,
		`{"token_hash":"` + strings.Repeat("A", 64) + `"}`, // uppercase is rejected
		`{"token_hash":""}`,
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/identity/register", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		repoTestRouter().ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body %s: status %d, want 400", body, w.Code)
		}
	}
}

func TestRepoEndpointsRequireStorage(t *testing.T) {
	// Without a database configured, repository endpoints must fail closed
	// instead of creating identities or repositories.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/repos", nil)
	repoTestRouter().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503", w.Code)
	}
}

func TestIdentityHeaderMustBeWellFormed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/repos", nil)
	c.Request.Header.Set("X-GitGost-Identity", "short")
	if _, ok := repoIdentity(c); ok {
		t.Fatal("malformed identity accepted")
	}
	if c.Writer.Status() != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", c.Writer.Status())
	}
}
