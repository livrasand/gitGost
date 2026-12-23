package provider

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Ref struct {
	Ref string
	SHA string
}

// AnonymousEditor is implemented by providers that support editing anonymous
// issues and comments. Callers must verify ownership before invoking it.
// tokenOverride, when non-empty, is a GitHub token supplied by the client and
// is ignored by providers that use server-side credentials.
type AnonymousEditor interface {
	EditAnonymousIssue(owner, repo string, number int, title, body, tokenOverride string) error
	EditAnonymousComment(owner, repo string, number int, commentID int64, expectedHash, body, tokenOverride string) error
}

type RepoPolicy struct {
	DenyAll          bool
	Navigation       bool
	Issues           bool
	Comments         bool
	PullRequests     bool
	IssueLimit       int
	CommentLimit     int
	PullRequestLimit int
}

func (p *RepoPolicy) Allows(action string) bool {
	if p == nil || p.DenyAll {
		return false
	}
	switch action {
	case "navigation":
		return p.Navigation
	case "issues":
		return p.Issues
	case "comments":
		return p.Comments
	case "pull_requests":
		return p.PullRequests
	default:
		return true
	}
}

func ParseRepoPolicy(raw []byte) *RepoPolicy {
	p := &RepoPolicy{
		Navigation:   true,
		Issues:       true,
		Comments:     true,
		PullRequests: true,
	}
	var root map[string]any
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return p
	}

	getBool := func(keys ...string) (bool, bool) {
		for _, key := range keys {
			if v, ok := root[key]; ok {
				switch b := v.(type) {
				case bool:
					return b, true
				case string:
					s := strings.ToLower(strings.TrimSpace(b))
					if s == "true" || s == "yes" || s == "allow" {
						return true, true
					}
					if s == "false" || s == "no" || s == "deny" {
						return false, true
					}
				}
			}
		}
		return false, false
	}
	getInt := func(keys ...string) int {
		for _, key := range keys {
			if v, ok := root[key]; ok {
				switch n := v.(type) {
				case int:
					return n
				case string:
					var parsed int
					if _, err := fmt.Sscanf(n, "%d", &parsed); err == nil {
						return parsed
					}
				}
			}
		}
		return 0
	}

	if b, ok := getBool("DENY_ALL", "deny_all"); ok {
		p.DenyAll = b
	}
	if p.DenyAll {
		p.Navigation = false
		p.Issues = false
		p.Comments = false
		p.PullRequests = false
	}
	if b, ok := getBool("navigation", "NAVIGATION", "browse", "BROWSE"); ok {
		p.Navigation = b
	}
	if b, ok := getBool("issues", "ISSUES", "allow_issues"); ok {
		p.Issues = b
	}
	if b, ok := getBool("comments", "COMMENTS", "allow_comments"); ok {
		p.Comments = b
	}
	if b, ok := getBool("pull_requests", "PULL_REQUESTS", "pull-requests", "allow_pull_requests"); ok {
		p.PullRequests = b
	}

	if limits, ok := root["limits"].(map[string]any); ok {
		p.IssueLimit = limitValue(limits, "issues", "issues_per_hour", "ISSUES_PER_HOUR")
		p.CommentLimit = limitValue(limits, "comments", "comments_per_hour", "COMMENTS_PER_HOUR")
		p.PullRequestLimit = limitValue(limits, "pull_requests", "pull_requests_per_hour", "PULL_REQUESTS_PER_HOUR")
	}
	p.IssueLimit = firstPositive(p.IssueLimit, getInt("issue_limit", "ISSUE_LIMIT", "issues_per_hour", "ISSUES_PER_HOUR"))
	p.CommentLimit = firstPositive(p.CommentLimit, getInt("comment_limit", "COMMENT_LIMIT", "comments_per_hour", "COMMENTS_PER_HOUR"))
	p.PullRequestLimit = firstPositive(p.PullRequestLimit, getInt("pull_request_limit", "PULL_REQUEST_LIMIT", "pull_requests_per_hour", "PULL_REQUESTS_PER_HOUR"))
	return p
}

func limitValue(limits map[string]any, keys ...string) int {
	for _, key := range keys {
		switch n := limits[key].(type) {
		case int:
			return n
		case string:
			var parsed int
			if _, err := fmt.Sscanf(n, "%d", &parsed); err == nil {
				return parsed
			}
		}
	}
	return 0
}

