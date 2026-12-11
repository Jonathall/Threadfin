package m3u

import (
	"crypto/sha256"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"unicode/utf16"
)

func parseOne(t *testing.T, content string) map[string]string {
	t.Helper()
	channels, err := MakeInterfaceFromM3U([]byte(content))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if len(channels) != 1 {
		t.Fatalf("expected 1 channel, got %d: %v", len(channels), channels)
	}
	return channels[0].(map[string]string)
}

func TestParserDivergentCasesFixed(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    map[string]string
	}{
		{
			"comma in name preserved",
			"#EXTM3U\n#EXTINF:-1 tvg-id=\"a\" group-title=\"G\",News, Weather and Sports\nhttp://h/1\n",
			map[string]string{"name": "News, Weather and Sports", "tvg-id": "a", "group-title": "G"},
		},
		{
			"apostrophe preserved in name and URL",
			"#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",L'Équipe du soir\nhttp://h/l'equipe\n",
			map[string]string{"name": "L'Équipe du soir", "url": "http://h/l'equipe"},
		},
		{
			"single-quoted attributes",
			"#EXTM3U\n#EXTINF:-1 tvg-id='a' group-title='G',Chan\nhttp://h/1\n",
			map[string]string{"tvg-id": "a", "group-title": "G"},
		},
		{
			"uppercase attribute keys",
			"#EXTM3U\n#EXTINF:-1 TVG-ID=\"a\" GROUP-TITLE=\"G\",Chan\nhttp://h/1\n",
			map[string]string{"tvg-id": "a", "group-title": "G"},
		},
		{
			"unquoted attributes",
			"#EXTM3U\n#EXTINF:-1 tvg-id=a group-title=G,Chan\nhttp://h/1\n",
			map[string]string{"tvg-id": "a", "group-title": "G"},
		},
		{
			"underscore attribute key not truncated",
			"#EXTM3U\n#EXTINF:-1 tvg-id=\"a\" catchup_days=\"3\",Chan\nhttp://h/1\n",
			map[string]string{"catchup_days": "3"},
		},
		{
			"URL trimmed",
			"#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",Chan\n  http://h/1  \n",
			map[string]string{"url": "http://h/1"},
		},
		{
			"indented EXTINF",
			"#EXTM3U\n  #EXTINF:-1 tvg-id=\"a\",Chan\nhttp://h/1\n",
			map[string]string{"name": "Chan", "tvg-id": "a"},
		},
		{
			"EXTINF inside name is not a channel split",
			"#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",Chan #EXTINF fake\nhttp://h/1\n",
			map[string]string{"name": "Chan #EXTINF fake"},
		},
		{
			"HLS marker inside name does not reject playlist",
			"#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",Chan #EXT-X-TARGETDURATION fan\nhttp://h/1\n",
			map[string]string{"name": "Chan #EXT-X-TARGETDURATION fan"},
		},
		{
			":-1 inside URL preserved",
			"#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",Chan\nhttp://h/:-1/stream\n",
			map[string]string{"url": "http://h/:-1/stream"},
		},
		{
			"directives preserved",
			"#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",Chan\n#EXTVLCOPT:http-user-agent=Foo\n#EXTGRP:G\nhttp://h/1\n",
			map[string]string{"_directives": "#EXTVLCOPT:http-user-agent=Foo\n#EXTGRP:G"},
		},
		{
			"directive before EXTINF attaches to next channel",
			"#EXTM3U\n#KODIPROP:inputstream=inputstream.adaptive\n#EXTINF:-1 tvg-id=\"a\",Chan\nhttp://h/1\n",
			map[string]string{"_directives": "#KODIPROP:inputstream=inputstream.adaptive"},
		},
		{
			"comma inside quoted attribute value",
			"#EXTM3U\n#EXTINF:-1 tvg-id=\"a\" group-title=\"News, Weather\",Chan\nhttp://h/1\n",
			map[string]string{"group-title": "News, Weather", "name": "Chan"},
		},
		{
			"key=value inside name is not an attribute",
			"#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",Foo=Bar Channel\nhttp://h/1\n",
			map[string]string{"name": "Foo=Bar Channel"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseOne(t, c.content)
			for k, want := range c.want {
				if got[k] != want {
					t.Errorf("%s = %q, want %q (full: %v)", k, got[k], want, got)
				}
			}
		})
	}
}

