package clientip

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func ctxWith(headers map[string]string, remote string) *gin.Context {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	req.RemoteAddr = remote
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	c.Request = req
	return c
}

func TestFromPrefersFlyClientIPFromTrustedDeployment(t *testing.T) {
	t.Setenv("FLY_APP_NAME", "gitgost")
	InitPrivacyKey("test", "", "")
	c := ctxWith(map[string]string{
		"Fly-Client-IP":   "203.0.113.7",
		"X-Forwarded-For": "198.51.100.1",
	}, "fdaa::3")
	if got := From(c); got != "203.0.113.7" {
		t.Errorf("From = %q, want 203.0.113.7", got)
	}
}

func TestFromUsesForwardedForOnlyFromConfiguredProxy(t *testing.T) {
	t.Setenv("FLY_APP_NAME", "")
	InitPrivacyKey("test", "", "10.0.0.0/8")
	c := ctxWith(map[string]string{
		"Fly-Client-IP":   "203.0.113.99",
		"X-Forwarded-For": "198.51.100.1, 10.0.0.2",
	}, "10.0.0.1:1234")
	if got := From(c); got != "198.51.100.1" {
		t.Errorf("From = %q, want 198.51.100.1", got)
	}
}

func TestFromIgnoresForwardedHeadersFromUntrustedPeer(t *testing.T) {
	t.Setenv("FLY_APP_NAME", "")
	InitPrivacyKey("test", "", "10.0.0.0/8")
	c := ctxWith(map[string]string{
		"Fly-Client-IP":   "198.51.100.8",
		"X-Forwarded-For": "198.51.100.9",
	}, "192.0.2.44:4000")
	if got := From(c); got != "192.0.2.44" {
		t.Fatalf("From = %q, want connection peer 192.0.2.44", got)
	}
}

func TestFromFallsBackToRemoteAddr(t *testing.T) {
	t.Setenv("FLY_APP_NAME", "")
	InitPrivacyKey("test", "", "")
	c := ctxWith(nil, "192.0.2.9:4000")
	if got := From(c); got != "192.0.2.9" {
		t.Errorf("From = %q, want 192.0.2.9", got)
	}
}

func TestFromIgnoresInvalidHeaders(t *testing.T) {
	t.Setenv("FLY_APP_NAME", "")
	InitPrivacyKey("test", "", "")
	c := ctxWith(map[string]string{"Fly-Client-IP": "not-an-ip"}, "192.0.2.9:4000")
	if got := From(c); got != "192.0.2.9" {
		t.Errorf("From = %q, want 192.0.2.9", got)
	}
}

func TestRateLimitKeyIPv4(t *testing.T) {
	if got := RateLimitKey("203.0.113.7"); got != "203.0.113.7" {
		t.Errorf("got %q", got)
	}
	if got := RateLimitKey("::ffff:203.0.113.7"); got != "203.0.113.7" {
		t.Errorf("mapped IPv4: got %q", got)
	}
}

func TestRateLimitKeyIPv6SameSubnet(t *testing.T) {
	a := RateLimitKey("2001:db8:1:2:aaaa:bbbb:cccc:dddd")
	b := RateLimitKey("2001:db8:1:2:1111:2222:3333:4444")
	if a != b {
		t.Errorf("addresses in the same /64 got different keys: %q vs %q", a, b)
	}
	if a != "2001:db8:1:2::/64" {
		t.Errorf("key = %q, want 2001:db8:1:2::/64", a)
	}
}

func TestRateLimitKeyIPv6DifferentSubnet(t *testing.T) {
	a := RateLimitKey("2001:db8:1:2::1")
	b := RateLimitKey("2001:db8:1:3::1")
	if a == b {
		t.Errorf("different /64 subnets share key %q", a)
	}
}

func TestRateLimitKeyUnparseable(t *testing.T) {
	if got := RateLimitKey("garbage"); got != "unknown" {
		t.Errorf("got %q, want unknown", got)
	}
}

func TestHMACDoesNotExposeNormalizedIP(t *testing.T) {
	InitPrivacyKey("test-current", "", "")
	one := HMAC("203.0.113.7")
	two := HMAC("203.0.113.7")
	other := HMAC("203.0.113.8")
	if one != two {
		t.Fatal("same IP should produce the same bucket")
	}
	if one == "203.0.113.7" || one == "203.0.113.8" {
		t.Fatal("HMAC bucket exposed the original IP")
	}
	if one == other {
		t.Fatal("different IPs should produce different buckets")
	}
}

func TestHMACKeyRotationChangesBucket(t *testing.T) {
	InitPrivacyKey("key-a", "", "")
	old := HMAC("203.0.113.7")
	InitPrivacyKey("key-b", "key-a", "")
	current := HMAC("203.0.113.7")
	if old == current {
		t.Fatal("rotating the key should change the bucket")
	}
	if len(HMACs("203.0.113.7")) != 2 {
		t.Fatal("rotation should expose current and previous bucket for overlap")
	}
}

func TestKeyUsesSubmitterIPAndNormalizesIPv6Prefix(t *testing.T) {
	t.Setenv("FLY_APP_NAME", "gitgost")
	InitPrivacyKey("test-key", "", "")
	first := ctxWith(
		map[string]string{"Fly-Client-IP": "2001:db8:1:2:aaaa:bbbb:cccc:dddd"},
		"fdaa::3",
	)
	second := ctxWith(
		map[string]string{"Fly-Client-IP": "2001:db8:1:2:1111:2222:3333:4444"},
		"fdaa::3",
	)
	one := Key(first)
	two := Key(second)
	if one != two {
		t.Fatalf("submitter addresses in the same IPv6 /64 should share a bucket: %q != %q", one, two)
	}
	if one == HMAC("fdaa::3") {
		t.Fatal("rate-limit key used the Fly server peer instead of the submitter")
	}
}

func TestUntrustedForwardedHeadersCannotChangeRateLimitBucket(t *testing.T) {
	t.Setenv("FLY_APP_NAME", "")
	InitPrivacyKey("test-key", "", "")
	one := ctxWith(map[string]string{
		"Fly-Client-IP":   "198.51.100.1",
		"X-Forwarded-For": "198.51.100.1",
	}, "192.0.2.9:4000")
	two := ctxWith(map[string]string{
		"Fly-Client-IP":   "198.51.100.2",
		"X-Forwarded-For": "198.51.100.2",
	}, "192.0.2.9:4000")
	if Key(one) != Key(two) {
		t.Fatal("untrusted forwarding headers should not affect the bucket")
	}
}
