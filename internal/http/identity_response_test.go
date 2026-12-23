package http

import (
	"testing"

	"github.com/gin-gonic/gin"
)

func TestWithIdentityTokenAddsTokenWhenPresent(t *testing.T) {
	resp := withIdentityToken(gin.H{"hash": "abc"}, &anonymousIdentity{Token: "tok-123"})
	if got := resp["identity_token"]; got != "tok-123" {
		t.Fatalf("identity_token = %v, want tok-123", got)
	}
}

func TestWithIdentityTokenOmitsWhenMissing(t *testing.T) {
	for _, id := range []*anonymousIdentity{nil, {Token: ""}} {
		resp := withIdentityToken(gin.H{"hash": "abc"}, id)
		if _, ok := resp["identity_token"]; ok {
			t.Fatalf("identity_token should be absent for %+v", id)
		}
	}
}
