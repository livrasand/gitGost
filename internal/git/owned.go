package git

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"
)

const zeroSHA = "0000000000000000000000000000000000000000"

// RemoteBranch is a branch advertised by a forge.
type RemoteBranch struct {
	Name string
	Hash string
}

// OwnedPushResult describes a push prepared for a repository gitGost owns.
type OwnedPushResult struct {
	NewHead string            // anonymized head to push
	Added   map[string]string // original SHA -> anonymized SHA for commits rewritten by this push
}

func serviceAuth(token string) *http.BasicAuth {
	return &http.BasicAuth{Username: "x-access-token", Password: token}
}

// ListRemoteBranches returns the branches advertised by cloneURL. An empty
// repository returns no branches and no error.
func ListRemoteBranches(cloneURL, token string) ([]RemoteBranch, error) {
	rem := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{cloneURL}})
	refs, err := rem.List(&git.ListOptions{Auth: serviceAuth(token)})
	if err != nil {
		if err == transport.ErrEmptyRemoteRepository {
			return nil, nil
		}
		return nil, err
	}
	var out []RemoteBranch
	for _, ref := range refs {
		if ref.Name().IsBranch() {
			out = append(out, RemoteBranch{Name: ref.Name().String(), Hash: ref.Hash().String()})
		}
	}
	return out, nil
}

// isDescendant reports whether ancestor is reachable from descendant (inclusive).
func isDescendant(r *git.Repository, descendant, ancestor plumbing.Hash) (bool, error) {
	iter, err := r.Log(&git.LogOptions{From: descendant})
	if err != nil {
		return false, err
	}
	defer iter.Close()
	found := false
	err = iter.ForEach(func(c *object.Commit) error {
		if c.Hash == ancestor {
			found = true
			return errStopIteration
		}
		return nil
	})
	if err != nil && err != errStopIteration {
		return false, err
	}
	return found, nil
}

var errStopIteration = fmt.Errorf("stop iteration")

