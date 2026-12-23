package github

import (
	"strings"
	"testing"
)

func TestValidTemplateFilename(t *testing.T) {
	valid := []string{"bug_report.md", "feature-request.markdown", "form.yml", "form.yaml"}
	for _, name := range valid {
		if !validTemplateFilename(name) {
			t.Errorf("expected %q to be valid", name)
		}
	}
	invalid := []string{"", ".", "..", "../config.yml", "sub/bug.md", `win\bug.md`, "bug.txt", "bug", "bad name.md", "a%2Fb.md"}
	for _, name := range invalid {
		if validTemplateFilename(name) {
			t.Errorf("expected %q to be invalid", name)
		}
	}
}

func TestIssueFormToMarkdown(t *testing.T) {
	tmpl := &IssueTemplate{
		About: "Thanks for reporting.",
		Body: []IssueFormField{
			{Type: "markdown", Attributes: IssueFormAttributes{Value: "Please fill in every section."}},
			{Type: "input", ID: "version", Attributes: IssueFormAttributes{Label: "Version", Description: "Use -- carefully", Placeholder: "1.2.3"}},
			{Type: "textarea", ID: "steps"},
		},
	}
	got := IssueFormToMarkdown(tmpl)

	for _, want := range []string{
		"Thanks for reporting.",
		"Please fill in every section.",
		"### Version",
		"<!-- Use - - carefully -->",
		"<!-- e.g. 1.2.3 -->",
		"### steps",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if !strings.HasSuffix(got, "\n") || strings.HasSuffix(got, "\n\n") {
		t.Errorf("expected single trailing newline, got %q", got[len(got)-3:])
	}
}

func TestNeutralizeCommentCannotClose(t *testing.T) {
	out := neutralizeComment("x --> y\nz")
	if strings.Contains(out, "-->") || strings.Contains(out, "\n") {
		t.Errorf("comment text not neutralized: %q", out)
	}
}
