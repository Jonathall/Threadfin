package src

import (
	"regexp"
	"strings"
)

// Log redaction (audit 2026-12-10, C2): provider URLs carry credentials
// (Xtream username/password in the query string, or user/pass path
// segments on /live/, /movie/, /series/ URLs). They were logged in
// plaintext on every playlist refresh and stream start, into both the
// container log and WebScreenLog. redactLogText scrubs credentials from
// any text headed for a log sink; it is applied centrally in screen.go
// (showInfo/showDebug/showHighlight/ShowError) so no call site can leak
// by forgetting, including *url.Error messages and ffmpeg argv dumps.

var (
	// scheme://user:pass@host  ->  scheme://***@host
	reURLUserinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s@'"]+@`)
	// /live/<user>/<pass>/, /movie/<user>/<pass>/, /series/<user>/<pass>/
	reXtreamPath = regexp.MustCompile(`(?i)(/(?:live|movie|series)/)[^/\s'"]+/[^/\s'"]+/`)
	// sensitive query / form parameters, in URLs or bare text
	reSensitiveParam = regexp.MustCompile(`(?i)\b(username|password|passwd|pwd|token|api[_-]?key|auth|secret)=([^&\s'"\]]+)`)
)

// redactLogText returns s with provider credentials masked. Host, path
// (minus credential segments) and non-sensitive parameters stay visible
// so logs remain useful for debugging.
func redactLogText(s string) string {
	if !strings.ContainsAny(s, "@=/") {
		return s
	}
	s = reURLUserinfo.ReplaceAllString(s, "${1}***@")
	s = reXtreamPath.ReplaceAllString(s, "${1}***/***/")
	s = reSensitiveParam.ReplaceAllString(s, "${1}=***")
	return s
}
