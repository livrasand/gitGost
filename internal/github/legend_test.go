package github

import (
	"strings"
	"testing"
)

func TestUpdateLegendKarma(t *testing.T) {
	hash := "f18f58f722ae12b8"
	url := "https://example.com/report?hash=" + hash

	old := "hello\n\n---\ngoster-" + hash + " · karma (3) · [report](" + url + ")\n\nend"
	got := updateLegendKarma(old, hash, 0)
	want := "hello\n\n---\ngoster-" + hash + " · karma (0) · [report](" + url + ")\n\nend"
	if got != want {
		t.Fatalf("old format:\ngot:  %q\nwant: %q", got, want)
	}

	aliased := "hello\n\n---\ngoster-" + hash + " · lucky-walrus · karma (3) · [report](" + url + ")"
	got = updateLegendKarma(aliased, hash, 5)
	if !strings.Contains(got, "lucky-walrus · karma (5)") {
		t.Fatalf("alias not preserved: %q", got)
	}

	op := "hello\n\n---\ngoster-" + hash + " · lucky-walrus · OP · karma (3) · [report](" + url + ")"
	got = updateLegendKarma(op, hash, 0)
	if !strings.Contains(got, "lucky-walrus · OP · karma (0)") {
		t.Fatalf("OP mark not preserved: %q", got)
	}

	footnote := "hello\n\n---\ngoster-" + hash + "[^1] · lucky-walrus · OP · karma (3) · [report](" + url + ")\n\n[^1]: end"
	got = updateLegendKarma(footnote, hash, 7)
	if !strings.Contains(got, "[^1] · lucky-walrus · OP · karma (7)") || !strings.Contains(got, "[^1]: end") {
		t.Fatalf("footnote ref not preserved: %q", got)
	}

	// New format: avatar + bold alias + bold karma + "Report".
	avatar := "https://gitgost.livrasand.com/v1/avatar/beam/" + hash + ".svg"
	newFmt := "hello\n\n---\n[<img src=\"" + avatar + "\" width=\"24\" height=\"24\" align=\"left\" alt=\"lucky-walrus avatar\" />](https://gitgost.livrasand.com)\n\n" +
		"`goster-" + hash + "`[^1] · **lucky-walrus · OP** · karma **3** · [Report](" + url + ")\n\n[^1]: end"
	got = updateLegendKarma(newFmt, hash, 9)
	for _, want := range []string{"src=\"" + avatar + "\"", "`goster-" + hash + "`[^1]", "**lucky-walrus · OP**", "karma **9**", "[Report](" + url + ")", "[^1]: end"} {
		if !strings.Contains(got, want) {
			t.Fatalf("new format lost %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "karma **3**") {
		t.Fatalf("karma not updated in new format: %q", got)
	}

	// Migrate broken third-party avatar URL to our own endpoint.
	broken := strings.ReplaceAll(newFmt, avatar, "https://source.boringavatars.com/beam/24/"+hash+"?square&colors=92A1C6,146A7C,F0AB3D,C271B4,C20D90")
	got = updateLegendKarma(broken, hash, 9)
	if !strings.Contains(got, "src=\""+avatar+"\"") || strings.Contains(got, "source.boringavatars.com") {
		t.Fatalf("avatar URL not migrated: %q", got)
	}
}
