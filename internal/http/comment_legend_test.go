package http

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/livrasand/gitGost/internal/github"
)

func TestFormatCommentLegend(t *testing.T) {
	hash := "f18f58f722ae12b8"
	reportURL := "https://gitgost.livrasand.com/v1/moderation/report?hash=" + hash
	got := formatCommentLegend(hash, 1, reportURL, false)

	expectedHeader := fmt.Sprintf("\n\n---\ngoster-%s[^1] · lucky-walrus · karma (1) · [report](%s)\n\n", hash, reportURL)
	if !strings.HasPrefix(got, expectedHeader) {
		t.Fatalf("formatCommentLegend prefix mismatch:\ngot:  %q\nwant prefix: %q", got, expectedHeader)
	}
	if !strings.HasSuffix(got, github.CommentFootnote()) {
		t.Fatalf("formatCommentLegend missing CommentFootnote:\ngot: %q", got)
	}

	opGot := formatCommentLegend(hash, 1, reportURL, true)
	if !strings.Contains(opGot, "goster-"+hash+"[^1] · lucky-walrus · OP · karma (1)") {
		t.Fatalf("OP legend missing OP mark: %q", opGot)
	}

	re := regexp.MustCompile(fmt.Sprintf(`(?m)goster-%s(\[\^1\])?(?: · (.+?))? · karma \(\d+\) · \[report\]\(([^)]+)\)`, regexp.QuoteMeta(hash)))
	updated := re.ReplaceAllStringFunc(got, func(m string) string {
		sub := re.FindStringSubmatch(m)
		mid := ""
		if sub[2] != "" {
			mid = " · " + sub[2]
		}
		return fmt.Sprintf("goster-%s%s%s · karma (0) · [report](%s)", hash, sub[1], mid, sub[3])
	})
	if !strings.Contains(updated, "[^1] · lucky-walrus · karma (0)") {
		t.Fatalf("expected footnote ref and alias preserved with karma 0, got: %q", updated)
	}
	if !strings.Contains(updated, github.CommentFootnote()) {
		t.Fatalf("expected CommentFootnote to be preserved after karma update, got: %q", updated)
	}
}

func TestGosterAlias(t *testing.T) {
	if got := gosterAlias("f18f58f722ae12b8"); got != "lucky-walrus" {
		t.Fatalf("gosterAlias = %q; want lucky-walrus", got)
	}
	if got := gosterAlias("0000000000000000"); got != "amber-otter" {
		t.Fatalf("gosterAlias zero = %q; want amber-otter", got)
	}
	if got := gosterAlias("zz"); got != "anon-zz" {
		t.Fatalf("gosterAlias short = %q; want anon-zz", got)
	}
}

func TestThreadAuthorStore(t *testing.T) {
	old := dbClient
	dbClient = nil
	defer func() { dbClient = old }()

	ctx := context.Background()
	storeThreadAuthor(ctx, "issue", "Owner", "Repo", 42, "abc123")
	if !isThreadAuthor(ctx, "issue", "owner", "repo", 42, "abc123") {
		t.Fatal("expected stored hash to be thread author")
	}
	if isThreadAuthor(ctx, "issue", "owner", "repo", 42, "other") {
		t.Fatal("other hash must not be thread author")
	}
	if isThreadAuthor(ctx, "pr", "owner", "repo", 42, "abc123") {
		t.Fatal("author must be scoped by kind")
	}
	if isThreadAuthor(ctx, "issue", "owner", "repo", 43, "abc123") {
		t.Fatal("author must be scoped by number")
	}
}
