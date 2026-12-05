package http

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	giteaconf "github.com/livrasand/gitGost/internal/gitea"
)

var releaseAssetHosts = map[string][]string{
	"gh": {
		"github.com",
		"api.github.com",
		"codeload.github.com",
		"objects.githubusercontent.com",
		".githubusercontent.com",
	},
	"gl": {
		"gitlab.com",
	},
	"cb": {
		"codeberg.org",
	},
	"gt": {
		giteaconf.Host(),
	},
}

var (
	errInvalidURLProvider = errors.New("unsupported provider")
	errInvalidURL         = errors.New("invalid url")
	errURLHostNotAllowed  = errors.New("host not allowed for this provider")
)

func releaseAssetHostAllowed(provider, host string) bool {
	host = strings.ToLower(host)
	for _, h := range releaseAssetHosts[provider] {
		if strings.HasPrefix(h, ".") {
			if strings.HasSuffix(host, h) || host == strings.TrimPrefix(h, ".") {
				return true
			}
			continue
		}
		if host == h {
			return true
		}
	}
	return false
}

// resolveReleaseAssetHost devuelve el hostname literal permitido para cada proveedor
// sin reutilizar el valor controlado por el cliente.
func resolveReleaseAssetHost(provider, host string) (string, bool) {
	switch provider {
	case "gh":
		switch strings.ToLower(host) {
		case "github.com":
			return "github.com", true
		case "api.github.com":
			return "api.github.com", true
		case "codeload.github.com":
			return "codeload.github.com", true
		case "objects.githubusercontent.com":
			return "objects.githubusercontent.com", true
		case "release-assets.githubusercontent.com":
			return "release-assets.githubusercontent.com", true
		case "raw.githubusercontent.com":
			return "raw.githubusercontent.com", true
		case "media.githubusercontent.com":
			return "media.githubusercontent.com", true
		case "gist.githubusercontent.com":
			return "gist.githubusercontent.com", true
		}
	case "gl":
		if strings.ToLower(host) == "gitlab.com" {
			return "gitlab.com", true
		}
	case "cb":
		if strings.ToLower(host) == "codeberg.org" {
			return "codeberg.org", true
		}
	case "gt":
		if giteaHost := strings.ToLower(giteaconf.Host()); strings.ToLower(host) == giteaHost {
			return giteaHost, true
		}
	}
	return "", false
}

func resolveUpstreamURL(rawURL, provider string) (string, string, error) {
	if _, ok := releaseAssetHosts[provider]; !ok {
		return "", "", errInvalidURLProvider
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return "", "", errInvalidURL
	}
	if parsed.User != nil {
		return "", "", errInvalidURL
	}
	host, ok := resolveReleaseAssetHost(provider, parsed.Host)
	if !ok {
		return "", "", errURLHostNotAllowed
	}
	target := "https://" + host + "/" + strings.TrimLeft(parsed.EscapedPath(), "/")
	if parsed.RawQuery != "" {
		target = target + "?" + parsed.RawQuery
	}
	return target, parsed.Path, nil
}

func streamProxiedFile(c *gin.Context) {
	provider := c.Param("provider")
	switch provider {
	case "github":
		provider = "gh"
	case "gitlab":
		provider = "gl"
	case "codeberg":
		provider = "cb"
	case "gitea":
		provider = "gt"
	}
	if _, ok := releaseAssetHosts[provider]; !ok {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "unsupported provider"})
		return
	}
	rawURL := c.Query("url")
	if rawURL == "" {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "url is required"})
		return
	}
	targetURL, targetPath, err := resolveUpstreamURL(rawURL, provider)
	switch {
	case errors.Is(err, errURLHostNotAllowed):
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": errURLHostNotAllowed.Error()})
		return
	case err != nil:
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, targetURL, nil)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "failed to build request"})
		return
	}
	req.Header.Set("User-Agent", "gitGost/1.0")
	client := &http.Client{
		Timeout: 10 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "https" || !releaseAssetHostAllowed(provider, req.URL.Host) {
				return fmt.Errorf("redirect to disallowed destination")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "failed to reach the forge"})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		c.AbortWithStatusJSON(resp.StatusCode, gin.H{"error": fmt.Sprintf("upstream status %d", resp.StatusCode)})
		return
	}

	filename := path.Base(targetPath)
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, e := mime.ParseMediaType(cd); e == nil && params["filename"] != "" {
			filename = params["filename"]
		}
	}
	if filename == "" || filename == "." || filename == "/" {
		filename = "download"
	}

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		c.Writer.Header().Set("Content-Type", ct)
	} else {
		c.Writer.Header().Set("Content-Type", "application/octet-stream")
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		c.Writer.Header().Set("Content-Length", cl)
	}
	c.Writer.Header().Set("Content-Disposition",
		fmt.Sprintf("attachment; filename=\"%s\"", strings.ReplaceAll(filename, "\"", "")))
	c.Writer.WriteHeader(http.StatusOK)
	if _, err := io.Copy(c.Writer, resp.Body); err != nil {
		return
	}
}

func ReleaseAssetDownloadHandler(c *gin.Context) {
	streamProxiedFile(c)
}

func PackageFileDownloadHandler(c *gin.Context) {
	streamProxiedFile(c)
}
