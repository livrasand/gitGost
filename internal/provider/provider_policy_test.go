package provider

import "testing"

func TestParseRepoPolicyGranularPermissions(t *testing.T) {
	policy := ParseRepoPolicy([]byte(`
navigation: true
issues: false
comments: true
pull_requests: false
limits:
  issues_per_hour: 10
  comments_per_hour: 20
  pull_requests_per_hour: 5
`))

	if policy.Navigation != true {
		t.Fatal("expected navigation to be allowed")
	}
	if policy.Issues {
		t.Fatal("expected issues to be denied")
	}
	if !policy.Comments {
		t.Fatal("expected comments to be allowed")
	}
	if policy.PullRequests {
		t.Fatal("expected pull requests to be denied")
	}
	if policy.IssueLimit != 10 || policy.CommentLimit != 20 || policy.PullRequestLimit != 5 {
		t.Fatalf("unexpected limits: %+v", policy)
	}
}

func TestParseRepoPolicyDenyAll(t *testing.T) {
	policy := ParseRepoPolicy([]byte("DENY_ALL: true\n"))
	if !policy.DenyAll || policy.Navigation || policy.Issues || policy.Comments || policy.PullRequests {
		t.Fatalf("DenyAll did not disable every contribution type: %+v", policy)
	}
}

func TestParseRepoPolicyDefaultsAllow(t *testing.T) {
	policy := ParseRepoPolicy(nil)
	if !policy.Navigation || !policy.Issues || !policy.Comments || !policy.PullRequests {
		t.Fatalf("missing policy should allow every contribution type: %+v", policy)
	}
}

func TestRepoPolicyAllowsEachAction(t *testing.T) {
	policy := ParseRepoPolicy([]byte(`
navigation: false
issues: true
comments: false
pull_requests: true
`))

	if policy.Allows("navigation") {
		t.Fatal("navigation should be denied")
	}
	if !policy.Allows("issues") {
		t.Fatal("issues should be allowed")
	}
	if policy.Allows("comments") {
		t.Fatal("comments should be denied")
	}
	if !policy.Allows("pull_requests") {
		t.Fatal("pull requests should be allowed")
	}
}
