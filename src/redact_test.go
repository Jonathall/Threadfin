package src

import (
	"strings"
	"testing"
)

func TestRedactLogText(t *testing.T) {
	cases := []struct {
		in      string
		mustNot []string
		must    []string
	}{
		{
			in:      "Download:https://iptv.example.com/get.php?username=alice&password=s3cret&type=m3u_plus",
			mustNot: []string{"alice", "s3cret"},
			must:    []string{"iptv.example.com/get.php", "type=m3u_plus", "username=***"},
		},
		{
			in:      "Streaming URL:https://iptv.example.com/live/alice/s3cret/12345.ts",
			mustNot: []string{"alice", "s3cret"},
			must:    []string{"/live/***/***/12345.ts"},
		},
		{
			in:      "Open:http://alice:s3cret@iptv.example.com:8080/xmltv.php?username=alice&password=s3cret",
			mustNot: []string{"alice", "s3cret"},
			must:    []string{"http://***@iptv.example.com:8080"},
		},
		{
			// *url.Error shape
			in:      `Get "https://iptv.example.com/player_api.php?username=alice&password=s3cret": dial tcp: timeout`,
			mustNot: []string{"alice", "s3cret"},
			must:    []string{"player_api.php", "timeout"},
		},
		{
			// ffmpeg argv dump shape
			in:      "BUFFER DEBUG: ffmpeg:/usr/bin/ffmpeg [-i https://iptv.example.com/movie/alice/s3cret/99.mkv -c:v copy]",
			mustNot: []string{"alice", "s3cret"},
			must:    []string{"/movie/***/***/99.mkv"},
		},
		{
			in:      "Streaming Status:Channel: CA : Canal Vie (Clients: 2)",
			mustNot: []string{"***"},
			must:    []string{"Canal Vie"},
		},
	}
	for _, c := range cases {
		got := redactLogText(c.in)
		for _, bad := range c.mustNot {
			if strings.Contains(got, bad) {
				t.Errorf("redactLogText(%q) = %q, still contains %q", c.in, got, bad)
			}
		}
		for _, want := range c.must {
			if !strings.Contains(got, want) {
				t.Errorf("redactLogText(%q) = %q, missing %q", c.in, got, want)
			}
		}
	}
}
