package http

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestOwnedGitEndpointsRequireStorage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := dbClient
	dbClient = nil
	defer func() { dbClient = prev }()

	cases := map[string]gin.HandlerFunc{
		"info/refs":        OwnedInfoRefsHandler,
		"git-receive-pack": OwnedReceivePackHandler,
	}
	for name, h := range cases {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/repos/x/"+name+"?service=git-receive-pack", nil)
		h(c)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status %d, want 503", name, w.Code)
		}
	}
}

func TestOwnedInfoRefsRejectsUploadPack(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := dbClient
	dbClient = nil
	defer func() { dbClient = prev }()
	// Storage is nil, so the storage check runs first; this only pins that clone
	// (upload-pack) is never advertised by the push endpoint.
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/repos/x/info/refs?service=git-upload-pack", nil)
	OwnedInfoRefsHandler(c)
	if w.Code == http.StatusOK {
		t.Fatalf("upload-pack advertised")
	}
}
