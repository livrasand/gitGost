package http

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

const identityTokenBytes = 32

type anonymousIdentity struct {
	Token     string
	TokenHash string
	Status    string
	Reason    string
}

func generateIdentityToken() (string, error) {
	buf := make([]byte, identityTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func identityTokenHash(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}

func isValidIdentityToken(token string) bool {
	if len(token) != identityTokenBytes*2 {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func repoPublicHash(tokenHash, owner, repo string) string {
	mac := hmac.New(sha256.New, []byte(tokenHash))
	mac.Write([]byte(strings.ToLower(strings.TrimSpace(owner))))
	mac.Write([]byte("/"))
	mac.Write([]byte(strings.ToLower(strings.TrimSpace(repo))))
	return hex.EncodeToString(mac.Sum(nil))[:16]
}

func createAnonymousIdentity(ctx context.Context) (*anonymousIdentity, error) {
	token, err := generateIdentityToken()
	if err != nil {
		return nil, err
	}
	tokenHash := identityTokenHash(token)
	if dbClient != nil {
		if err := dbClient.InsertAnonymousIdentity(ctx, tokenHash); err != nil {
			return nil, err
		}
	}
	return &anonymousIdentity{Token: token, TokenHash: tokenHash, Status: "active"}, nil
}

func getAnonymousIdentity(ctx context.Context, token string) (*anonymousIdentity, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, nil
	}
	if !isValidIdentityToken(token) {
		return nil, nil
	}
	tokenHash := identityTokenHash(token)
	if dbClient == nil {
		return &anonymousIdentity{Token: token, TokenHash: tokenHash, Status: "active"}, nil
	}
	record, err := dbClient.GetAnonymousIdentityByTokenHash(ctx, tokenHash)
	if err != nil || record == nil {
		return nil, err
	}
	return &anonymousIdentity{Token: token, TokenHash: record.TokenHash, Status: record.Status, Reason: record.Reason}, nil
}

func resolveAnonymousIdentity(ctx context.Context, token string) (*anonymousIdentity, bool, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		id, err := createAnonymousIdentity(ctx)
		return id, true, err
	}
	if !isValidIdentityToken(token) {
		return nil, false, nil
	}
	id, err := getAnonymousIdentity(ctx, token)
	if err != nil {
		return nil, false, err
	}
	if id == nil {
		return nil, false, nil
	}
	return id, false, nil
}

func publicHashForRepo(ctx context.Context, id *anonymousIdentity, owner, repo string) (string, error) {
	if id == nil {
		return "", nil
	}
	if dbClient == nil {
		return repoPublicHash(id.TokenHash, owner, repo), nil
	}
	record, err := dbClient.GetIdentityRepoHash(ctx, id.TokenHash, owner, repo)
	if err != nil {
		return "", err
	}
	if record != nil && record.PublicHash != "" {
		return record.PublicHash, nil
	}
	publicHash := repoPublicHash(id.TokenHash, owner, repo)
	if err := dbClient.InsertIdentityRepoHash(ctx, publicHash, id.TokenHash, owner, repo); err != nil {
		record, getErr := dbClient.GetIdentityRepoHash(ctx, id.TokenHash, owner, repo)
		if getErr == nil && record != nil && record.PublicHash != "" {
			return record.PublicHash, nil
		}
		return "", err
	}
	return publicHash, nil
}

func getIdentityByPublicHash(ctx context.Context, publicHash string) (*anonymousIdentity, error) {
	publicHash = strings.TrimSpace(publicHash)
	if publicHash == "" || dbClient == nil {
		return nil, nil
	}
	repoHash, err := dbClient.GetIdentityRepoHashByPublicHash(ctx, publicHash)
	if err != nil || repoHash == nil {
		return nil, err
	}
	record, err := dbClient.GetAnonymousIdentityByTokenHash(ctx, repoHash.TokenHash)
	if err != nil || record == nil {
		return nil, err
	}
	return &anonymousIdentity{TokenHash: record.TokenHash, Status: record.Status, Reason: record.Reason}, nil
}

func identityFromRequest(c *gin.Context, bodyToken string) (*anonymousIdentity, bool, error) {
	token := strings.TrimSpace(bodyToken)
	if token == "" {
		token = strings.TrimSpace(c.GetHeader("X-GitGost-Identity"))
	}
	return resolveAnonymousIdentity(c.Request.Context(), token)
}

func resolveIdentityForAction(c *gin.Context, bodyToken, owner, repo string) (*anonymousIdentity, string, bool, bool) {
	id, created, err := identityFromRequest(c, bodyToken)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "identity lookup failed"})
		return nil, "", false, false
	}
	if id == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid identity_token"})
		return nil, "", false, false
	}
	publicHash, err := publicHashForRepo(c.Request.Context(), id, owner, repo)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "identity lookup failed"})
		return nil, "", false, false
	}
	if id.Status == "blocked" {
		blockedIdentityResponse(c, publicHash)
		return nil, "", false, false
	}
	return id, publicHash, created, true
}

func blockedIdentityResponse(c *gin.Context, publicHash string) {
	c.JSON(http.StatusForbidden, gin.H{
		"error":   "blocked",
		"message": "You have been blocked by gitGost. If you believe this is a mistake, please contact us at contact@gitgost.livrasand.com",
		"hash":    publicHash,
		"contact": "contact@gitgost.livrasand.com",
	})
}
