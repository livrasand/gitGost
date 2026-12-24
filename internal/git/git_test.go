package git

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	goGit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
)

func TestPushToGitHub_NoToken(t *testing.T) {
	originalToken := os.Getenv("GITHUB_TOKEN")
	defer os.Setenv("GITHUB_TOKEN", originalToken)

	os.Unsetenv("GITHUB_TOKEN")

	_, err := PushToGitHub("owner", "repo", "/tmp/nonexistent", "forkowner", "", "", "", "")
	if err == nil {
		t.Error("Expected error when GITHUB_TOKEN is not set")
	}
	if err.Error() != "GITHUB_TOKEN not set" {
		t.Errorf("Expected 'GITHUB_TOKEN not set', got '%s'", err.Error())
	}
}

func TestReceivePack(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("GITHUB_TOKEN", "")

	// An empty request has nothing to push: a no-op, not an error.
	if _, _, _, _, err := ReceivePack(tempDir, []byte{}, "owner", "repo", "", "", ""); err != nil {
		t.Fatalf("empty body should be a no-op, got %v", err)
	}

	// A real push without a token is refused before anything is fetched.
	_, _, _, _, err := ReceivePack(tempDir, receivePackTestBody(t), "owner", "repo", "", "", "")
	if err == nil || err.Error() != "GITHUB_TOKEN not set" {
		t.Fatalf("err = %v, want GITHUB_TOKEN not set", err)
	}
}

// receivePackTestBody builds a valid receive-pack request for one empty commit.
func receivePackTestBody(t *testing.T) []byte {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	run := func(stdin string, args ...string) []byte {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.invalid"}, args...)...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	run("", "init", "-b", "main")
	run("", "commit", "--allow-empty", "-m", "test")
	sha := strings.TrimSpace(string(run("", "rev-parse", "HEAD")))
	pack := run(sha+"\n", "pack-objects", "--revs", "--stdout")

	line := fmt.Sprintf("0000000000000000000000000000000000000000 %s refs/heads/main\x00report-status\n", sha)
	var buf bytes.Buffer
	buf.WriteString(fmt.Sprintf("%04x%s", len(line)+4, line))
	buf.WriteString("0000")
	buf.Write(pack)
	return buf.Bytes()
}

func TestSquashCommits_NoRepo(t *testing.T) {
	_, err := SquashCommits("/tmp/nonexistent")
	if err == nil {
		t.Error("Expected error when directory doesn't exist")
	}
}

func TestRewriteCommits(t *testing.T) {
	err := RewriteCommits("/tmp/nonexistent")
	if err != nil {
		t.Errorf("RewriteCommits should not error (it's a stub): %v", err)
	}
}

func TestAnonymizeCommits_UsesLocalHEADBranch(t *testing.T) {
	storer := memory.NewStorage()
	repo, err := goGit.Init(storer, nil)
	if err != nil {
		t.Fatal(err)
	}

	signature := object.Signature{Name: "author", Email: "author@example.com"}
	base := &object.Commit{Author: signature, Committer: signature, Message: "base"}
	baseObject := storer.NewEncodedObject()
	if err := base.Encode(baseObject); err != nil {
		t.Fatal(err)
	}
	baseHash, err := storer.SetEncodedObject(baseObject)
	if err != nil {
		t.Fatal(err)
	}

	child := &object.Commit{Author: signature, Committer: signature, Message: "child", ParentHashes: []plumbing.Hash{baseHash}}
	childObject := storer.NewEncodedObject()
	if err := child.Encode(childObject); err != nil {
		t.Fatal(err)
	}
	childHash, err := storer.SetEncodedObject(childObject)
	if err != nil {
		t.Fatal(err)
	}

	if err := storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName("refs/heads/develop"), baseHash)); err != nil {
		t.Fatal(err)
	}
	if err := storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.ReferenceName("refs/heads/develop"))); err != nil {
		t.Fatal(err)
	}

	newHash, err := AnonymizeCommits(repo, childHash.String())
	if err != nil {
		t.Fatal(err)
	}
	if newHash == childHash.String() {
		t.Fatal("expected child commit to be anonymized")
	}

	anonymized, err := repo.CommitObject(plumbing.NewHash(newHash))
	if err != nil {
		t.Fatal(err)
	}
	if len(anonymized.ParentHashes) != 1 || anonymized.ParentHashes[0] != baseHash {
		t.Fatalf("expected base commit to remain unchanged, got parents %v", anonymized.ParentHashes)
	}
}
