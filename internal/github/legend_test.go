package github

import (
	"strings"
	"testing"
)

func TestUpdateLegendKarma(t *testing.T) {
	hash := "f18f58f722ae12b8"
	url := "https://example.com/report?hash=" + hash

	old := "hola\n\n---\ngoster-" + hash + " · karma (3) · [report](" + url + ")\n\npie"
	got := updateLegendKarma(old, hash, 0)
	want := "hola\n\n---\ngoster-" + hash + " · karma (0) · [report](" + url + ")\n\npie"
	if got != want {
		t.Fatalf("old format:\ngot:  %q\nwant: %q", got, want)
	}

	aliased := "hola\n\n---\ngoster-" + hash + " · lucky-walrus · karma (3) · [report](" + url + ")"
	got = updateLegendKarma(aliased, hash, 5)
	if !strings.Contains(got, "lucky-walrus · karma (5)") {
		t.Fatalf("alias not preserved: %q", got)
	}

	op := "hola\n\n---\ngoster-" + hash + " · lucky-walrus · OP · karma (3) · [report](" + url + ")"
	got = updateLegendKarma(op, hash, 0)
	if !strings.Contains(got, "lucky-walrus · OP · karma (0)") {
		t.Fatalf("OP mark not preserved: %q", got)
	}

	footnote := "hola\n\n---\ngoster-" + hash + "[^1] · lucky-walrus · OP · karma (3) · [report](" + url + ")\n\n[^1]: pie"
	got = updateLegendKarma(footnote, hash, 7)
	if !strings.Contains(got, "[^1] · lucky-walrus · OP · karma (7)") || !strings.Contains(got, "[^1]: pie") {
		t.Fatalf("footnote ref not preserved: %q", got)
	}
}
