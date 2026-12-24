package repomgmt

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestValidateSpec(t *testing.T) {
	ok := Spec{Name: "my-project_1.0", Description: "fine", License: "MIT"}
	if err := ValidateSpec(ok); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	cases := map[string]Spec{
		"empty name":       {Name: "", License: "MIT"},
		"dot name":         {Name: "..", License: "MIT"},
		"slash in name":    {Name: "a/b", License: "MIT"},
		"long description": {Name: "a", License: "MIT", Description: strings.Repeat("x", MaxDescriptionLength+1)},
		"non-free license": {Name: "a", License: "CC-BY-NC-4.0"},
		"no license":       {Name: "a", License: ""},
		"unknown license":  {Name: "a", License: "Proprietary"},
	}
	for name, spec := range cases {
		if err := ValidateSpec(spec); err == nil {
			t.Errorf("%s: expected rejection", name)
		}
	}
}

func testForge(baseURL string) *restForge {
	f := NewGitHub("test-token").(*restForge)
	f.baseURL = baseURL
	return f
}

func TestGitHubCreateSendsLicenseTemplateAndParsesOwner(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/user/repos" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("authorization = %q", got)
		}
		var body map[string]interface{}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		if body["license_template"] != "mit" || body["private"] != false {
			t.Errorf("body = %v", body)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"name":"my-project","owner":{"login":"gitgost-svc"}}`))
	}))
	defer srv.Close()

	owner, repo, err := testForge(srv.URL).Create(context.Background(), Spec{Name: "my-project", Description: "d", License: "MIT"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if owner != "gitgost-svc" || repo != "my-project" {
		t.Fatalf("got %s/%s", owner, repo)
	}
}

func TestGitHubCreateMapsExistingName(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"Repository creation failed.","errors":[{"message":"name already exists on this account"}]}`))
	}))
	defer srv.Close()

	_, _, err := testForge(srv.URL).Create(context.Background(), Spec{Name: "dup", License: "MIT"})
	if err != ErrRepoExists {
		t.Fatalf("err = %v, want ErrRepoExists", err)
	}
}

func TestGitHubUpdateAndDelete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/gitgost-svc/old":
			var body map[string]interface{}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			if body["name"] != "new" || body["description"] != "updated" {
				t.Errorf("patch body = %v", body)
			}
			_, _ = w.Write([]byte(`{"name":"new","owner":{"login":"gitgost-svc"}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/gitgost-svc/new":
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer srv.Close()

	f := testForge(srv.URL)
	newName := "new"
	desc := "updated"
	got, err := f.Update(context.Background(), "gitgost-svc", "old", Patch{Name: &newName, Description: &desc})
	if err != nil || got != "new" {
		t.Fatalf("update = %q, %v", got, err)
	}
	if err := f.Delete(context.Background(), "gitgost-svc", "new"); err != nil {
		t.Fatalf("delete: %v", err)
	}
}

func TestForgeWithoutTokenIsNotConfigured(t *testing.T) {
	f := NewCodeberg("")
	if _, _, err := f.Create(context.Background(), Spec{Name: "a", License: "MIT"}); err != ErrNotConfigured {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}