func TestParserRejectsHLSAndMissingHeader(t *testing.T) {
	for _, content := range []string{
		"#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nseg1.ts\n",
		"#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:10,\nseg1.ts\n",
		"#EXTINF:-1,Chan\nhttp://h/1\n",
		"<html>maintenance</html>",
	} {
		if _, err := MakeInterfaceFromM3U([]byte(content)); err == nil {
			t.Errorf("expected error for %q", content)
		}
	}
}

func TestParserEmptyPlaylistIsZeroChannelsNoError(t *testing.T) {
	// The zero-channel refusal lives in the provider download path; the
	// parser itself reports what it found.
	channels, err := MakeInterfaceFromM3U([]byte("#EXTM3U\n"))
	if err != nil || len(channels) != 0 {
		t.Fatalf("channels=%v err=%v", channels, err)
	}
}

func TestParserLongLines(t *testing.T) {
	// >1 MiB EXTINF line (data-URI logo) and >64 KiB URL line: neither may
	// fail the playlist nor drop the channel.
	logo := "data:image/png;base64," + strings.Repeat("A", 2*1024*1024)
	longURL := "http://h/" + strings.Repeat("x", 200*1024)
	content := "#EXTM3U\n#EXTINF:-1 tvg-id=\"a\" tvg-logo=\"" + logo + "\",Chan\n" + longURL + "\n" +
		"#EXTINF:-1 tvg-id=\"b\",Second\nhttp://h/2\n"
	channels, err := MakeInterfaceFromM3U([]byte(content))
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if len(channels) != 2 {
		t.Fatalf("expected 2 channels, got %d", len(channels))
	}
	first := channels[0].(map[string]string)
	if first["tvg-logo"] != logo || first["url"] != longURL {
		t.Errorf("long line values corrupted: logo len %d, url len %d", len(first["tvg-logo"]), len(first["url"]))
	}
}

func TestParserEncodings(t *testing.T) {
	plain := "#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",Chaîne Télé\nhttp://h/1\n"

	// UTF-8 BOM
	if got := parseOne(t, "\ufeff"+plain); got["name"] != "Chaîne Télé" {
		t.Errorf("UTF-8 BOM: name=%q", got["name"])
	}

	// UTF-16LE with BOM
	u16 := utf16.Encode([]rune(plain))
	le := []byte{0xFF, 0xFE}
	for _, c := range u16 {
		le = append(le, byte(c), byte(c>>8))
	}
	channels, err := MakeInterfaceFromM3U(le)
	if err != nil || len(channels) != 1 || channels[0].(map[string]string)["name"] != "Chaîne Télé" {
		t.Errorf("UTF-16LE: channels=%v err=%v", channels, err)
	}

	// Windows-1252 bytes (î = 0xEE, é = 0xE9, ’ = 0x92)
	cp := "#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",Cha\xeene l\x92\xe9quipe\nhttp://h/1\n"
	if got := parseOne(t, cp); got["name"] != "Chaîne l’équipe" {
		t.Errorf("cp1252: name=%q", got["name"])
	}
}

func TestParserExtinfWithoutURLDropped(t *testing.T) {
	content := "#EXTM3U\n#EXTINF:-1 tvg-id=\"a\",No URL\n#EXTINF:-1 tvg-id=\"b\",Has URL\nhttp://h/2\n#EXTINF:-1 tvg-id=\"c\",Trailing\n"
	channels, err := MakeInterfaceFromM3U([]byte(content))
	if err != nil || len(channels) != 1 || channels[0].(map[string]string)["tvg-id"] != "b" {
		t.Fatalf("channels=%v err=%v", channels, err)
	}
}

