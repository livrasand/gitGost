package http

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/livrasand/gitGost/internal/clientip"
)

const (
	publicReadLimiterMax = 240
	publicReadLimiterWin = time.Minute
)

var aiCrawlerUserAgents = []string{
	"gptbot",
	"chatgpt-user",
	"oai-searchbot",
	"claudebot",
	"claude-web",
	"claude-user",
	"anthropic-ai",
	"perplexitybot",
	"perplexity-user",
	"bytespider",
	"ccbot",
	"cohere-ai",
	"amazonbot",
	"meta-externalagent",
	"google-extended",
	"applebot-extended",
}

func crawlerProtectionMiddleware() gin.HandlerFunc {
	return gin.HandlerFunc(func(c *gin.Context) {
		path := c.Request.URL.Path
		if path != "/robots.txt" && path != "/robots.json" && isAICrawler(c.GetHeader("User-Agent")) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "automated crawler not allowed"})
			return
		}

		publicReadLimiter(c)
	})
}

var publicReadLimiter = publicReadRateLimiter(publicReadLimiterMax, publicReadLimiterWin)

func publicReadRateLimiter(max int, window time.Duration) gin.HandlerFunc {
	store := newBoundedMap[[]time.Time](prCheckLimiterStoreMax, window)
	return func(c *gin.Context) {
		if c.Request.URL.Path != "/health" && (c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead) {
			count := windowAdd(store, clientip.Key(c), time.Now(), window, max)
			if count > max {
				c.Header("Retry-After", "60")
				c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "public read rate limit exceeded"})
				return
			}
		}
		c.Next()
	}
}

func isAICrawler(userAgent string) bool {
	userAgent = strings.ToLower(userAgent)
	for _, token := range aiCrawlerUserAgents {
		if strings.Contains(userAgent, token) {
			return true
		}
	}
	return false
}
