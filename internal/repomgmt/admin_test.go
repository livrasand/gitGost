package repomgmt

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newFakeForge(t *testing.T, name string, handler http.HandlerFunc) (*restForge, func()) {
	t.Helper()
	srv := httptest.NewServer(handler)
	return &restForge{
		name:       name,
		baseURL:    srv.URL,
		webBase:    srv.URL,
		token:      "service-token",
		authPrefix: "Bearer ",
		client:     srv.Client(),
	}, srv.Close
}

func TestListIssuesSkipsPullRequests(t *testing.T) {
	f, done := newFakeForge(t, "github", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/issues" || r.URL.Query().Get("state") != "open" {
			t.Errorf("unexpected request %s", r.URL.String())
		}
		io.WriteString(w, `[
		  {"number":1,"title":"bug","body":"b","state":"open","html_url":"u1"},
		  {"number":2,"title":"pr","body":"","state":"open","html_url":"u2","pull_request":{"url":"x"}}
		]`)
	})
	defer done()
	issues, err := f.ListIssues(context.Background(), "o", "r", "open")
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 || issues[0].Number != 1 || issues[0].Title != "bug" {
		t.Fatalf("issues = %+v", issues)
	}
}

func TestMergeUsesForgeSpecificRequest(t *testing.T) {
	var gotMethod, gotPath string
	f, done := newFakeForge(t, "github", func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.WriteHeader(http.StatusOK)
	})
	defer done()
	if err := f.MergePull(context.Background(), "o", "r", 7); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPut || gotPath != "/repos/o/r/pulls/7/merge" {
		t.Fatalf("github merge = %s %s", gotMethod, gotPath)
	}

	c, doneC := newFakeForge(t, "codeberg", func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		w.WriteHeader(http.StatusOK)
	})
	defer doneC()
	if err := c.MergePull(context.Background(), "o", "r", 7); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("codeberg merge method = %s", gotMethod)
	}
}

func TestMergeConflictMapsToNotMergeable(t *testing.T) {
	f, done := newFakeForge(t, "codeberg", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
	})
	defer done()
	if err := f.MergePull(context.Background(), "o", "r", 3); !errors.Is(err, ErrNotMergeable) {
		t.Fatalf("err = %v, want ErrNotMergeable", err)
	}
}

func TestMissingIssueMapsToNotFound(t *testing.T) {
	f, done := newFakeForge(t, "github", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	defer done()
	if _, err := f.GetIssue(context.Background(), "o", "r", 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestAdminRequiresToken(t *testing.T) {
	f := &restForge{name: "github", baseURL: "http://127.0.0.1:1", client: http.DefaultClient}
	if err := f.SetIssueState(context.Background(), "o", "r", 1, "closed"); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}
