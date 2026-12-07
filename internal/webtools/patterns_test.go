package webtools

import (
	"slices"
	"testing"
)

// TestPatterns pins the matching behavior of the package's regular
// expressions on realistic input.
func TestPatterns(t *testing.T) {
	for in, want := range map[string]bool{
		"example.com": true, "tr.wikipedia.org": true, "meb.k12.tr": true, "a-b.c-d.io": true,
		"localhost": false, "-bad.com": false, "bad-.com": false, "a..b": false, "exa mple.com": false,
		"Example.com": false, "xn--bcher-kva.example": true, "a.b": true,
		"a123456789012345678901234567890123456789012345678901234567890123.com": false,
	} {
		if got := hostnamePattern.MatchString(in); got != want {
			t.Errorf("hostnamePattern(%q) = %v, want %v", in, got, want)
		}
	}
	for in, want := range map[string]bool{"tr": true, "en-us": true, "zh-hant": true, "e": false, "eng": false, "en-": false, "en-a": false, "EN": false} {
		if got := langHint.MatchString(in); got != want {
			t.Errorf("langHint(%q) = %v, want %v", in, got, want)
		}
	}
	for in, want := range map[string]string{"tr": "tr", "en_US": "en-US", "zh-Hant-TW, en;q=0.8": "zh-Hant-TW", "x": "", "en-": "", "123": ""} {
		if got := cleanLang(in); got != want {
			t.Errorf("cleanLang(%q) = %q, want %q", in, got, want)
		}
	}
	if got, want := cleanMarkdown("# Title  \r\n\r\n\r\n\r\nPara\t\nNext\n\n\n"), "# Title\n\nPara\nNext"; got != want {
		t.Errorf("cleanMarkdown = %q, want %q", got, want)
	}
	// (?m) anchors must match at every line start, not only at the start of input.
	if got, want := stripMarkdown("intro\n  ## Heading\n\t+ item\n>quote\nkeep # this"), "intro\nHeading\nitem\nquote\nkeep # this"; got != want {
		t.Errorf("stripMarkdown multi-line = %q, want %q", got, want)
	}
	text := "Title: First\nURL: https://a.example/1\nPublished: 2024-01-02\nAuthor: N/A\nHighlights:\none\n...\ntwo\n\n  ---  \n" +
		"Title: N/A\r\nURL:   https://b.example/2\r\nText: body **bold**\r\n---\nNo URL here\n"
	got := parseExaMCPText(text)
	want := []RawResult{
		{Title: "First", URL: "https://a.example/1", Snippet: "one\n…\ntwo", Published: "2024-01-02"},
		{URL: "https://b.example/2", Snippet: "body bold"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("parseExaMCPText = %#v, want %#v", got, want)
	}
}
