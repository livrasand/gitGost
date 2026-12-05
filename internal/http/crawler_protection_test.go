package http

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/livrasand/gitGost/internal/clientip"
)

func TestCrawlerProtectionMiddleware(t *testing.T) {
	clientip.InitPrivacyKey("test-crawler-protection-key", "", "")

	router := gin.New()
	router.Use(crawlerProtectionMiddleware())
	router.GET("/*path", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	tests := []struct {
		name       string
		path       string
		userAgent  string
		wantStatus int
	}{
		{
			name:       "blocks identifiable AI crawlers",
			path:       "/api/stats",
			userAgent:  "GPTBot/1.0",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "allows crawlers to retrieve crawler policy",
			path:       "/robots.txt",
			userAgent:  "GPTBot/1.0",
			wantStatus: http.StatusNoContent,
		},
		{
			name:       "keeps Git clients functional",
			path:       "/v1/gh/owner/repo/info/refs",
			userAgent:  "git/2.39.0",
			wantStatus: http.StatusNoContent,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			req.RemoteAddr = "192.0.2.123:1234"
			req.Header.Set("User-Agent", tt.userAgent)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, tt.wantStatus)
			}
		})
	}
}

func TestPublicReadLimiterCapsRequestsPerClient(t *testing.T) {
	clientip.InitPrivacyKey("test-public-read-limiter-key", "", "")
	router := gin.New()
	router.Use(publicReadRateLimiter(2, time.Minute))
	router.GET("/api/stats", func(c *gin.Context) { c.Status(http.StatusNoContent) })

	for i, wantStatus := range []int{http.StatusNoContent, http.StatusNoContent, http.StatusTooManyRequests} {
		req := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
		req.RemoteAddr = "192.0.2.124:1234"
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, req)
		if recorder.Code != wantStatus {
			t.Fatalf("request %d status = %d, want %d", i+1, recorder.Code, wantStatus)
		}
	}
}
