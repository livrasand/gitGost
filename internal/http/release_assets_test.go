package http

import (
	"errors"
	"testing"
)

func TestReleaseAssetHostAllowed(t *testing.T) {
	cases := []struct {
		provider, host string
		want           bool
	}{
		{"gh", "github.com", true},
		{"gh", "objects.githubusercontent.com", true},
		{"gh", "release-assets.githubusercontent.com", true},
		{"gh", "evil.githubusercontent.com.evil.io", false},
		{"gh", "gitlab.com", false},
		{"gl", "gitlab.com", true},
		{"cb", "codeberg.org", true},
		{"cb", "github.com", false},
	}
	for _, tc := range cases {
		if got := releaseAssetHostAllowed(tc.provider, tc.host); got != tc.want {
			t.Errorf("releaseAssetHostAllowed(%q, %q) = %v, want %v", tc.provider, tc.host, got, tc.want)
		}
	}
}

func TestResolveUpstreamURL(t *testing.T) {
	cases := []struct {
		name     string
		rawURL   string
		provider string
		wantURL  string
		wantPath string
		wantErr  error
	}{
		{
			name:     "github release asset",
			rawURL:   "https://github.com/owner/repo/releases/download/v1.0/app.apk?token=abc",
			provider: "gh",
			wantURL:  "https://github.com/owner/repo/releases/download/v1.0/app.apk?token=abc",
			wantPath: "/owner/repo/releases/download/v1.0/app.apk",
		},
		{
			name:     "gitlab encoded path",
			rawURL:   "https://gitlab.com/api/v4/projects/group%2Frepo/packages/1/package_files/2/download",
			provider: "gl",
			wantURL:  "https://gitlab.com/api/v4/projects/group%2Frepo/packages/1/package_files/2/download",
			wantPath: "/api/v4/projects/group/repo/packages/1/package_files/2/download",
		},
		{
			name:     "codeberg package file",
			rawURL:   "https://codeberg.org/api/v1/packages/o/generic/n/1.0/files/3",
			provider: "cb",
			wantURL:  "https://codeberg.org/api/v1/packages/o/generic/n/1.0/files/3",
			wantPath: "/api/v1/packages/o/generic/n/1.0/files/3",
		},
		{
			name:     "double slash path normalized",
			rawURL:   "https://github.com//evil.com/path",
			provider: "gh",
			wantURL:  "https://github.com/evil.com/path",
			wantPath: "//evil.com/path",
		},
		{
			name:     "reject http scheme",
			rawURL:   "http://github.com/owner/repo/releases/download/v1.0/app.apk",
			provider: "gh",
			wantErr:  errInvalidURL,
		},
		{
			name:     "reject userinfo",
			rawURL:   "https://github.com@evil.com/owner/repo",
			provider: "gh",
			wantErr:  errInvalidURL,
		},
		{
			name:     "reject disallowed host",
			rawURL:   "https://evil.com/owner/repo",
			provider: "gh",
			wantErr:  errURLHostNotAllowed,
		},
		{
			name:     "reject non-default port",
			rawURL:   "https://github.com:8443/owner/repo",
			provider: "gh",
			wantErr:  errURLHostNotAllowed,
		},
		{
			name:     "reject cross-provider host",
			rawURL:   "https://gitlab.com/owner/repo",
			provider: "gh",
			wantErr:  errURLHostNotAllowed,
		},
		{
			name:     "reject unsupported provider",
			rawURL:   "https://github.com/owner/repo",
			provider: "bb",
			wantErr:  errInvalidURLProvider,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotURL, gotPath, err := resolveUpstreamURL(tc.rawURL, tc.provider)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("resolveUpstreamURL(%q, %q) err = %v, want %v", tc.rawURL, tc.provider, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveUpstreamURL(%q, %q) unexpected err: %v", tc.rawURL, tc.provider, err)
			}
			if gotURL != tc.wantURL || gotPath != tc.wantPath {
				t.Fatalf("resolveUpstreamURL(%q, %q) = (%q, %q), want (%q, %q)", tc.rawURL, tc.provider, gotURL, gotPath, tc.wantURL, tc.wantPath)
			}
		})
	}
}
