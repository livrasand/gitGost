package http

import (
	"github.com/livrasand/gitGost/internal/clientip"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	announcementpkg "github.com/livrasand/gitGost/internal/announcement"

	"github.com/gin-gonic/gin"
	"github.com/livrasand/gitGost/internal/config"
)

func isLocalhostOrigin(origin string) bool {
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := parsed.Hostname()
	return host == "localhost" || host == "127.0.0.1"
}

func localhostCORS() gin.HandlerFunc {
	return func(c *gin.Context) {
		origin := c.GetHeader("Origin")
		if isLocalhostOrigin(origin) {
			c.Header("Access-Control-Allow-Origin", origin)
			c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, OPTIONS")
			c.Header("Access-Control-Allow-Headers", "Content-Type")
			if c.Request.Method == "OPTIONS" {
				c.AbortWithStatus(http.StatusNoContent)
				return
			}
		}
		c.Next()
	}
}

func securityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		c.Header("X-Frame-Options", "DENY")
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		// Do not disclose the server software or hosting platform.
		c.Writer.Header().Del("Server")
		scriptSrc := "script-src 'self' https://esm.sh https://cdn.jsdelivr.net https://unpkg.com https://cdnjs.cloudflare.com https://static.cloudflareinsights.com 'unsafe-inline'"
		connectSrc := "connect-src 'self' capacitor://localhost http://localhost:* https://localhost https://gitgost.livrasand.com https://en.wikipedia.org https://www.wikidata.org https://cloudflareinsights.com https://static.cloudflareinsights.com"
		c.Header("Content-Security-Policy",
			"default-src 'self'; "+
				scriptSrc+"; "+
				"style-src 'self' https://fonts.googleapis.com https://cdnjs.cloudflare.com 'unsafe-inline'; "+
				"font-src 'self' https://fonts.gstatic.com; "+
				"img-src 'self' data: blob: https://* http://*; "+
				"object-src 'none'; "+
				"frame-ancestors 'none'; "+
				connectSrc,
		)
		c.Next()
	}
}

const (
	adminLimiterStoreMax   = 10000
	prCheckLimiterStoreMax = 10000
)

var (
	adminLimiterStore = newBoundedMap[[]time.Time](adminLimiterStoreMax, adminLimiterWin)
	adminLimiterMax   = 10
	adminLimiterWin   = time.Minute
)

func adminLimiter() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := clientip.Key(c)
		count := windowAdd(adminLimiterStore, ip, time.Now(), adminLimiterWin, adminLimiterMax)
		if count > adminLimiterMax {
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "admin rate limit exceeded"})
			return
		}
		c.Next()
	}
}

var (
	prCheckLimiterMax = 30
	prCheckLimiterWin = time.Minute
)

var (
	proxyLimiterMax = 240
	proxyLimiterWin = time.Minute
)

func proxyLimiter() gin.HandlerFunc {
	return prCheckWindowLimiter("proxy rate limit exceeded", proxyLimiterMax, proxyLimiterWin)
}

func prCheckWindowLimiter(message string, max int, win time.Duration) gin.HandlerFunc {
	store := newBoundedMap[[]time.Time](prCheckLimiterStoreMax, win)
	return func(c *gin.Context) {
		ip := clientip.Key(c)
		count := windowAdd(store, ip, time.Now(), win, max)
		if count > max {
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": message})
			return
		}
		c.Next()
	}
}

func prCheckLimiter() gin.HandlerFunc {
	return prCheckWindowLimiter("PR check rate limit exceeded", prCheckLimiterMax, prCheckLimiterWin)
}

const (
	v1WriteLimiterMax = 10
	v1WriteLimiterWin = time.Minute
)

var v1WriteLimiterStore = newBoundedMap[[]time.Time](prCheckLimiterStoreMax, v1WriteLimiterWin)

func v1WriteLimiter() gin.HandlerFunc {
	return func(c *gin.Context) {
		ip := clientip.Key(c)
		count := windowAdd(v1WriteLimiterStore, ip, time.Now(), v1WriteLimiterWin, v1WriteLimiterMax)
		if count > v1WriteLimiterMax {
			c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "anonymous write rate limit exceeded"})
			return
		}
		c.Next()
	}
}