// typicalCorpus builds a synthetic Xtream-style playlist. Its canonical
// dump hash pins the parser semantics: it must stay identical to the
// pre-unification optimized parser on typical provider lines, so the real
// (>10 MiB, optimized-path) lineup does not change identity.
func typicalCorpus(n int) []byte {
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	for i := 0; i < n; i++ {
		switch i % 8 {
		case 0:
			fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"chan%d\" tvg-name=\"Channel %d\" tvg-logo=\"http://img.example/%d.png\" group-title=\"News %d\",Channel %d\nhttp://provider.example:8080/user/pass/%d\n", i, i, i, i%50, i, i)
		case 1:
			fmt.Fprintf(&b, "#EXTINF:-1 tvg-chno=\"%d\" tvg-id=\"id.%d\" group-title=\"Sports\",Sport %d HD\nhttp://provider.example/live/%d.ts?token=a=b\n", i, i, i, i)
		case 2:
			fmt.Fprintf(&b, "#EXTINF:0 group-title=\"Movies\",Movie Channel %d\nhttps://cdn.example/movie/%d.mkv\n", i, i)
		case 3:
			fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"(no tvg-id)\" tvg-name=\"\" group-title=\"Kids\",Kids %d\nhttp://provider.example/k/%d\n", i, i)
		case 4:
			fmt.Fprintf(&b, "#EXTINF:120 tvg-name=\"Fallback %d\" group-title=\"Doc\",\nhttp://provider.example/d/%d\n", i, i)
		case 5:
			fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"dup%d\" tvg-id=\"dup%d-final\" group-title=\"A\" group-title=\"B\",Dup %d\r\nhttp://provider.example/dup/%d\r\n", i, i, i, i)
		case 6:
			fmt.Fprintf(&b, "#EXTINF:-1 catchup=\"default\" catchup-days=\"3\" tvg-id=\"cu%d\" group-title=\"Catchup\",Catch %d\nhttp://provider.example/cu/%d\n", i, i, i)
		case 7:
			fmt.Fprintf(&b, "#EXTINF:-1 tvg-id=\"uni%d\" group-title=\"Québec\",Chaîne %d — Télé\nhttp://provider.example/u/%d\n", i, i, i)
		}
	}
	return []byte(b.String())
}

func dumpChannels(channels []interface{}) string {
	var b strings.Builder
	for _, c := range channels {
		m := c.(map[string]string)
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s=%q;", k, m[k])
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func TestParserTypicalCorpusUnchanged(t *testing.T) {
	corpus := typicalCorpus(20000)
	channels, err := MakeInterfaceFromM3U(corpus)
	if err != nil {
		t.Fatal(err)
	}
	if len(channels) != 20000 {
		t.Fatalf("expected 20000 channels, got %d", len(channels))
	}
	// Hash of the canonical dump produced by the former optimized parser
	// (the one serving the >10 MiB deployment playlist) before unification.
	const wantHash = "5ace3f4ec77b89af29acd147dc36b5f387035cfbb72397d78d55e577e80f4d3d"
	gotHash := fmt.Sprintf("%x", sha256.Sum256([]byte(dumpChannels(channels))))
	if gotHash != wantHash {
		t.Errorf("typical corpus dump changed:\n got %s\nwant %s", gotHash, wantHash)
	}

	// Both legacy entry points must agree, whatever the size.
	viaOptimized, err := MakeInterfaceFromM3UOptimized(corpus)
	if err != nil || !reflect.DeepEqual(channels, viaOptimized) {
		t.Errorf("optimized entry point diverged: err=%v", err)
	}
	viaOriginal, err := makeInterfaceFromM3UOriginal(corpus)
	if err != nil || !reflect.DeepEqual(channels, viaOriginal) {
		t.Errorf("original entry point diverged: err=%v", err)
	}
}
