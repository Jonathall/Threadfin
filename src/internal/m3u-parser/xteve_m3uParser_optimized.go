package m3u

import (
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Single M3U parser for every playlist size.
//
// This used to be two divergent implementations switched at 10 MiB, so the
// same playlist parsed differently depending on which side of the threshold
// it fell (channel names losing their commas, single-quoted attributes
// dropped, apostrophes rewritten to quotes, ...). There is now one
// implementation, based on the former optimized parser's semantics, with
// the data-loss cases fixed:
//
//   - commas and apostrophes in channel names and URLs are preserved
//   - double-quoted, single-quoted and unquoted attribute values parse
//   - attribute keys are case-insensitive (stored lower-case) and may
//     contain underscores/dots (catchup_days, x-tvg-url, ...)
//   - #EXTVLCOPT / #EXTGRP / #KODIPROP / #EXTHTTP directive lines are kept
//     in stream["_directives"] so callers can re-emit them
//   - no per-line length cap (a >1 MiB line no longer fails the playlist)
//   - UTF-16 (with BOM) and Windows-1252 input is transcoded to UTF-8
//   - HLS playlists are rejected by line-prefix markers, not by a
//     substring that can also appear inside a channel name

// parameterRegex matches one attribute in the #EXTINF head (the part before
// the name comma): key=value with a double-quoted, single-quoted or
// unquoted value.
var parameterRegex = regexp.MustCompile(`([A-Za-z0-9_.-]+)=("[^"]*"|'[^']*'|[^\s,]+)`)

// preservedDirectives are the per-stream directive lines kept in
// stream["_directives"] for re-emission.
var preservedDirectives = []string{"#EXTVLCOPT", "#EXTGRP", "#KODIPROP", "#EXTHTTP"}

// maxDirectivesBytes bounds the directive text kept per channel.
const maxDirectivesBytes = 64 * 1024

var errInvalidM3U = errors.New("Invalid M3U file, an extended M3U file is required.")

// MakeInterfaceFromM3U parses an extended M3U playlist into one
// map[string]string per channel.
func MakeInterfaceFromM3U(byteStream []byte) (allChannels []interface{}, err error) {
	content := normalizeEncoding(byteStream)

	estimatedChannels := bytes.Count(content, []byte("#EXTINF"))
	allChannels = make([]interface{}, 0, estimatedChannels)

	var sawEXTM3U bool
	var pendingExtinf string
	// Directives seen before an #EXTINF belong to that next channel;
	// directives between #EXTINF and its URL belong to the current one.
	var preDirectives []string
	var channelDirectives []string
	var inChannel bool

	addDirective := func(line string) {
		target := &preDirectives
		if inChannel {
			target = &channelDirectives
		}
		size := 0
		for _, d := range *target {
			size += len(d) + 1
		}
		if size+len(line)+1 > maxDirectivesBytes {
			return
		}
		*target = append(*target, line)
	}

	rest := content
	for len(rest) > 0 {
		var rawLine []byte
		if idx := bytes.IndexByte(rest, '\n'); idx >= 0 {
			rawLine, rest = rest[:idx], rest[idx+1:]
		} else {
			rawLine, rest = rest, nil
		}
		line := strings.TrimSpace(string(rawLine))
		if line == "" {
			continue
		}

		switch {
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION") || strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE"):
			// HLS media playlist, not a channel playlist.
			return nil, errInvalidM3U

		case strings.HasPrefix(line, "#EXTM3U"):
			sawEXTM3U = true

		case strings.HasPrefix(line, "#EXTINF"):
			// A previous #EXTINF without a URL line is dropped, with
			// the directives that belonged to it.
			pendingExtinf = line
			channelDirectives = preDirectives
			preDirectives = nil
			inChannel = true

		case strings.HasPrefix(line, "#"):
			for _, prefix := range preservedDirectives {
				if strings.HasPrefix(line, prefix) {
					addDirective(line)
					break
				}
			}

		default:
			// Stream URL line.
			if !inChannel {
				continue
			}
			if stream := parseMetaData(pendingExtinf, line, channelDirectives); stream != nil {
				allChannels = append(allChannels, stream)
			}
			pendingExtinf = ""
			channelDirectives = nil
			inChannel = false
		}
	}

	if !sawEXTM3U {
		return nil, errInvalidM3U
	}

	return allChannels, nil
}

