package http

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/livrasand/gitGost/internal/github"
)

func TestFormatCommentLegend(t *testing.T) {
	hash := "f18f58f722ae12b8"
	reportURL := "https://gitgost.livrasand.com/v1/moderation/report?hash=" + hash
	got := formatCommentLegend(hash, 1, reportURL)

	expectedHeader := fmt.Sprintf("\n\n---\ngoster-%s · karma (1) · [report](%s)\n\n", hash, reportURL)
	if !strings.HasPrefix(got, expectedHeader) {
		t.Fatalf("formatCommentLegend prefix mismatch:\ngot:  %q\nwant prefix: %q", got, expectedHeader)
	}
	if !strings.HasSuffix(got, github.AnonNoticeBody()) {
		t.Fatalf("formatCommentLegend missing AnonNoticeBody:\ngot: %q", got)
	}

	// Ensure the karma update regex matches the karma line and keeps AnonNoticeBody intact.
	re := regexp.MustCompile(fmt.Sprintf(`(?m)goster-%s · karma \(\d+\) · \[report\]\(([^)]+)\)`, regexp.QuoteMeta(hash)))
	updated := re.ReplaceAllString(got, fmt.Sprintf("goster-%s · karma (0) · [report](%s)", hash, reportURL))
	if !strings.Contains(updated, "karma (0)") {
		t.Fatalf("expected karma to be updated to 0, got: %q", updated)
	}
	if !strings.Contains(updated, github.AnonNoticeBody()) {
		t.Fatalf("expected AnonNoticeBody to be preserved after karma update, got: %q", updated)
	}
}
