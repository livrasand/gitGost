package http

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/livrasand/gitGost/internal/github"
	"github.com/livrasand/gitGost/internal/provider"
	cbprovider "github.com/livrasand/gitGost/internal/provider/codeberg"
	gtprovider "github.com/livrasand/gitGost/internal/provider/gitea"
	ghprovider "github.com/livrasand/gitGost/internal/provider/github"
	glprovider "github.com/livrasand/gitGost/internal/provider/gitlab"
)

func TestFormatCommentLegend(t *testing.T) {
	hash := "f18f58f722ae12b8"
	reportURL := "https://gitgost.livrasand.com/v1/moderation/report?hash=" + hash
	got := formatCommentLegend(hash, 1, reportURL, false, gosterAvatarURL(hash))

	for _, want := range []string{
		"\n\n---\n",
		"[<img src=\"" + gosterAvatarURL(hash) + "\"",
		"**lucky-walrus**",
		"karma **1**",
		"[Report](" + reportURL + ")",
		github.CommentFootnote(),
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("formatCommentLegend missing %q:\ngot: %q", want, got)
		}
	}

	opGot := formatCommentLegend(hash, 1, reportURL, true, gosterAvatarURL(hash))
	if !strings.Contains(opGot, "**lucky-walrus · OP**") {
		t.Fatalf("OP legend missing OP mark: %q", opGot)
	}

	re := regexp.MustCompile(`karma \*\*(\d+)\*\*`)
	updated := re.ReplaceAllString(got, "karma **0**")
	if !strings.Contains(updated, "`goster-"+hash+"`[^1] · **lucky-walrus** · karma **0**") {
		t.Fatalf("expected identity preserved with karma 0, got: %q", updated)
	}
	if !strings.Contains(updated, github.CommentFootnote()) {
		t.Fatalf("expected CommentFootnote to be preserved after karma update, got: %q", updated)
	}
}

func TestCommentAvatarURL(t *testing.T) {
	hash := "f18f58f722ae12b8"
	for _, prov := range []provider.Provider{ghprovider.New(), glprovider.New(), gtprovider.New()} {
		if got := commentAvatarURL(hash, prov); got != gosterAvatarURL(hash) {
			t.Fatalf("avatar URL = %q; want %q", got, gosterAvatarURL(hash))
		}
	}
	if got := commentAvatarURL(hash, cbprovider.New()); got != codebergAvatarURL(hash) {
		t.Fatalf("Codeberg avatar URL = %q; want %q", got, codebergAvatarURL(hash))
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