// MakeInterfaceFromM3UOptimized is kept for compatibility; there is only
// one parser now, whatever the playlist size.
func MakeInterfaceFromM3UOptimized(byteStream []byte) (allChannels []interface{}, err error) {
	return MakeInterfaceFromM3U(byteStream)
}

// parseMetaData builds the channel map from one #EXTINF line, its URL line
// and any preserved directive lines. It returns nil for a channel without a
// usable name.
func parseMetaData(extinfLine, url string, directives []string) map[string]string {
	stream := make(map[string]string, 12)
	stream["url"] = url

	head, channelName := splitExtinf(extinfLine)

	var value strings.Builder
	for _, match := range parameterRegex.FindAllStringSubmatch(head, -1) {
		key := strings.ToLower(match[1])
		val := match[2]
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') {
			val = val[1 : len(val)-1]
		}
		stream[key] = val

		// Build value string for the filter function (skip URLs)
		if !strings.Contains(val, "://") && len(val) > 0 {
			value.WriteString(val)
			value.WriteByte(' ')
		}
	}

	channelName = strings.TrimSpace(channelName)
	if len(channelName) == 0 {
		channelName = stream["tvg-name"]
	}
	if len(channelName) == 0 {
		return nil
	}

	// Generate tvg-id if missing
	if tvgID := stream["tvg-id"]; tvgID == "" || tvgID == "(no tvg-id)" {
		hash := md5.Sum([]byte(stream["url"]))
		stream["tvg-id"] = fmt.Sprintf("threadfin-%x", hash)
	}

	stream["name"] = channelName
	value.WriteString(channelName)
	stream["_values"] = value.String()

	if tvgName := stream["tvg-name"]; len(tvgName) > 0 {
		stream["_uuid.key"] = "tvg-name"
		stream["_uuid.value"] = tvgName
	}

	if len(directives) > 0 {
		stream["_directives"] = strings.Join(directives, "\n")
	}

	return stream
}

// splitExtinf splits an #EXTINF line into its attribute head and the channel
// name, at the first comma that is not inside a quoted attribute value.
// Commas inside the name are preserved.
func splitExtinf(line string) (head, name string) {
	var quote byte
	prevNonSpace := byte(0)
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				prevNonSpace = c
			}
			continue
		}
		switch c {
		case '"', '\'':
			// A quote only opens a quoted value right after '='; an
			// apostrophe inside an unquoted value (tvg-name=L'Equipe)
			// must not swallow the name comma.
			if prevNonSpace == '=' {
				quote = c
			}
			prevNonSpace = c
		case ',':
			return line[:i], line[i+1:]
		default:
			if c != ' ' && c != '\t' {
				prevNonSpace = c
			}
		}
	}
	return line, ""
}

// normalizeEncoding returns the playlist as UTF-8: UTF-16 with BOM is
// decoded, a UTF-8 BOM is stripped, and input that is not valid UTF-8 is
// treated as Windows-1252 (the usual encoding of Western provider lists).
func normalizeEncoding(b []byte) []byte {
	if len(b) >= 2 && ((b[0] == 0xFF && b[1] == 0xFE) || (b[0] == 0xFE && b[1] == 0xFF)) {
		littleEndian := b[0] == 0xFF
		b = b[2:]
		u16 := make([]uint16, 0, len(b)/2)
		for i := 0; i+1 < len(b); i += 2 {
			if littleEndian {
				u16 = append(u16, uint16(b[i])|uint16(b[i+1])<<8)
			} else {
				u16 = append(u16, uint16(b[i])<<8|uint16(b[i+1]))
			}
		}
		return []byte(string(utf16.Decode(u16)))
	}

	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})

	if utf8.Valid(b) {
		return b
	}

	var out bytes.Buffer
	out.Grow(len(b))
	for _, c := range b {
		if c < 0x80 {
			out.WriteByte(c)
		} else {
			out.WriteRune(cp1252Rune(c))
		}
	}
	return out.Bytes()
}

// cp1252Rune maps a Windows-1252 byte to its rune. Bytes 0xA0-0xFF match
// Latin-1; 0x80-0x9F use the Windows-1252 punctuation table (undefined
// slots map to the corresponding control code, as in WHATWG encoding).
func cp1252Rune(c byte) rune {
	if c >= 0xA0 {
		return rune(c)
	}
	table := [32]rune{
		0x20AC, 0x0081, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
		0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0x008D, 0x017D, 0x008F,
		0x0090, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
		0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0x009D, 0x017E, 0x0178,
	}
	return table[c-0x80]
}