const maxPushSize = 100 * 1024 * 1024

func sizeLimitMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.ContentLength > maxPushSize {
			c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Push too large"})
			return
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxPushSize)
		c.Next()
	}
}

func validationMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		owner := c.Param("owner")
		repo := c.Param("repo")

		if !isValidOwner(owner, strings.HasPrefix(c.Request.URL.Path, "/v1/gl/")) || !isValidRepoName(repo) {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "Invalid repo name"})
			return
		}

		c.Next()
	}
}

func isValidRepoName(name string) bool {
	if len(name) == 0 || len(name) > 100 {
		return false
	}
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	if strings.Contains(name, "..") || strings.Contains(name, "/") {
		return false
	}
	return true
}

func isValidOwner(name string, nested bool) bool {
	if !nested {
		return isValidRepoName(name)
	}
	if len(name) == 0 || len(name) > 300 {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if !isValidRepoName(part) {
			return false
		}
	}
	return true
}

var gitSmartHTTPSuffixes = []string{
	"/info/refs",
	"/git-receive-pack",
}

func isGitSmartHTTPPath(path string) bool {
	for _, suffix := range gitSmartHTTPSuffixes {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

func anonymousAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if isGitSmartHTTPPath(c.Request.URL.Path) {
			c.Next()
			return
		}
		c.Next()
	}
}

func cloneDisabledHandler(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusGone, gin.H{"error": "Git clone and fetch through gitGost are disabled"})
}

