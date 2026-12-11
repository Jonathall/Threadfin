package src

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// --- download bounds (M17) ---

type blockingReader struct {
	closed chan struct{}
	once   sync.Once
}

func (r *blockingReader) Read([]byte) (int, error) {
	<-r.closed
	return 0, io.ErrClosedPipe
}

func (r *blockingReader) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

type slowReader struct {
	chunks int
	delay  time.Duration
}

func (r *slowReader) Read(p []byte) (int, error) {
	if r.chunks == 0 {
		return 0, io.EOF
	}
	r.chunks--
	time.Sleep(r.delay)
	p[0] = 'x'
	return 1, nil
}

func (r *slowReader) Close() error { return nil }

func TestReadAllWithIdleTimeoutStall(t *testing.T) {
	start := time.Now()
	_, err := readAllWithIdleTimeout(&blockingReader{closed: make(chan struct{})}, 50*time.Millisecond, 1024)
	if err == nil || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("expected stall error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stall detection took %s", elapsed)
	}
}

func TestReadAllWithIdleTimeoutSlowButProgressing(t *testing.T) {
	// Total duration (10 x 20ms) exceeds the idle bound (100ms): the
	// deadline must slide with every chunk, never act as a total timeout.
	body, err := readAllWithIdleTimeout(&slowReader{chunks: 10, delay: 20 * time.Millisecond}, 100*time.Millisecond, 1024)
	if err != nil {
		t.Fatalf("slow download cut: %v", err)
	}
	if len(body) != 10 {
		t.Fatalf("expected 10 bytes, got %d", len(body))
	}
}

func TestReadAllWithIdleTimeoutLimit(t *testing.T) {
	_, err := readAllWithIdleTimeout(io.NopCloser(strings.NewReader(strings.Repeat("x", 2048))), time.Second, 1024)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected size error, got %v", err)
	}
}

func TestProviderRedirectPolicy(t *testing.T) {
	mkReq := func(url string) *http.Request {
		req, _ := http.NewRequest("GET", url, nil)
		return req
	}
	if err := providerRedirectPolicy(mkReq("http://h/x"), []*http.Request{mkReq("https://h/x")}); err == nil {
		t.Error("https -> http downgrade accepted")
	}
	if err := providerRedirectPolicy(mkReq("https://h/x"), []*http.Request{mkReq("http://h/x")}); err != nil {
		t.Errorf("http -> https refused: %v", err)
	}
	if err := providerRedirectPolicy(mkReq("https://h/y"), []*http.Request{mkReq("https://h/x")}); err != nil {
		t.Errorf("https -> https refused: %v", err)
	}
	via := make([]*http.Request, 10)
	for i := range via {
		via[i] = mkReq("https://h/x")
	}
	if err := providerRedirectPolicy(mkReq("https://h/y"), via); err == nil {
		t.Error("11th redirect accepted")
	}
}

func TestDownloadMalformedContentDisposition(t *testing.T) {
	for _, header := range []string{
		"attachment; filename",                  // no '=': used to panic on value[1]
		"attachment; filename=",                 // empty value
		`attachment; filename="../../evil.m3u"`, // traversal: display name only
		`attachment; filename="playlist.m3u"; x=1`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Disposition", header)
			w.Write([]byte("#EXTM3U\n"))
		}))
		filename, body, err := downloadFileFromServer(srv.URL+"/get.php?username=u&password=p", "")
		srv.Close()
		if err != nil {
			t.Fatalf("header %q: %v", header, err)
		}
		if string(body) != "#EXTM3U\n" {
			t.Fatalf("header %q: body %q", header, body)
		}
		if strings.Contains(filename, "/") || strings.Contains(filename, "..") {
			t.Errorf("header %q: filename %q not sanitized", header, filename)
		}
	}
}

func TestDownloadErrorRedactsCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer srv.Close()

	_, _, err := downloadFileFromServer(srv.URL+"/get.php?username=alice&password=s3cret", "")
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "alice") {
		t.Errorf("credentials in error: %v", err)
	}
}

// --- gzip bounds (M17) ---