// PrepareOwnedPush unpacks a push for a repository gitGost owns, clones the
// current remote branch as the base, and rewrites the pushed commits onto that
// base. seed maps original commit SHAs that were already published to their
// anonymized SHAs, so a rewritten history still extends the remote branch.
//
// It returns an error when the push is not a fast-forward of the remote branch
// or when it does not target a branch.
func PrepareOwnedPush(tempDir string, body []byte, cloneURL, token string, seed map[string]string) (OwnedPushResult, string, error) {
	var empty OwnedPushResult
	if len(body) == 0 {
		return empty, "", fmt.Errorf("empty push")
	}
	packfile, ru, _, _, err := ExtractPackfile(body)
	if err != nil {
		return empty, "", fmt.Errorf("failed to read push: %v", err)
	}
	if ru == nil {
		return empty, "", fmt.Errorf("no ref update found in request")
	}
	// The ref line carries capabilities after a NUL byte; keep only the name.
	ru.Ref = strings.TrimSpace(strings.SplitN(ru.Ref, "\x00", 2)[0])
	if !strings.HasPrefix(ru.Ref, "refs/heads/") {
		return empty, "", fmt.Errorf("only branches can be pushed")
	}
	if ru.NewSHA == zeroSHA {
		return empty, "", fmt.Errorf("deleting branches is not supported")
	}

	r, err := git.PlainInit(tempDir, false)
	if err != nil {
		return empty, "", fmt.Errorf("failed to init workspace: %v", err)
	}
	if _, err := r.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{cloneURL}}); err != nil {
		return empty, "", fmt.Errorf("failed to configure remote: %v", err)
	}

	branches, err := ListRemoteBranches(cloneURL, token)
	if err != nil {
		return empty, "", fmt.Errorf("failed to read remote branches: %v", err)
	}
	var baseHash plumbing.Hash
	for _, b := range branches {
		if b.Name == ru.Ref {
			baseHash = plumbing.NewHash(b.Hash)
		}
	}
	if len(branches) > 0 {
		err = r.Fetch(&git.FetchOptions{
			RemoteName: "origin",
			RefSpecs:   []config.RefSpec{"+refs/heads/*:refs/remotes/origin/*"},
			Auth:       serviceAuth(token),
			Tags:       git.NoTags,
		})
		if err != nil && err != git.NoErrAlreadyUpToDate {
			return empty, "", fmt.Errorf("failed to fetch remote: %v", err)
		}
	}

	packDir := tempDir + "/.git/objects/pack"
	if err := os.MkdirAll(packDir, 0755); err != nil {
		return empty, "", fmt.Errorf("failed to create pack dir: %v", err)
	}
	cmd := exec.Command("git", "index-pack", "-v", "--stdin", "--fix-thin")
	cmd.Dir = packDir
	cmd.Stdin = bytes.NewReader(packfile)
	if out, err := cmd.CombinedOutput(); err != nil {
		return empty, "", fmt.Errorf("failed to index pack: %v: %s", err, string(out))
	}

	r, err = git.PlainOpen(tempDir)
	if err != nil {
		return empty, "", fmt.Errorf("failed to open workspace: %v", err)
	}
	targetCommit, err := r.CommitObject(plumbing.NewHash(ru.NewSHA))
	if err != nil {
		return empty, "", fmt.Errorf("pushed commit not found: %v", err)
	}

	baseCommits := make(map[plumbing.Hash]bool)
	if !baseHash.IsZero() {
		iter, err := r.Log(&git.LogOptions{From: baseHash})
		if err != nil {
			return empty, "", fmt.Errorf("failed to read base history: %v", err)
		}
		err = iter.ForEach(func(c *object.Commit) error {
			baseCommits[c.Hash] = true
			return nil
		})
		iter.Close()
		if err != nil {
			return empty, "", fmt.Errorf("failed to read base history: %v", err)
		}
	}

	commitMap := make(map[plumbing.Hash]plumbing.Hash, len(seed))
	seeded := make(map[string]bool, len(seed))
	for orig, anon := range seed {
		commitMap[plumbing.NewHash(orig)] = plumbing.NewHash(anon)
		seeded[orig] = true
	}

	newHash, err := rewriteCommit(r, targetCommit, commitMap, baseCommits)
	if err != nil {
		return empty, "", fmt.Errorf("failed to anonymize commits: %v", err)
	}

	if !baseHash.IsZero() {
		ok, err := isDescendant(r, newHash, baseHash)
		if err != nil {
			return empty, "", fmt.Errorf("failed to check history: %v", err)
		}
		if !ok {
			return empty, "", fmt.Errorf("rejected: not a fast-forward of %s; pull the latest changes and push again", strings.TrimPrefix(ru.Ref, "refs/heads/"))
		}
	}

	added := make(map[string]string)
	for orig, anon := range commitMap {
		if !seeded[orig.String()] {
			added[orig.String()] = anon.String()
		}
	}

	if err := r.Storer.SetReference(plumbing.NewHashReference(plumbing.HEAD, newHash)); err != nil {
		return empty, "", fmt.Errorf("failed to set HEAD: %v", err)
	}
	return OwnedPushResult{NewHead: newHash.String(), Added: added}, ru.Ref, nil
}

// PushOwnedBranch pushes the prepared head to refName on the remote. The push
// never forces: the forge rejects anything that is not a fast-forward.
func PushOwnedBranch(tempDir, refName, token string) error {
	r, err := git.PlainOpen(tempDir)
	if err != nil {
		return err
	}
	err = r.Push(&git.PushOptions{
		RemoteName: "origin",
		RefSpecs:   []config.RefSpec{config.RefSpec("HEAD:" + refName)},
		Auth:       serviceAuth(token),
		Force:      false,
	})
	if err != nil && err != git.NoErrAlreadyUpToDate {
		return fmt.Errorf("push rejected: %v", err)
	}
	return nil
}