func SetupRouter(cfg *config.Config) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	clientip.InitPrivacyKey(cfg.IPHMACCurrentKey, cfg.IPHMACPreviousKey, cfg.TrustedProxyCIDRs)
	startBoundedMapJanitor()
	if cfg.MaintenanceMode {
		InitMaintenance(true, "MAINTENANCE_MODE env")
	}
	if cfg.SponsorBanner {
		InitSponsorBanner(true, "SPONSOR_BANNER env")
	}
	setIssueLimits(cfg)
	initRepoForges()
	r := gin.New()
	r.UseRawPath = true
	r.SetTrustedProxies([]string{})
	r.Use(gin.Recovery())
	r.Use(securityHeaders())
	r.Use(localhostCORS())
	r.Use(crawlerProtectionMiddleware())
	r.Use(maintenanceMiddleware())
	r.GET("/health", HealthHandler)
	r.GET("/metrics", MetricsHandler)
	r.GET("/api/config", ConfigHandler)

	r.GET("/VERIFY", VerifyHandler)
	r.GET("/gitgost-bin", BinaryHandler)
	r.GET("/badges/:badge", BadgeHandler)
	r.GET("/badge/:owner/:repo", BadgePRCountHandler)
	r.GET("/install", InstallScriptHandler)
	r.StaticFile("/robots.txt", "./web/robots.txt")
	r.StaticFile("/llms.txt", "./web/llms.txt")
	r.GET("/repo.html", func(c *gin.Context) { serveDocumentWithGate(c, "./web/repo.html") })
	r.StaticFile("/repos.html", "./web/repos.html")
	r.StaticFile("/js/gitgost-identity.js", "./web/js/gitgost-identity.js")
	r.GET("/profile.html", func(c *gin.Context) { serveDocumentWithGate(c, "./web/profile.html") })
	r.StaticFile("/sw.js", "./web/sw.js")
	r.StaticFile("/colors.json", "./web/colors.json")
	r.StaticFile("/robots.json", "./web/robots.json")
	r.StaticFile("/.well-known/security.txt", "./web/.well-known/security.txt")
	r.Static("/assets", "./web/assets")
	r.StaticFile("/announcement.js", "./web/announcement.js")

	v1 := r.Group("/v1")
	v1.Use(sizeLimitMiddleware())
	v1.Use(validationMiddleware())
	{
		refsHandler := func(c *gin.Context) {
			service := c.Query("service")
			if service == "git-upload-pack" {
				c.AbortWithStatusJSON(http.StatusGone, gin.H{"error": "Git clone and fetch through gitGost are disabled"})
				return
			}
			if service == "git-receive-pack" {
				ReceivePackDiscoveryHandler(c)
			} else {
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "Unsupported service"})
			}
		}

		gh := v1.Group("/gh")
		{
			gh.GET("/:owner/:repo/info/refs", refsHandler)
			gh.POST("/:owner/:repo/git-receive-pack", ReceivePackHandler)
			gh.POST("/:owner/:repo/git-upload-pack", cloneDisabledHandler)
			gh.GET("/:owner/:repo/issues/templates", GetIssueTemplatesHandler)
			gh.GET("/:owner/:repo/issues/templates/:filename", GetIssueTemplateMarkdownHandler)
			gh.GET("/:owner/:repo/pulls/template", GetPullRequestTemplateMarkdownHandler)
			gh.POST("/:owner/:repo/attachments", v1WriteLimiter(), UploadAttachmentHandler)
			gh.POST("/:owner/:repo/issues/anonymous", v1WriteLimiter(), CreateAnonymousIssueHandler)
			gh.PUT("/:owner/:repo/issues/:number", v1WriteLimiter(), EditAnonymousIssueHandler)
			gh.PUT("/:owner/:repo/issues/:number/comments/:comment_id", v1WriteLimiter(), EditAnonymousCommentHandler)
			gh.POST("/:owner/:repo/issues/:number/close", v1WriteLimiter(), CloseAnonymousIssueHandler)
			gh.POST("/:owner/:repo/issues/:number/delete", v1WriteLimiter(), DeleteAnonymousIssueHandler)
			gh.POST("/:owner/:repo/issues/:number/comments/delete", v1WriteLimiter(), DeleteAnonymousCommentHandler)
			gh.POST("/:owner/:repo/issues/:number/reactions", v1WriteLimiter(), CreateReactionHandler)
			gh.POST("/:owner/:repo/issues/:number/comments/anonymous", v1WriteLimiter(), CreateAnonymousCommentHandler)
			gh.POST("/:owner/:repo/issues/:number/comments/:comment_id/reactions", v1WriteLimiter(), CreateReactionHandler)
			gh.POST("/:owner/:repo/pulls/:number/comments/anonymous", v1WriteLimiter(), CreateAnonymousPRCommentHandler)
			gh.POST("/:owner/:repo/discussions/:number/comments/anonymous", v1WriteLimiter(), CreateAnonymousDiscussionCommentHandler)
		}

		gl := v1.Group("/gl")
		{
			gl.GET("/:owner/:repo/info/refs", refsHandler)
			gl.POST("/:owner/:repo/git-receive-pack", ReceivePackHandler)
			gl.POST("/:owner/:repo/git-upload-pack", cloneDisabledHandler)
			gl.POST("/:owner/:repo/attachments", v1WriteLimiter(), UploadAttachmentHandler)
			gl.POST("/:owner/:repo/issues/anonymous", v1WriteLimiter(), CreateAnonymousIssueHandler)
			gl.PUT("/:owner/:repo/issues/:number", v1WriteLimiter(), EditAnonymousIssueHandler)
			gl.PUT("/:owner/:repo/issues/:number/comments/:comment_id", v1WriteLimiter(), EditAnonymousCommentHandler)
			gl.POST("/:owner/:repo/issues/:number/close", v1WriteLimiter(), CloseAnonymousIssueHandler)
			gl.POST("/:owner/:repo/issues/:number/delete", v1WriteLimiter(), DeleteAnonymousIssueHandler)
			gl.POST("/:owner/:repo/issues/:number/comments/delete", v1WriteLimiter(), DeleteAnonymousCommentHandler)
			gl.POST("/:owner/:repo/issues/:number/comments/anonymous", v1WriteLimiter(), CreateAnonymousCommentHandler)
			gl.POST("/:owner/:repo/issues/:number/reactions", v1WriteLimiter(), CreateReactionHandler)
			gl.POST("/:owner/:repo/issues/:number/comments/:comment_id/reactions", v1WriteLimiter(), CreateReactionHandler)
			gl.POST("/:owner/:repo/pulls/:number/comments/anonymous", v1WriteLimiter(), CreateAnonymousPRCommentHandler)
		}

		cb := v1.Group("/cb")
		{
			cb.GET("/:owner/:repo/info/refs", refsHandler)
			cb.POST("/:owner/:repo/git-receive-pack", ReceivePackHandler)
			cb.POST("/:owner/:repo/git-upload-pack", cloneDisabledHandler)
			cb.POST("/:owner/:repo/attachments", v1WriteLimiter(), UploadAttachmentHandler)
			cb.POST("/:owner/:repo/issues/:number/attachments", v1WriteLimiter(), UploadAttachmentHandler)
			cb.POST("/:owner/:repo/issues/anonymous", v1WriteLimiter(), CreateAnonymousIssueHandler)
			cb.POST("/:owner/:repo/issues/:number/close", v1WriteLimiter(), CloseAnonymousIssueHandler)
			cb.POST("/:owner/:repo/issues/:number/delete", v1WriteLimiter(), DeleteAnonymousIssueHandler)
			cb.POST("/:owner/:repo/issues/:number/comments/delete", v1WriteLimiter(), DeleteAnonymousCommentHandler)
			cb.POST("/:owner/:repo/issues/:number/comments/anonymous", v1WriteLimiter(), CreateAnonymousCommentHandler)
			cb.POST("/:owner/:repo/issues/:number/reactions", v1WriteLimiter(), CreateReactionHandler)
			cb.POST("/:owner/:repo/issues/:number/comments/:comment_id/reactions", v1WriteLimiter(), CreateReactionHandler)
			cb.POST("/:owner/:repo/pulls/:number/comments/anonymous", v1WriteLimiter(), CreateAnonymousPRCommentHandler)
		}

		gt := v1.Group("/gt")
		{
			gt.GET("/:owner/:repo/info/refs", refsHandler)
			gt.POST("/:owner/:repo/git-receive-pack", ReceivePackHandler)
			gt.POST("/:owner/:repo/git-upload-pack", cloneDisabledHandler)
			gt.GET("/:owner/:repo/issues/templates", GetIssueTemplatesHandler)
			gt.POST("/:owner/:repo/attachments", v1WriteLimiter(), UploadAttachmentHandler)
			gt.POST("/:owner/:repo/issues/:number/attachments", v1WriteLimiter(), UploadAttachmentHandler)
			gt.POST("/:owner/:repo/issues/anonymous", v1WriteLimiter(), CreateAnonymousIssueHandler)
			gt.POST("/:owner/:repo/issues/:number/close", v1WriteLimiter(), CloseAnonymousIssueHandler)
			gt.POST("/:owner/:repo/issues/:number/delete", v1WriteLimiter(), DeleteAnonymousIssueHandler)
			gt.POST("/:owner/:repo/issues/:number/comments/delete", v1WriteLimiter(), DeleteAnonymousCommentHandler)
			gt.POST("/:owner/:repo/issues/:number/comments/anonymous", v1WriteLimiter(), CreateAnonymousCommentHandler)
			gt.POST("/:owner/:repo/issues/:number/reactions", v1WriteLimiter(), CreateReactionHandler)
			gt.POST("/:owner/:repo/issues/:number/comments/:comment_id/reactions", v1WriteLimiter(), CreateReactionHandler)
			gt.POST("/:owner/:repo/pulls/:number/comments/anonymous", v1WriteLimiter(), CreateAnonymousPRCommentHandler)
		}
	}

	r.GET("/v1/moderation/report", ReportHashHandler)
	r.POST("/v1/moderation/report", ReportHashHandler)

	// Serves the URLs generated by gosterAvatarURL and written into GitHub comments.
	r.GET("/v1/avatar/beam/:hash", GosterAvatarHandler)

	// Public repository management. These routes are outside the /v1 group
	// because that group validates :owner and :repo on every request.
	repoAPI := r.Group("/v1", sizeLimitMiddleware())
	{
		repoAPI.GET("/forges", ListRepoForgesHandler)
		repoAPI.POST("/identity/register", v1WriteLimiter(), RegisterIdentityHandler)
		repoAPI.GET("/repos", ListReposHandler)
		repoAPI.POST("/repos", v1WriteLimiter(), CreateRepoHandler)
		repoAPI.GET("/repos/:id", GetRepoHandler)
		repoAPI.PATCH("/repos/:id", v1WriteLimiter(), UpdateRepoHandler)
		repoAPI.DELETE("/repos/:id", v1WriteLimiter(), DeleteRepoHandler)
		repoAPI.GET("/repos/:id/info/refs", OwnedInfoRefsHandler)
		repoAPI.POST("/repos/:id/git-receive-pack", v1WriteLimiter(), OwnedReceivePackHandler)
		repoAPI.GET("/repos/:id/issues", ListIssuesHandler)
		repoAPI.GET("/repos/:id/issues/:number", GetIssueHandler)
		repoAPI.GET("/repos/:id/issues/:number/comments", ListIssueCommentsHandler)
		repoAPI.POST("/repos/:id/issues/:number/comments", v1WriteLimiter(), CommentIssueHandler)
		repoAPI.PATCH("/repos/:id/issues/:number", v1WriteLimiter(), PatchIssueHandler)
		repoAPI.GET("/repos/:id/pulls", ListPullsHandler)
		repoAPI.GET("/repos/:id/pulls/:number", GetPullHandler)
		repoAPI.GET("/repos/:id/pulls/:number/comments", ListIssueCommentsHandler)
		repoAPI.POST("/repos/:id/pulls/:number/merge", v1WriteLimiter(), MergePullHandler)
		repoAPI.PATCH("/repos/:id/pulls/:number", v1WriteLimiter(), PatchPullHandler)
	}

	api := r.Group("/api")
	{
		api.GET("/recent-prs", RecentPRsHandler)
		api.GET("/pr-status/:hash", PRStatusHandler)
		api.GET("/issue-status/:owner/:repo/:number", IssueStatusHandler)
		api.GET("/pr/:hash/status", prCheckLimiter(), PRCheckHandler)
		api.GET("/search", SearchHandler)
		api.GET("/users/search", prCheckLimiter(), UsersSearchHandler)
		api.GET("/code/search", prCheckLimiter(), CodeSearchHandler)
		api.GET("/github/packages/:owner", prCheckLimiter(), GitHubPackagesHandler)
		api.GET("/users/profile", prCheckLimiter(), UserProfileHandler)
		api.GET("/users/repos", prCheckLimiter(), UserReposHandler)
		api.GET("/users/readme", prCheckLimiter(), UserReadmeHandler)
		api.GET("/users/starred", prCheckLimiter(), UserStarredHandler)
		api.GET("/users/orgs", prCheckLimiter(), UserOrgsHandler)
		api.GET("/users/events", prCheckLimiter(), UserEventsHandler)
		api.GET("/users/contributions", prCheckLimiter(), UserContributionsHandler)
		api.GET("/gh-proxy/*path", proxyLimiter(), GitHubAPIProxyHandler)
		api.GET("/gh-raw/*path", proxyLimiter(), GitHubRawProxyHandler)
		api.GET("/gh-camo/*path", proxyLimiter(), GitHubCamoProxyHandler)
		api.GET("/gh-img/*path", proxyLimiter(), GitHubImagesProxyHandler)
		api.GET("/gh-avatar/*path", proxyLimiter(), GitHubAvatarProxyHandler)
		api.GET("/avatar/beam/:hash", GosterAvatarHandler)
		api.GET("/blame/:provider/:owner/:repo", proxyLimiter(), BlameHandler)
		api.GET("/file-history/:provider/:owner/:repo", proxyLimiter(), FileHistoryHandler)
		api.GET("/release-asset/:provider/:owner/:repo", proxyLimiter(), ReleaseAssetDownloadHandler)
		api.GET("/package-file/:provider/:owner/:repo", proxyLimiter(), PackageFileDownloadHandler)
		api.GET("/trending/:provider", proxyLimiter(), TrendingHandler)
		api.GET("/cb-proxy/*path", proxyLimiter(), CodebergProxyHandler)
		api.GET("/gt-proxy/*path", proxyLimiter(), GiteaProxyHandler)
		api.GET("/gl-proxy/*path", proxyLimiter(), GitLabProxyHandler)
		api.GET("/gl-notes/:owner/:repo/:number", proxyLimiter(), GitLabIssueNotesProxyHandler)
		api.GET("/gl-commit-count/:owner/:repo", proxyLimiter(), GitLabCommitCountHandler)
		api.GET("/gl-avatar", proxyLimiter(), GitLabAvatarHandler)
		api.GET("/gl-commits/:owner/:repo", proxyLimiter(), GitLabCommitsHandler)
		api.GET("/gl-commit-detail/:owner/:repo/:sha", proxyLimiter(), GitLabCommitDetailHandler)
		api.GET("/compare/:provider/:owner/:repo", proxyLimiter(), CompareHandler)
		api.GET("/gh-discussions/:owner/:repo", proxyLimiter(), GitHubDiscussionsProxyHandler)
		api.GET("/gh-discussion/:owner/:repo/:number", proxyLimiter(), GitHubDiscussionDetailProxyHandler)
		api.GET("/gh-wiki/:owner/:repo/:page", proxyLimiter(), GitHubWikiProxyHandler)
		api.GET("/gl-wiki/:owner/:repo", proxyLimiter(), GitLabWikiProxyHandler)
	}

	r.GET("/appeal", AppealStartHandler)
	r.POST("/appeal", AppealStartHandler)
	r.GET("/appeal/:ticket", AppealViewHandler)
	r.POST("/appeal/:ticket", AppealViewHandler)

	admin := r.Group("/admin")
	admin.Use(adminLimiter())
	{
		admin.POST("/panic", PanicHandler)
		admin.POST("/rollback", RollbackBurstHandler)
		admin.POST("/sponsor", SponsorBannerHandler)
		admin.GET("/appeals", AdminAppealsHandler)
		admin.POST("/appeals", AdminAppealsHandler)
		admin.POST("/appeals/:ticket/resolve", AdminAppealResolveHandler)
	}

	r.GET("/api/status", ServiceStatusHandler)
	r.GET("/api/announcement", announcementpkg.RateLimit(), announcementpkg.Handler)

	r.NoRoute(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/api/") {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "unknown API endpoint"})
			return
		}
		if c.Request.Method == http.MethodGet {
			if c.Request.URL.Path == "/" {
				serveDocumentWithGate(c, "./web/index.html")
				return
			}
			parts := strings.Split(strings.Trim(c.Request.URL.Path, "/"), "/")
			isProvider := len(parts) > 0 && (parts[0] == "gh" || parts[0] == "gl" || parts[0] == "cb" || parts[0] == "gt")
			if isProvider && len(parts) >= 2 {
				if len(parts) == 2 {
					serveDocumentWithGate(c, "./web/profile.html")
					return
				}
				profileViews := map[string]bool{
					"stars": true, "followers": true, "following": true,
					"members": true, "projects": true, "packages": true,
				}
				if len(parts) == 3 && profileViews[parts[2]] {
					c.File("./web/profile.html")
					return
				}
				serveDocumentWithGate(c, "./web/repo.html")
				return
			}
			knownPages := map[string]bool{
				"cli": true, "git-extension": true,
				"settings": true, "issue": true, "comment": true,
				"pr-comment": true, "legal": true, "about": true,
			}
			if len(parts) == 1 && knownPages[parts[0]] {
				c.File("./web/index.html")
				return
			}
		}
		body, err := os.ReadFile("./web/index.html")
		if err != nil {
			c.String(http.StatusInternalServerError, "index unavailable")
			return
		}
		c.Data(http.StatusNotFound, "text/html; charset=utf-8", body)
	})

	return r
}
