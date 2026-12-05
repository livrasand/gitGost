package http

import (
	"fmt"
	"testing"
	"time"

	"github.com/livrasand/gitGost/internal/config"
)

func TestCommentBudgetRespectsAllDimensions(t *testing.T) {
	resetBotDetectionForTest()
	setWriteBudgets(&config.Config{
		WriteInstanceCommentLimit:  500,
		WriteInstanceCommentWindow: time.Hour,
	})
	now := time.Now()
	cfg := commentWriteConfig(config.Load())

	for i := 0; i < 5; i++ {
		if _, ok := reserveWriteBudget("comment-test-all", "192.0.2.10", "owner/repo", now.Add(time.Duration(i)*time.Second), cfg, 0); !ok {
			t.Fatalf("request %d unexpectedly exceeded budget", i+1)
		}
	}
	if _, ok := reserveWriteBudget("comment-test-all", "192.0.2.10", "owner/repo", now.Add(6*time.Second), cfg, 0); ok {
		t.Fatal("per-IP burst budget did not reject the sixth comment")
	}
}

func TestRepositoryBudgetIsSharedAcrossIPs(t *testing.T) {
	resetBotDetectionForTest()
	setWriteBudgets(&config.Config{
		WriteInstanceIssueLimit:  100,
		WriteInstanceIssueWindow: time.Hour,
	})
	cfg := issueWriteConfig(config.Load())
	now := time.Now()
	for i := 0; i < 10; i++ {
		ip := fmt.Sprintf("192.0.2.%d", i+1)
		if _, ok := reserveWriteBudget("issue-test-repo", ip, "owner/shared", now.Add(time.Duration(i)*time.Second), cfg, 0); !ok {
			t.Fatalf("request %d unexpectedly exceeded repository budget", i+1)
		}
	}
	if _, ok := reserveWriteBudget("issue-test-repo", "192.0.2.3", "owner/shared", now.Add(11*time.Second), cfg, 0); ok {
		t.Fatal("repository-wide issue budget did not reject the eleventh issue")
	}
}

func TestMaintainerLimitIsMoreRestrictive(t *testing.T) {
	resetBotDetectionForTest()
	cfg := commentWriteConfig(config.Load())
	now := time.Now()
	if _, ok := reserveWriteBudget("comment-test-maintainer", "192.0.2.20", "owner/repo", now, cfg, 3); !ok {
		t.Fatal("first comment unexpectedly exceeded maintainer budget")
	}
	if _, ok := reserveWriteBudget("comment-test-maintainer", "192.0.2.20", "owner/repo", now.Add(time.Second), cfg, 3); !ok {
		t.Fatal("second comment unexpectedly exceeded maintainer budget")
	}
	if _, ok := reserveWriteBudget("comment-test-maintainer", "192.0.2.20", "owner/repo", now.Add(2*time.Second), cfg, 3); !ok {
		t.Fatal("third comment unexpectedly exceeded maintainer budget")
	}
	if _, ok := reserveWriteBudget("comment-test-maintainer", "192.0.2.20", "owner/repo", now.Add(3*time.Second), cfg, 3); ok {
		t.Fatal("maintainer repository limit was not enforced")
	}
}