func gzipBytes(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractGZIP(t *testing.T) {
	plain := []byte("#EXTM3U\n")
	if body, err := extractGZIP(plain, "http://h/x.m3u"); err != nil || !bytes.Equal(body, plain) {
		t.Errorf("plain passthrough: body=%q err=%v", body, err)
	}

	payload := bytes.Repeat([]byte("channel-data "), 1000)
	if body, err := extractGZIP(gzipBytes(t, payload), "http://h/x.gz"); err != nil || !bytes.Equal(body, payload) {
		t.Errorf("valid gzip: len=%d err=%v", len(body), err)
	}

	// Corrupt after a valid header: must error, not return compressed bytes.
	corrupt := gzipBytes(t, payload)
	corrupt = corrupt[:len(corrupt)/2]
	if body, err := extractGZIP(corrupt, "http://h/x.gz"); err == nil {
		t.Errorf("corrupt gzip accepted, body len %d", len(body))
	}

	// Decompressed size bound.
	if _, err := extractGZIPLimit(gzipBytes(t, payload), "http://h/x.gz", 1024); err == nil {
		t.Error("gzip bomb past limit accepted")
	}
}

// --- re-emission preservation (M21) ---

func TestFormatExtinfLinePreservesAttributes(t *testing.T) {
	line := formatExtinfLine(map[string]string{
		"tvg-id": "a", "tvg-name": "Chan", "group-title": "G", "name": "Chan",
		"catchup": "default", "catchup-days": "3", "tvg-shift": "-1",
		"_values": "internal", "_directives": "#EXTGRP:G", "url": "http://h/1",
	})
	want := `#EXTINF:-1 tvg-id="a" tvg-name="Chan" tvg-chno="" tvg-logo="" group-title="G" catchup="default" catchup-days="3" tvg-shift="-1",Chan`
	if line != want {
		t.Errorf("got  %s\nwant %s", line, want)
	}
}

func TestResolveStreamURL(t *testing.T) {
	cases := []struct{ source, stream, want string }{
		{"http://h:8080/get.php?u=1", "live/123.ts", "http://h:8080/live/123.ts"},
		{"http://h/list.m3u", "/live/123.ts", "http://h/live/123.ts"},
		{"http://h/list.m3u", "//cdn.example/123.ts", "http://cdn.example/123.ts"},
		{"http://h/list.m3u", "http://other/123.ts", "http://other/123.ts"},
		{"http://h/list.m3u", "udp://@239.0.0.1:1234", "udp://@239.0.0.1:1234"},
		{"/local/list.m3u", "live/123.ts", "live/123.ts"},
	}
	for _, c := range cases {
		if got := resolveStreamURL(c.source, c.stream); got != c.want {
			t.Errorf("resolveStreamURL(%q, %q) = %q, want %q", c.source, c.stream, got, c.want)
		}
	}
}

// --- counters (M18) ---

func TestProviderCounter(t *testing.T) {
	data := map[string]interface{}{"a": 3.0, "b": 2, "c": "nope"}
	if providerCounter(data, "a") != 3 || providerCounter(data, "b") != 2 ||
		providerCounter(data, "c") != 0 || providerCounter(data, "missing") != 0 {
		t.Error("providerCounter mismatch")
	}
}

// --- filters (mineurs) ---

func TestFilterThisStream(t *testing.T) {
	oldFilter := Data.Filter
	defer func() { Data.Filter = oldFilter }()

	stream := map[string]string{
		"_values":     "Chan 5.1 HD",
		"group-title": "News",
		"name":        "Chan",
	}

	// Condition containing a dot must be recognised.
	Data.Filter = []Filter{{Type: "custom-filter", Rule: "Chan {5.1}"}}
	if status, _ := filterThisStream(stream, Data.Filter); !status {
		t.Error("dot condition {5.1} did not match")
	}

	// Trailing comma: empty key must not make the include trivially true.
	Data.Filter = []Filter{{Type: "custom-filter", Rule: "Chan {ZZZ,}"}}
	if status, _ := filterThisStream(stream, Data.Filter); status {
		t.Error("empty condition key made include trivially true")
	}

	// liveEvent only from the matching filter.
	Data.Filter = []Filter{
		{Type: "custom-filter", Rule: "NoMatch", LiveEvent: true},
		{Type: "custom-filter", Rule: "Chan", LiveEvent: false},
	}
	if status, live := filterThisStream(stream, Data.Filter); !status || live {
		t.Errorf("status=%v live=%v, want true/false", status, live)
	}
	Data.Filter = []Filter{{Type: "custom-filter", Rule: "NoMatch", LiveEvent: true}}
	if status, live := filterThisStream(stream, Data.Filter); status || live {
		t.Errorf("non-match: status=%v live=%v, want false/false", status, live)
	}

	// Malformed stream value must not panic.
	if status, live := filterThisStream("not a map", Data.Filter); status || live {
		t.Error("non-map stream accepted")
	}
}

// --- probe (M23) ---

func TestProbeChannelRejectsNonHTTP(t *testing.T) {
	for _, u := range []string{"file:///etc/passwd", "pipe:0", "-i", "ftp://h/x", "http:///nohost", ""} {
		if _, _, _, err := probeChannel(RequestStruct{ProbeURL: u}); err == nil {
			t.Errorf("probe URL %q accepted", u)
		}
	}
}

// --- buildM3U (M22) ---

func TestBuildM3UAtomicAndReturnsContent(t *testing.T) {
	oldSystem, oldSettings, oldData := System, Settings, Data
	defer func() { System, Settings, Data = oldSystem, oldSettings, oldData }()

	dir := t.TempDir() + "/"
	System.Folder.Data = dir
	System.Domain = "threadfin.example:34400"
	System.ServerProtocol.XML = "http"
	System.ServerProtocol.M3U = "http"
	Settings.ForceHttps = false
	Settings.HttpsThreadfinDomain = ""

	channel := func(name, chno, url string, active bool) map[string]interface{} {
		return map[string]interface{}{
			"_file.m3u.id": "P1", "name": name, "tvg-name": name,
			"group-title": "News", "x-group-title": "News",
			"x-name": name, "x-channelID": chno, "x-epg": "epg-" + name,
			"tvg-chno": chno, "url": url, "x-active": active,
		}
	}
	// Same channel number on purpose: order must be deterministic
	// (name tie-break), not map-iteration order.
	Data.XEPG.Channels = map[string]interface{}{
		"z": channel("Zulu", "10", "http://provider/z", true),
		"a": channel("Alpha", "10", "http://provider/a", true),
		"i": channel("Inactive", "11", "http://provider/i", false),
	}
	Data.Playlist.M3U.Groups.Text = nil
	Data.Cache.StreamingURLS = nil

	if err := os.WriteFile(dir+"threadfin.m3u", []byte("OLD-CONTENT"), 0644); err != nil {
		t.Fatal(err)
	}

	content, err := buildM3U([]string{})
	if err != nil {
		t.Fatal(err)
	}
	if content == "" || strings.Contains(content, "OLD-CONTENT") {
		t.Fatalf("returned content wrong: %q", content)
	}
	onDisk, err := os.ReadFile(dir + "threadfin.m3u")
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != content {
		t.Error("returned content differs from file content")
	}
	if strings.Contains(content, "Inactive") {
		t.Error("inactive channel emitted")
	}
	if strings.Index(content, "Alpha") > strings.Index(content, "Zulu") {
		t.Error("equal channel numbers not in deterministic name order")
	}
	leftovers, _ := filepath.Glob(dir + "threadfin.m3u.tmp-*")
	if len(leftovers) != 0 {
		t.Errorf("temp files left behind: %v", leftovers)
	}

	// Group-filtered build returns a string and does not touch the file.
	filtered, err := buildM3U([]string{"News"})
	if err != nil || !strings.Contains(filtered, "Alpha") {
		t.Errorf("filtered build: err=%v content=%q", err, filtered)
	}
	again, _ := os.ReadFile(dir + "threadfin.m3u")
	if string(again) != content {
		t.Error("filtered build modified threadfin.m3u")
	}

	// A failed build must not truncate the existing file.
	System.Folder.Data = dir + "does-not-exist/"
	if _, err := buildM3U([]string{}); err == nil {
		t.Error("build into missing folder accepted")
	}
	stillThere, _ := os.ReadFile(dir + "threadfin.m3u")
	if string(stillThere) != content {
		t.Error("failed build altered existing threadfin.m3u")
	}
}
