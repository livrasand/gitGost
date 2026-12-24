package git

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "user.name=test", "-c", "user.email=test@example.invalid"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func commitEmpty(t *testing.T, dir, msg string) string {
	t.Helper()
	runGit(t, dir, "commit", "--allow-empty", "-m", msg)
	return runGit(t, dir, "rev-parse", "HEAD")
}

// pushBody builds the receive-pack request git would send for sha on ref.
func pushBody(t *testing.T, clientDir, sha, ref string) []byte {
	t.Helper()
	return pushBodyNew(t, clientDir, sha, sha, ref)
}

// pushBodyNew packs the objects reachable from packSha and announces newSHA as the new ref value.
func pushBodyNew(t *testing.T, clientDir, packSha, newSHA, ref string) []byte {
	t.Helper()
	cmd := exec.Command("git", "pack-objects", "--revs", "--stdout")
	cmd.Dir = clientDir
	cmd.Stdin = strings.NewReader(packSha + "\n")
	pack, err := cmd.Output()
	if err != nil {
		t.Fatalf("pack-objects: %v", err)
	}
	var buf bytes.Buffer
	line := fmt.Sprintf("0000000000000000000000000000000000000000 %s %s\x00report-status\n", newSHA, ref)
	buf.WriteString(fmt.Sprintf("%04x%s", len(line)+4, line))
	buf.WriteString("0000")
	buf.Write(pack)
	return buf.Bytes()
}

func newClient(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "init", "-b", "main")
	return dir
}

func TestOwnedPushFastForwardRewritesOntoPublishedHead(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	runGit(t, root, "init", "--bare", "-b", "main", remote)

	// First push: one commit, nothing published yet.
	client := newClient(t, root, "client")
	c1 := commitEmpty(t, client, "first")
	work1 := t.TempDir()
	res1, ref1, err := PrepareOwnedPush(work1, pushBody(t, client, c1, "refs/heads/main"), remote, "", nil)
	if err != nil {
		t.Fatalf("first push prepare: %v", err)
	}
	if ref1 != "refs/heads/main" {
		t.Fatalf("ref = %q", ref1)
	}
	if err := PushOwnedBranch(work1, ref1, ""); err != nil {
		t.Fatalf("first push: %v", err)
	}
	anon1 := runGit(t, remote, "rev-parse", "main")
	if anon1 == c1 {
		t.Fatalf("published commit was not anonymized")
	}
	if res1.Added[c1] != anon1 {
		t.Fatalf("mapping = %v, want %s -> %s", res1.Added, c1, anon1)
	}
	if author := runGit(t, remote, "log", "-1", "--format=%ae", "main"); author != "anonymous@gitgost.local" {
		t.Fatalf("author = %q", author)
	}

	// Second push: a new commit on top of c1. The seed carries c1 -> anon1 so
	// the new head extends the published history without force.
	c2 := commitEmpty(t, client, "second")
	work2 := t.TempDir()
	res2, _, err := PrepareOwnedPush(work2, pushBody(t, client, c2, "refs/heads/main"), remote, "", map[string]string{c1: anon1})
	if err != nil {
		t.Fatalf("second push prepare: %v", err)
	}
	if err := PushOwnedBranch(work2, "refs/heads/main", ""); err != nil {
		t.Fatalf("second push: %v", err)
	}
	anon2 := runGit(t, remote, "rev-parse", "main")
	if anon2 != res2.NewHead {
		t.Fatalf("remote head %s, prepared %s", anon2, res2.NewHead)
	}
	if parent := runGit(t, remote, "rev-parse", "main^"); parent != anon1 {
		t.Fatalf("parent = %s, want published %s", parent, anon1)
	}
	if _, found := res2.Added[c1]; found {
		t.Fatalf("seeded commit should not be reported as new")
	}

	// Divergent history: an unrelated commit must be rejected, never forced.
	other := newClient(t, root, "other")
	x1 := commitEmpty(t, other, "unrelated")
	if _, _, err := PrepareOwnedPush(t.TempDir(), pushBody(t, other, x1, "refs/heads/main"), remote, "", map[string]string{c1: anon1}); err == nil {
		t.Fatalf("divergent push was accepted")
	} else if !strings.Contains(err.Error(), "not a fast-forward") {
		t.Fatalf("unexpected error: %v", err)
	}
	if head := runGit(t, remote, "rev-parse", "main"); head != anon2 {
		t.Fatalf("remote head changed to %s after rejected push", head)
	}
}

func TestOwnedPushRejectsNonBranchAndDelete(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	client := newClient(t, root, "client")
	c1 := commitEmpty(t, client, "x")

	if _, _, err := PrepareOwnedPush(t.TempDir(), pushBody(t, client, c1, "refs/tags/v1"), "unused", "", nil); err == nil || !strings.Contains(err.Error(), "only branches") {
		t.Fatalf("tag push error = %v", err)
	}
	if _, _, err := PrepareOwnedPush(t.TempDir(), pushBodyNew(t, client, c1, zeroSHA, "refs/heads/main"), "unused", "", nil); err == nil || !strings.Contains(err.Error(), "deleting") {
		t.Fatalf("delete error = %v", err)
	}
}
