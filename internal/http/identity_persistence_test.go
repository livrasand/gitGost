package http

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// withoutStorage runs fn with no database, so identity lookups stay in memory.
func withoutStorage(t *testing.T, fn func()) {
	t.Helper()
	prev := dbClient
	dbClient = nil
	defer func() { dbClient = prev }()
	fn()
}

// The same identity token must resolve to the same identity every time, and
// must not create a new one. Otherwise each comment gets a new public alias.
func TestSameIdentityTokenResolvesToSameIdentity(t *testing.T) {
	withoutStorage(t, func() {
		token := strings.Repeat("ab", identityTokenBytes)
		ctx := context.Background()

		first, created1, err := resolveAnonymousIdentity(ctx, token)
		if err != nil || first == nil {
			t.Fatalf("first resolve: id=%v err=%v", first, err)
		}
		second, created2, err := resolveAnonymousIdentity(ctx, token)
		if err != nil || second == nil {
			t.Fatalf("second resolve: id=%v err=%v", second, err)
		}
		if created1 || created2 {
			t.Fatalf("a known token created an identity (created1=%v created2=%v)", created1, created2)
		}
		if first.TokenHash != second.TokenHash {
			t.Fatalf("token hash changed between calls")
		}
		if a, b := repoPublicHash(first.TokenHash, "owner", "repo"), repoPublicHash(second.TokenHash, "owner", "repo"); a != b {
			t.Fatalf("public hash for the same repo changed: %s vs %s", a, b)
		}
	})
}

// Without any identity, a fresh identity is created: that is the only case where a new hash is correct.
func TestMissingIdentityCreatesNewIdentity(t *testing.T) {
	withoutStorage(t, func() {
		_, created, err := resolveAnonymousIdentity(context.Background(), "")
		if err != nil || !created {
			t.Fatalf("created=%v err=%v, want a new identity", created, err)
		}
	})
}

// The identity sent in the header is used when the body carries none, so both
// transports resolve to the same identity.
func TestHeaderIdentityIsUsedWhenBodyHasNone(t *testing.T) {
	withoutStorage(t, func() {
		gin.SetMode(gin.TestMode)
		token := strings.Repeat("cd", identityTokenBytes)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/gh/o/r/issues/1/comments/anonymous", nil)
		c.Request.Header.Set("X-GitGost-Identity", token)

		id, created, err := identityFromRequest(c, "")
		if err != nil || id == nil || created {
			t.Fatalf("id=%v created=%v err=%v", id, created, err)
		}
		if id.TokenHash != identityTokenHash(token) {
			t.Fatalf("resolved a different identity than the header token")
		}
	})
}
