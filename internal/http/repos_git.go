package http

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/livrasand/gitGost/internal/git"
	"github.com/livrasand/gitGost/internal/utils"
)

// Git smart-HTTP endpoints for public repositories gitGost owns. A push is
// accepted only from the identity that created the repository, goes directly to
// the branch on the forge, never forces, and is anonymized against the history
// gitGost has already published.

const ownedReceiveCapabilities = "report-status delete-refs side-band-64k quiet ofs-delta push-options"

// readPushBody returns the request body, decompressing gzip when git sends it.
// The decompressed size is capped at maxPushSize as well.
func readPushBody(c *gin.Context) ([]byte, error) {
	var reader io.Reader = c.Request.Body
	if strings.EqualFold(c.GetHeader("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(c.Request.Body)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		reader = gz
	}
	body, err := io.ReadAll(io.LimitReader(reader, maxPushSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxPushSize {
		return nil, fmt.Errorf("push too large")
	}
	return body, nil
}

// writeOwnedReject answers a push with a sideband error. Git reports it to the user.
func writeOwnedReject(c *gin.Context, msg string) {
	var resp bytes.Buffer
	_ = WriteSidebandLine(&resp, 3, "push rejected: "+msg)
	c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	c.Writer.WriteHeader(http.StatusOK)
	c.Writer.Write(resp.Bytes())
}

// OwnedInfoRefsHandler advertises the branches of a repository the caller owns.
func OwnedInfoRefsHandler(c *gin.Context) {
	if dbClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "storage is not configured"})
		return
	}
	if c.Query("service") != "git-receive-pack" {
		c.JSON(http.StatusForbidden, gin.H{"error": "only pushing is supported for repositories"})
		return
	}
	id, ok := repoIdentity(c)
	if !ok {
		return
	}
	rec, ok := loadOwnedRepo(c, id)
	if !ok {
		return
	}
	forge, ok := repoForge(c, rec.Forge)
	if !ok {
		return
	}
	branches, err := git.ListRemoteBranches(forge.GitURL(rec.ForgeOwner, rec.ForgeRepo), forge.Token())
	if err != nil {
		utils.Log("owned repo refs %s: %v", rec.ID, err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "could not read repository branches"})
		return
	}

	var adv bytes.Buffer
	WritePktLine(&adv, "# service=git-receive-pack\n")
	WritePktLine(&adv, "")
	if len(branches) == 0 {
		WritePktLine(&adv, "0000000000000000000000000000000000000000 capabilities^{}\x00"+ownedReceiveCapabilities+"\n")
	}
	for i, b := range branches {
		line := fmt.Sprintf("%s %s", b.Hash, b.Name)
		if i == 0 {
			line += "\x00" + ownedReceiveCapabilities
		}
		WritePktLine(&adv, line+"\n")
	}
	WritePktLine(&adv, "")

	c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
	c.Writer.WriteHeader(http.StatusOK)
	c.Writer.Write(adv.Bytes())
}

// OwnedReceivePackHandler accepts a push to a repository the caller owns.
func OwnedReceivePackHandler(c *gin.Context) {
	if dbClient == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "storage is not configured"})
		return
	}
	id, ok := repoIdentity(c)
	if !ok {
		return
	}
	rec, ok := loadOwnedRepo(c, id)
	if !ok {
		return
	}
	forge, ok := repoForge(c, rec.Forge)
	if !ok {
		return
	}

	body, err := readPushBody(c)
	if err != nil {
		writeOwnedReject(c, "could not read request body")
		return
	}
	ctx := c.Request.Context()
	seed, err := dbClient.ListRepoCommitMap(ctx, rec.ID)
	if err != nil {
		utils.Log("owned repo commit map %s: %v", rec.ID, err)
		writeOwnedReject(c, "could not load repository history")
		return
	}

	tmp, err := os.MkdirTemp("", "gitgost-owned-*")
	if err != nil {
		writeOwnedReject(c, "internal error")
		return
	}
	defer os.RemoveAll(tmp)

	cloneURL := forge.GitURL(rec.ForgeOwner, rec.ForgeRepo)
	token := forge.Token()
	prepared, ref, err := git.PrepareOwnedPush(tmp, body, cloneURL, token, seed)
	if err != nil {
		writeOwnedReject(c, err.Error())
		return
	}
	if err := git.PushOwnedBranch(tmp, ref, token); err != nil {
		utils.Log("owned repo push %s: %v", rec.ID, err)
		writeOwnedReject(c, err.Error())
		return
	}

	var resp bytes.Buffer
	_ = WriteSidebandPktLine(&resp, 1, "unpack ok")
	_ = WriteSidebandPktLine(&resp, 1, "ok "+ref)
	_ = WriteSidebandFlush(&resp, 1)

	// The push has landed. If recording the mapping fails, the next push cannot
	// be rewritten onto this history, so say so instead of failing silently.
	if err := dbClient.InsertRepoCommitMap(ctx, rec.ID, prepared.Added); err != nil {
		utils.Log("owned repo commit map save %s: %v", rec.ID, err)
		_ = WriteSidebandLine(&resp, 2, "remote: warning: push succeeded but history mapping could not be saved; later pushes may be rejected")
	}

	c.Writer.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	c.Writer.WriteHeader(http.StatusOK)
	c.Writer.Write(resp.Bytes())
}