func firstPositive(values ...int) int {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

type MRStatus struct {
	State     string  `json:"state"`
	Title     string  `json:"title"`
	Number    int     `json:"number"`
	Comments  int     `json:"comments"`
	UpdatedAt string  `json:"updated_at"`
	ETag      string  `json:"etag,omitempty"`
	Events    []Event `json:"events"`
}

type Event struct {
	ID          string `json:"id,omitempty"`
	Type        string `json:"type"`
	Author      string `json:"author"`
	Body        string `json:"body,omitempty"`
	CreatedAt   string `json:"created_at"`
	Label       string `json:"label,omitempty"`
	StateReason string `json:"state_reason,omitempty"`
	CommitSHA   string `json:"commit_sha,omitempty"`
	ReviewState string `json:"review_state,omitempty"`
	Target      string `json:"target,omitempty"`
	TargetURL   string `json:"target_url,omitempty"`
	Summary     string `json:"summary,omitempty"`
}

func (e *Event) Summarize() {
	if e.Summary != "" {
		return
	}
	who := e.Author
	if who == "" {
		who = "someone"
	}
	switch e.Type {
	case "commented":
		e.Summary = who + " commented"
	case "committed":
		e.Summary = who + " pushed a commit"
	case "reviewed":
		switch e.ReviewState {
		case "approved":
			e.Summary = who + " approved the changes"
		case "changes_requested":
			e.Summary = who + " requested changes"
		default:
			e.Summary = who + " reviewed the code"
		}
	case "line-commented":
		e.Summary = who + " commented on a diff line"
	case "cross-referenced":
		if e.Target != "" {
			e.Summary = who + " referenced from " + e.Target
		} else {
			e.Summary = who + " added a cross-reference"
		}
	case "labeled":
		e.Summary = who + " added the label " + e.Label
	case "unlabeled":
		e.Summary = who + " removed the label " + e.Label
	case "closed":
		if e.StateReason == "completed" || e.StateReason == "" {
			e.Summary = who + " closed as completed"
		} else {
			e.Summary = who + " closed (" + e.StateReason + ")"
		}
	case "reopened":
		e.Summary = who + " reopened"
	case "merged":
		e.Summary = who + " merged"
	case "assigned":
		e.Summary = who + " was assigned"
	case "unassigned":
		e.Summary = who + " was unassigned"
	case "review_requested":
		e.Summary = who + " requested a review"
	case "review_request_removed":
		e.Summary = who + " removed the review request"
	case "milestoned":
		e.Summary = who + " added to the milestone " + e.Target
	case "demilestoned":
		e.Summary = who + " removed from the milestone " + e.Target
	case "head_ref_force_pushed":
		e.Summary = who + " force-pushed to the source branch"
	case "base_ref_force_pushed":
		e.Summary = who + " force-pushed to the base branch"
	case "head_ref_deleted":
		e.Summary = who + " deleted the source branch"
	case "head_ref_restored":
		e.Summary = who + " restored the source branch"
	case "converted_to_draft":
		e.Summary = who + " converted to draft"
	case "ready_for_review":
		e.Summary = who + " marked ready for review"
	case "auto_merge_enabled":
		e.Summary = who + " enabled auto-merge"
	case "auto_merge_disabled":
		e.Summary = who + " disabled auto-merge"
	case "connected":
		e.Summary = who + " linked with " + e.Target
	case "referenced":
		e.Summary = who + " referenced this change from a commit"
	case "opened", "system":
		e.Summary = who + " updated the state"
	default:
		e.Summary = who + ": " + e.Type
	}
}

func SortEvents(events []Event) {
	sort.SliceStable(events, func(i, j int) bool {
		ti, erri := time.Parse(time.RFC3339, events[i].CreatedAt)
		tj, errj := time.Parse(time.RFC3339, events[j].CreatedAt)
		if erri != nil || errj != nil {
			return false
		}
		return ti.Before(tj)
	})
}

type Provider interface {
	ForkRepo(owner, repo string) (forkOwner string, err error)
	CreateMR(owner, repo, branch, forkOwner, commitMessage string) (url string, err error)
	GetRefs(owner, repo string) ([]Ref, error)
	GetExistingMR(owner, repo, forkOwner, branchName string) (mrURL string, branchExists bool, err error)
	CloseMRByURL(mrURL string) error
	GetRepoPolicy(owner, repo string) (*RepoPolicy, error)
	IsRepoVerified(owner, repo string) bool
	CloneURL(owner, repo string) string
	PushURL(forkOwner, repo string) string
	TokenEnvVar() string
	Name() string
	CreateAnonymousIssue(owner, repo, title, body string, labels []string) (string, int, error)
	CreateAnonymousComment(owner, repo string, number int, body string) (string, error)
	CreateAnonymousPRComment(owner, repo string, number int, body string) (string, error)
	CreateAnonymousDiscussionComment(owner, repo string, number int, body string) (string, error)
	GetMRStatus(owner, repo string, number int) (*MRStatus, error)
	CloseAnonymousIssue(owner, repo string, number int, reason string, duplicateOf int) error
	DeleteAnonymousIssue(owner, repo string, number int) error
	DeleteAnonymousComment(owner, repo string, number int, commentURL string, expectedHash string) error
}
