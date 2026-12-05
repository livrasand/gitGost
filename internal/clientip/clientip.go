// Package clientip extracts the real submitter IP and normalizes it into a
// rate-limit key.
package clientip

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
)

var (
	ipHMACMu          sync.RWMutex
	ipHMACKey         []byte
	ipHMACPreviousKey []byte
	trustedProxyMu    sync.RWMutex
	trustedProxies    []netip.Prefix
	flyDeployment     bool
)

func InitPrivacyKey(currentKey, previousKey string, trustedProxyCIDRs string) {
	material := strings.TrimSpace(currentKey)
	if material == "" {
		material = strings.TrimSpace(os.Getenv("GITGOST_GATE_KEY"))
	}
	if material == "" {
		random := make([]byte, 32)
		if _, err := rand.Read(random); err != nil {
			panic("cannot initialize IP privacy key: " + err.Error())
		}
		material = hex.EncodeToString(random)
	}
	sum := sha256.Sum256([]byte("gitGost:ip-hmac:" + material))
	ipHMACMu.Lock()
	ipHMACKey = sum[:]
	ipHMACPreviousKey = nil
	if previous := strings.TrimSpace(previousKey); previous != "" {
		prev := sha256.Sum256([]byte("gitGost:ip-hmac:" + previous))
		ipHMACPreviousKey = prev[:]
	}
	ipHMACMu.Unlock()

	proxies := make([]netip.Prefix, 0)
	for _, value := range strings.Split(trustedProxyCIDRs, ",") {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err == nil {
			proxies = append(proxies, prefix.Masked())
		}
	}
	trustedProxyMu.Lock()
	trustedProxies = proxies
	flyDeployment = strings.TrimSpace(os.Getenv("FLY_APP_NAME")) != ""
	trustedProxyMu.Unlock()
}

func HMAC(normalizedIP string) string {
	ipHMACMu.RLock()
	key := append([]byte(nil), ipHMACKey...)
	ipHMACMu.RUnlock()
	if len(key) == 0 {
		sum := sha256.Sum256([]byte("gitGost:ip-hmac:ephemeral"))
		key = sum[:]
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(normalizedIP))
	return "ip-" + hex.EncodeToString(mac.Sum(nil))[:24]
}

func HMACs(normalizedIP string) []string {
	current := HMAC(normalizedIP)
	ipHMACMu.RLock()
	key := append([]byte(nil), ipHMACPreviousKey...)
	ipHMACMu.RUnlock()
	if len(key) == 0 {
		return []string{current}
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(normalizedIP))
	return []string{current, "ip-" + hex.EncodeToString(mac.Sum(nil))[:24]}
}

// From uses Fly-Client-IP in Fly deployments. Elsewhere, it trusts
// X-Forwarded-For only when the direct peer belongs to a configured proxy.
func From(c *gin.Context) string {
	peer := remoteAddr(c.Request.RemoteAddr)
	if peer == "" {
		return "unknown"
	}
	if isFlyDeployment() {
		if candidate := parseAddress(c.GetHeader("Fly-Client-IP")); candidate != "" {
			return candidate
		}
		return peer
	}
	if !isTrustedProxy(peer) {
		return peer
	}
	if candidate := clientFromForwardedFor(c.GetHeader("X-Forwarded-For")); candidate != "" {
		return candidate
	}
	return peer
}

func isFlyDeployment() bool {
	trustedProxyMu.RLock()
	defer trustedProxyMu.RUnlock()
	return flyDeployment
}

func remoteAddr(value string) string {
	host, _, err := net.SplitHostPort(value)
	if err != nil {
		host = value
	}
	return parseAddress(host)
}

func parseAddress(value string) string {
	address, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil {
		return ""
	}
	return address.Unmap().String()
}

func isTrustedProxy(value string) bool {
	address, err := netip.ParseAddr(value)
	if err != nil {
		return false
	}
	address = address.Unmap()
	trustedProxyMu.RLock()
	defer trustedProxyMu.RUnlock()
	for _, prefix := range trustedProxies {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

func clientFromForwardedFor(value string) string {
	if strings.TrimSpace(value) == "" {
		return ""
	}
	addresses := strings.Split(value, ",")
	for i := len(addresses) - 1; i >= 0; i-- {
		candidate := parseAddress(addresses[i])
		if candidate == "" {
			return ""
		}
		if !isTrustedProxy(candidate) {
			return candidate
		}
	}
	return ""
}

// RateLimitKey normalizes an IP for use as a rate-limit bucket. IPv4 addresses
// are used as-is. An IPv6 address is replaced by its /64 prefix, because a single
// visitor usually controls the whole /64 and could otherwise rotate addresses to
// bypass per-IP limits.
func RateLimitKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return "unknown"
	}
	if v4 := parsed.To4(); v4 != nil {
		return v4.String()
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// Key returns the normalized rate-limit key for the request's submitter.
func Key(c *gin.Context) string {
	return HMAC(RateLimitKey(From(c)))
}
