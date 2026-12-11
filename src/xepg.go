package src

import (
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"bufio"
	"threadfin/src/internal/imgcache"
	_ "time/tzdata"
)

// Provider XMLTV Datei überprüfen
func checkXMLCompatibility(id string, body []byte) (err error) {

	var xmltv XMLTV
	var compatibility = make(map[string]int)

	xmltv, err = parseXMLTVBytes(body)
	if err != nil {
		return
	}

	if len(xmltv.Channel) == 0 || len(xmltv.Program) == 0 {
		return fmt.Errorf("refusing to replace XMLTV guide with an empty guide (%d channels, %d programmes)", len(xmltv.Channel), len(xmltv.Program))
	}

	compatibility["xmltv.channels"] = len(xmltv.Channel)
	compatibility["xmltv.programs"] = len(xmltv.Program)

	setProviderCompatibility(id, "xmltv", compatibility)

	return
}

// channelIdentityHash is the historical channel identity: MD5 over
// URL + tvg-id (when present) + M3U file ID. The formula is unchanged so
// existing databases keep matching; fallback identities (see
// channelIdentityIndex) only apply when this hash does not match.
func channelIdentityHash(url, tvgID, fileM3UID string) string {
	input := url + fileM3UID
	if tvgID != "" {
		input = url + tvgID + fileM3UID
	}
	sum := md5.Sum([]byte(input))
	return hex.EncodeToString(sum[:])
}

var epgAccentFold = map[rune]string{
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a", 'æ': "ae",
	'ç': "c",
	'è': "e", 'é': "e", 'ê': "e", 'ë': "e",
	'ì': "i", 'í': "i", 'î': "i", 'ï': "i",
	'ñ': "n",
	'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o", 'ö': "o", 'ø': "o", 'œ': "oe",
	'ù': "u", 'ú': "u", 'û': "u", 'ü': "u",
	'ý': "y", 'ÿ': "y",
	'ß': "ss",
}

// normalizeEPGKey folds case, accents and whitespace so that e.g.
// "TF1.fr", "tf1.fr" and "Télé Québec" vs "tele quebec" compare equal.
// It is only used for lookup keys, never for displayed values.
func normalizeEPGKey(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		if folded, ok := epgAccentFold[r]; ok {
			b.WriteString(folded)
		} else {
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// isUnmappedMapping reports whether a channel carries no EPG mapping.
// "-" is the placeholder written by earlier auto-mapping passes; it must
// be treated as "not mapped yet", not as a definitive answer.
func isUnmappedMapping(xmltvFile, xMapping string) bool {
	return (xmltvFile == "" || xmltvFile == "-") && (xMapping == "" || xMapping == "-")
}

// hasRealMapping reports whether a channel is mapped to an actual XMLTV
// source (as opposed to unmapped or the Threadfin dummy guide).
func hasRealMapping(channel XEPGChannelStruct) bool {
	return channel.XmltvFile != "" && channel.XmltvFile != "-" &&
		channel.XmltvFile != "Threadfin Dummy" &&
		channel.XMapping != "" && channel.XMapping != "-"
}

// shouldAutoMap limits auto-mapping retries to inactive, unmapped
// channels. An active channel left unmapped ("-") is a manual choice and
// is never overridden; an inactive channel whose first auto-mapping
// attempt failed (no XMLTV source yet, tvg-id not published yet) is
// retried on every refresh instead of staying unmapped forever.
func shouldAutoMap(channel XEPGChannelStruct) bool {
	return !channel.XActive && isUnmappedMapping(channel.XmltvFile, channel.XMapping)
}

// shouldApplyDummyPPV decides whether the dummy PPV guide may replace a
// live channel's mapping. A real (manual or auto) mapping is never
// overwritten, however sparse its programme data is.
func shouldApplyDummyPPV(channel XEPGChannelStruct, live bool, programCount int) bool {
	return live && programCount <= 3 && !hasRealMapping(channel)
}

// imageURL resolves a logo URL through the image cache when it exists.
// The cache is only built by buildXEPG; generating a guide before that
// (or after a failed cache init) must not panic on a nil cache.
func imageURL(src string) string {
	imgc := imagesCache()
	if imgc == nil || imgc.Image.GetURL == nil {
		return src
	}
	return imgc.Image.GetURL(src, Settings.HttpThreadfinDomain, Settings.Port, Settings.ForceHttps, Settings.HttpsPort, Settings.HttpsThreadfinDomain)
}

// decodeFilters converts the settings filter map to structs once, instead
// of re-marshalling it for every channel and every programme.
func decodeFilters() []FilterStruct {
	settingsFilesMutex.RLock()
	filterSettings := Settings.Filter
	settingsFilesMutex.RUnlock()
	filters := make([]FilterStruct, 0, len(filterSettings))
	for _, filter := range filterSettings {
		filterJSON, _ := json.Marshal(filter)
		f := FilterStruct{}
		if err := json.Unmarshal(filterJSON, &f); err == nil {
			filters = append(filters, f)
		}
	}
	return filters
}

// applyFilterCategory returns the category configured for a group, or the
// current value when no filter matches (or, with onlyIfEmpty, when a
// category is already set).
func applyFilterCategory(groupTitle, current string, filters []FilterStruct, onlyIfEmpty bool) string {
	if onlyIfEmpty && current != "" {
		return current
	}
	for _, filter := range filters {
		if groupTitle == filter.Filter {
			return filter.Category
		}
	}
	return current
}

type xmltvChannelRef struct {
	file string
	id   string
}

// xmltvChannelIndex indexes every mapped XMLTV channel by exact ID and by
// normalized ID, built once per phase instead of scanning the whole
// mapping for every channel. A normalized ID shared by several distinct
// channels is ambiguous and never resolves.
type xmltvChannelIndex struct {
	exact      map[string]xmltvChannelRef
	normalized map[string]xmltvChannelRef
	ambiguous  map[string]bool
}

func buildXMLTVChannelIndex(mapping map[string]interface{}) *xmltvChannelIndex {
	index := &xmltvChannelIndex{
		exact:      make(map[string]xmltvChannelRef),
		normalized: make(map[string]xmltvChannelRef),
		ambiguous:  make(map[string]bool),
	}
	files := make([]string, 0, len(mapping))
	for file := range mapping {
		files = append(files, file)
	}
	sort.Strings(files) // deterministic winner when an ID exists in several files
	for _, file := range files {
		channelsMap, ok := mapping[file].(map[string]interface{})
		if !ok {
			continue
		}
		ids := make([]string, 0, len(channelsMap))
		for id := range channelsMap {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			channelID := id
			if chmap, ok := channelsMap[id].(map[string]interface{}); ok {
				if value, ok := chmap["id"].(string); ok && value != "" {
					channelID = value
				}
			}
			ref := xmltvChannelRef{file: file, id: channelID}
			if _, exists := index.exact[id]; !exists {
				index.exact[id] = ref
			}
			key := normalizeEPGKey(id)
			if key == "" {
				continue
			}
			if existing, exists := index.normalized[key]; exists {
				if existing != ref {
					index.ambiguous[key] = true
				}
			} else {
				index.normalized[key] = ref
			}
		}
	}
	return index
}

func (index *xmltvChannelIndex) lookup(tvgID string) (file, channelID string, ok bool) {
	if tvgID == "" || index == nil {
		return "", "", false
	}
	if ref, exists := index.exact[tvgID]; exists {
		return ref.file, ref.id, true
	}
	key := normalizeEPGKey(tvgID)
	if key == "" || index.ambiguous[key] {
		return "", "", false
	}
	if ref, exists := index.normalized[key]; exists {
		return ref.file, ref.id, true
	}
	return "", "", false
}

// mappingResolves reports whether a channel's stored guide mapping still
// exists in the provider XMLTV mapping (file present, channel ID present
// in that file). Dummy/live mappings resolve by construction.
func mappingResolves(xmltvMapping map[string]interface{}, channel XEPGChannelStruct) bool {
	if channel.XmltvFile == "Threadfin Dummy" || channel.Live {
		return true
	}
	if isUnmappedMapping(channel.XmltvFile, channel.XMapping) {
		return false
	}
	if value, ok := xmltvMapping[channel.XmltvFile].(map[string]interface{}); ok {
		_, ok := value[channel.XMapping].(map[string]interface{})
		return ok
	}
	return false
}

// guideNoProgramReason names why an emitted guide channel has no
// programmes, for the nominative log in createXMLTVFile (F9): no mapping
// at all, a mapping that no longer resolves in the provider guide, or a
// resolved mapping whose guide channel simply carries no programmes.
func guideNoProgramReason(xmltvMapping map[string]interface{}, channel XEPGChannelStruct) string {
	if isUnmappedMapping(channel.XmltvFile, channel.XMapping) {
		return "no guide mapping"
	}
	if !mappingResolves(xmltvMapping, channel) {
		return fmt.Sprintf("guide mapping %s/%s no longer resolves", channel.XmltvFile, channel.XMapping)
	}
	return "mapped guide channel has no programmes"
}

// parseXEPGID extracts the numeric suffix of an "x-ID.<n>" channel ID.
func parseXEPGID(id string) (int, bool) {
	if !strings.HasPrefix(id, "x-ID.") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(id, "x-ID."))
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// xepgNextIDFile is the sidecar persisting the next x-ID to hand out, so
// an ID freed by duplicate removal, cleanup expiry or manual deletion is
// never reissued to a different channel (F9: Jellyfin favorites and guide
// entries key on channelID="x-ID.<n>"). It lives next to xepg.json; a
// missing or unreadable file falls back to max(existing)+1, which is the
// pre-F9 behaviour for databases written before the sidecar existed.
func xepgNextIDFile() string {
	return System.File.XEPG + ".nextid"
}

func loadXEPGNextID(channels map[string]interface{}) int {
	next := 0
	for id := range channels {
		if n, ok := parseXEPGID(id); ok && n+1 > next {
			next = n + 1
		}
	}
	if body, err := os.ReadFile(xepgNextIDFile()); err == nil {
		if persisted, err := strconv.Atoi(strings.TrimSpace(string(body))); err == nil && persisted > next {
			next = persisted
		}
	}
	return next
}

func saveXEPGNextID(next int) error {
	return writeFileAtomic(xepgNextIDFile(), []byte(strconv.Itoa(next)+"\n"), 0600)
}

// sameChannelNameNumber reports whether two channels sharing an identity
// hash are exact duplicates for display purposes: same normalized name
// and same channel number. A hash twin whose name or number differs is a
// distinct lineup entry (backup variant) and must not be deleted (F9).
func sameChannelNameNumber(a, b XEPGChannelStruct) bool {
	nameA := a.XName
	if nameA == "" {
		nameA = a.TvgName
	}
	nameB := b.XName
	if nameB == "" {
		nameB = b.TvgName
	}
	if normalizeEPGKey(nameA) != normalizeEPGKey(nameB) {
		return false
	}
	if a.XChannelID == b.XChannelID {
		return true
	}
	numA, errA := strconv.ParseFloat(a.XChannelID, 64)
	numB, errB := strconv.ParseFloat(b.XChannelID, 64)
	return errA == nil && errB == nil && numA == numB
}

// staleAmbiguousURLChannels names stored channels whose URL refresh was
// skipped as ambiguous (M25) AND whose stored URL no longer appears among
// the streams sharing their key: those are the backups that will fail to
// play if the provider rotated. Ambiguous channels whose URL is still in
// the playlist are current and are not named. No URL is rewritten here:
// with several streams and several stored channels on one key there is no
// safe pairing, so the log is the treatment (F9).
func staleAmbiguousURLChannels(streams []M3UChannelStructXEPG, dbChannels map[string]XEPGChannelStruct) []string {
	streamURLsByKey := make(map[string]map[string]bool)
	streamCounts := make(map[string]int)
	for _, stream := range streams {
		key := channelMatchKey(stream.TvgID, stream.TvgName)
		if key == "" {
			continue
		}
		streamCounts[key]++
		if streamURLsByKey[key] == nil {
			streamURLsByKey[key] = make(map[string]bool)
		}
		streamURLsByKey[key][stream.URL] = true
	}
	dbCounts := make(map[string]int)
	for _, channel := range dbChannels {
		key := channelMatchKey(channel.TvgID, channel.TvgName)
		if key == "" {
			continue
		}
		dbCounts[key]++
	}
	var stale []string
	for id, channel := range dbChannels {
		key := channelMatchKey(channel.TvgID, channel.TvgName)
		if key == "" || (streamCounts[key] == 1 && dbCounts[key] == 1) || dbCounts[key] == 0 {
			continue
		}
		if streamCounts[key] == 0 {
			continue // channel vanished: quarantine/cleanup territory, not URL refresh
		}
		if !streamURLsByKey[key][channel.URL] {
			name := channel.XName
			if name == "" {
				name = channel.TvgName
			}
			stale = append(stale, fmt.Sprintf("%s (%s, key %q)", id, name, key))
		}
	}
	sort.Strings(stale)
	return stale
}

// channelNumberAllocator tracks every channel number already in use so a
// number is never handed out twice. Numbers are tracked both as strings
// (the emitted XMLTV channel ID) and as floats ("101" and "101.0" are the
// same guide number for Plex/Jellyfin).
type channelNumberAllocator struct {
	takenNumbers map[float64]bool
	takenIDs     map[string]bool
}

func newChannelNumberAllocator() *channelNumberAllocator {
	return &channelNumberAllocator{
		takenNumbers: make(map[float64]bool),
		takenIDs:     make(map[string]bool),
	}
}

// reserve records an existing channel ID and reports whether it collided
// with a number or ID already reserved.
func (allocator *channelNumberAllocator) reserve(id string) (collision bool) {
	if id == "" {
		return false
	}
	if allocator.takenIDs[id] {
		collision = true
	}
	if number, err := strconv.ParseFloat(id, 64); err == nil {
		if allocator.takenNumbers[number] {
			collision = true
		}
		allocator.takenNumbers[number] = true
	}
	allocator.takenIDs[id] = true
	return collision
}

func (allocator *channelNumberAllocator) freeNumber(start float64) string {
	for allocator.takenNumbers[start] {
		start++
	}
	id := fmt.Sprintf("%g", start)
	allocator.reserve(id)
	return id
}

// claimProviderNumber takes the provider tvg-chno when it is free;
// on collision the channel gets the first free number at or after
// firstFree instead of emitting a duplicate guide number.
func (allocator *channelNumberAllocator) claimProviderNumber(tvgChno string, firstFree float64) (id string, collision bool) {
	if tvgChno == "" {
		return allocator.freeNumber(firstFree), false
	}
	if allocator.reserve(tvgChno) {
		return allocator.freeNumber(firstFree), true
	}
	return tvgChno, false
}

// --- XMLTV parsing with charset support (M30) ---

var windows1252High = map[byte]rune{
	0x80: '€', 0x82: '‚', 0x83: 'ƒ', 0x84: '„', 0x85: '…',
	0x86: '†', 0x87: '‡', 0x88: 'ˆ', 0x89: '‰', 0x8A: 'Š',
	0x8B: '‹', 0x8C: 'Œ', 0x8E: 'Ž', 0x91: '‘', 0x92: '’',
	0x93: '“', 0x94: '”', 0x95: '•', 0x96: '–', 0x97: '—',
	0x98: '˜', 0x99: '™', 0x9A: 'š', 0x9B: '›', 0x9C: 'œ',
	0x9E: 'ž', 0x9F: 'Ÿ',
}

// singleByteReader transcodes a single-byte encoding (ISO-8859-1 or
// windows-1252, both common in French EPG feeds) to UTF-8 on the fly.
type singleByteReader struct {
	input   io.Reader
	windows bool
	pending []byte
	err     error
}

func (reader *singleByteReader) Read(p []byte) (int, error) {
	for len(reader.pending) == 0 {
		if reader.err != nil {
			return 0, reader.err
		}
		buf := make([]byte, 4096)
		n, err := reader.input.Read(buf)
		for _, b := range buf[:n] {
			var r rune
			switch {
			case b < 0x80:
				r = rune(b)
			case reader.windows && b >= 0x80 && b <= 0x9F:
				if mapped, ok := windows1252High[b]; ok {
					r = mapped
				} else {
					r = utf8.RuneError
				}
			default:
				r = rune(b) // ISO-8859-1 identity for 0xA0-0xFF
			}
			var encoded [utf8.UTFMax]byte
			size := utf8.EncodeRune(encoded[:], r)
			reader.pending = append(reader.pending, encoded[:size]...)
		}
		reader.err = err
	}
	n := copy(p, reader.pending)
	reader.pending = reader.pending[n:]
	return n, nil
}

func decodeUTF16(input io.Reader, bigEndian bool) (io.Reader, error) {
	content, err := io.ReadAll(input)
	if err != nil {
		return nil, err
	}
	if len(content) >= 2 {
		switch {
		case content[0] == 0xFF && content[1] == 0xFE:
			bigEndian = false
			content = content[2:]
		case content[0] == 0xFE && content[1] == 0xFF:
			bigEndian = true
			content = content[2:]
		}
	}
	units := make([]uint16, 0, len(content)/2)
	for i := 0; i+1 < len(content); i += 2 {
		if bigEndian {
			units = append(units, uint16(content[i])<<8|uint16(content[i+1]))
		} else {
			units = append(units, uint16(content[i+1])<<8|uint16(content[i]))
		}
	}
	return strings.NewReader(string(utf16.Decode(units))), nil
}

// charsetReader is the encoding/xml CharsetReader hook. Without it, a
// guide declaring ISO-8859-1 or windows-1252 is read as UTF-8 and its
// accents are mangled or the whole file is rejected. Unknown charsets
// fall back to identity instead of rejecting the whole guide.
func charsetReader(charset string, input io.Reader) (io.Reader, error) {
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "", "utf-8", "utf8", "us-ascii", "ascii":
		return input, nil
	case "iso-8859-1", "iso8859-1", "iso8859", "iso-8859", "latin1", "latin-1",
		"iso-8859-15", "iso8859-15", "latin9":
		return &singleByteReader{input: input}, nil
	case "windows-1252", "cp1252", "cp-1252", "x-cp1252":
		return &singleByteReader{input: input, windows: true}, nil
	case "utf-16", "utf-16be":
		return decodeUTF16(input, true)
	case "utf-16le":
		return decodeUTF16(input, false)
	default:
		return input, nil
	}
}

var xmlNamedEntities = map[string]string{
	"nbsp": "&#160;", "copy": "&#169;", "reg": "&#174;", "trade": "&#8482;",
	"hellip": "&#8230;", "mdash": "&#8212;", "ndash": "&#8211;",
	"lsquo": "&#8216;", "rsquo": "&#8217;", "ldquo": "&#8220;", "rdquo": "&#8221;",
	"laquo": "&#171;", "raquo": "&#187;", "deg": "&#176;", "plusmn": "&#177;",
	"times": "&#215;", "divide": "&#247;", "euro": "&#8364;", "pound": "&#163;",
	"yen": "&#165;", "cent": "&#162;", "middot": "&#183;", "bull": "&#8226;",
	"agrave": "&#224;", "aacute": "&#225;", "acirc": "&#226;", "ccedil": "&#231;",
	"egrave": "&#232;", "eacute": "&#233;", "ecirc": "&#234;", "euml": "&#235;",
	"icirc": "&#238;", "iuml": "&#239;", "ocirc": "&#244;", "ugrave": "&#249;",
	"ucirc": "&#251;", "Agrave": "&#192;", "Ccedil": "&#199;", "Egrave": "&#200;",
	"Eacute": "&#201;", "Ecirc": "&#202;",
}

var xmlEntityPattern = regexp.MustCompile(`&([A-Za-z][A-Za-z0-9]+);`)

// sanitizeXMLTVBytes repairs the two defects that make encoding/xml
// reject an otherwise usable guide wholesale: HTML named entities
// (&nbsp; and friends, undefined in XML) and raw control characters.
// It is only ever applied after a strict parse has already failed, so
// valid documents are never altered.
func sanitizeXMLTVBytes(body []byte) []byte {
	sanitized := xmlEntityPattern.ReplaceAllFunc(body, func(match []byte) []byte {
		name := string(match[1 : len(match)-1])
		if replacement, ok := xmlNamedEntities[name]; ok {
			return []byte(replacement)
		}
		return match
	})
	return bytes.Map(func(r rune) rune {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
			return -1
		}
		return r
	}, sanitized)
}

// parseXMLTVBytes parses a guide honouring its declared charset, with one
// tolerant retry (see sanitizeXMLTVBytes) before giving up. The original
// strict error is returned when the retry also fails.
func parseXMLTVBytes(body []byte) (XMLTV, error) {
	var xmltv XMLTV
	decoder := xml.NewDecoder(bytes.NewReader(body))
	decoder.CharsetReader = charsetReader
	if err := decoder.Decode(&xmltv); err == nil {
		return xmltv, nil
	} else {
		sanitized := sanitizeXMLTVBytes(body)
		if bytes.Equal(sanitized, body) {
			return XMLTV{}, err
		}
		var retry XMLTV
		retryDecoder := xml.NewDecoder(bytes.NewReader(sanitized))
		retryDecoder.CharsetReader = charsetReader
		if retryErr := retryDecoder.Decode(&retry); retryErr != nil {
			return XMLTV{}, err
		}
		return retry, nil
	}
}

// buildProgramIndex groups programmes by channel ID once per parsed file,
// replacing the per-channel scan of every programme in the file.
func buildProgramIndex(xmltv *XMLTV) {
	xmltv.programsByChannel = make(map[string][]*Program, len(xmltv.Channel))
	for _, program := range xmltv.Program {
		xmltv.programsByChannel[program.Channel] = append(xmltv.programsByChannel[program.Channel], program)
	}
}

// XEPG Daten erstellen
func buildXEPG(background bool) {
	xepgMutex.Lock()
	defer func() {
		xepgMutex.Unlock()
	}()

	if !claimXEPGBuild() {
		return
	}
	// Enter maintenance during core steps

	// Clear streaming URL cache
	saveMapToJSONFile(System.File.URLS, resetStreamingURLS())

	var err error

	var newImagesCache *imgcache.Cache
	newImagesCache, err = imgcache.New(System.Folder.ImagesCache, fmt.Sprintf("%s://%s/images/", System.ServerProtocol.WEB, System.Domain), Settings.CacheImages)
	setImagesCache(newImagesCache)
	if err != nil {
		ShowError(err, 0)
	}

	if Settings.EpgSource == "XEPG" {

		switch background {

		case true:

			go func() {

				createXEPGMapping()
				createXEPGDatabase()
				mapping()
				cleanupXEPG()
				createXMLTVFile()
				createM3UFile()

				showInfo("XEPG:" + fmt.Sprintf("Ready to use"))

				if imgc := imagesCache(); Settings.CacheImages && imgc != nil && claimImageCaching() {

					go func() {

						defer releaseImageCaching()

						showInfo(fmt.Sprintf("Image Caching:Images are cached (%d)", len(imgc.Queue)))

						imgc.Image.Caching()
						imgc.Image.Remove()
						showInfo("Image Caching:Done")

						createXMLTVFile()
						createM3UFile()

					}()

				}

				// Core work is done; exit maintenance
				releaseXEPGBuild()

				// Cache löschen
				resetXMLTVCache()
				runtime.GC()

			}()

		case false:

			createXEPGMapping()
			createXEPGDatabase()
			mapping()
			cleanupXEPG()
			createXMLTVFile()
			createM3UFile()

			// Exit maintenance before long file generation to keep UI responsive
			releaseXEPGBuild()

			go func() {

				if imgc := imagesCache(); Settings.CacheImages && imgc != nil && claimImageCaching() {

					go func() {

						defer releaseImageCaching()

						showInfo(fmt.Sprintf("Image Caching:Images are cached (%d)", len(imgc.Queue)))

						imgc.Image.Caching()
						imgc.Image.Remove()
						showInfo("Image Caching:Done")

						createXMLTVFile()
						createM3UFile()

					}()

				}

				showInfo("XEPG:" + fmt.Sprintf("Ready to use"))

				// Cache löschen
				resetXMLTVCache()
				runtime.GC()

			}()

		}

	} else {

		getLineup()
		releaseXEPGBuild()

	}

}

// Update XEPG data
func updateXEPG(background bool) {

	if !claimXEPGBuild() {
		return
	}

	if Settings.EpgSource == "XEPG" {

		switch background {

		case false:

			createXEPGDatabase()
			mapping()
			cleanupXEPG()

			// Exit maintenance before long file generation to keep UI responsive
			releaseXEPGBuild()

			go func() {

				createXMLTVFile()
				createM3UFile()
				showInfo("XEPG:" + fmt.Sprintf("Ready to use"))

			}()

		case true:
			releaseXEPGBuild()

		}

	} else {

		releaseXEPGBuild()

	}

	// Cache löschen
	resetXMLTVCache()

	return
}

// Mapping Menü für die XMLTV Dateien erstellen
func createXEPGMapping() {
	// Build locally, publish with one swap (C6): mapping readers
	// keep the previous complete XMLTV map during the parse.
	xmltvFiles := getLocalProviderFiles("xmltv")
	var tmpMap = make(map[string]interface{})

	var friendlyDisplayName = func(channel Channel) (displayName string) {
		var dn = channel.DisplayName
		if len(dn) > 0 {
			switch len(dn) {
			case 1:
				displayName = dn[0].Value
			default:
				displayName = fmt.Sprintf("%s (%s)", dn[0].Value, dn[1].Value)
			}
		}

		return
	}

	if len(xmltvFiles) > 0 {

		// For multiple large files, process in parallel for better performance
		if len(xmltvFiles) > 1 {
			showInfo("XEPG:" + fmt.Sprintf("Processing %d XMLTV files in parallel", len(xmltvFiles)))
		}

		for i := len(xmltvFiles) - 1; i >= 0; i-- {

			var file = xmltvFiles[i]

			var err error
			var fileID = strings.TrimSuffix(getFilenameFromPath(file), path.Ext(getFilenameFromPath(file)))
			showInfo("XEPG:" + "Parse XMLTV file: " + getProviderParameter(fileID, "xmltv", "name"))

			//xmltv, err = getLocalXMLTV(file)
			var xmltv XMLTV
			err = getLocalXMLTV(file, &xmltv)
			if err != nil {
				xmltvFiles = append(xmltvFiles[:i], xmltvFiles[i+1:]...)
				var errMsg = err.Error()
				err = errors.New(getProviderParameter(fileID, "xmltv", "name") + ": " + errMsg)
				ShowError(err, 000)
				continue
			}

			// XML Parsen (Provider Datei)
			if err == nil {
				// Daten aus der XML Datei in eine temporäre Map schreiben
				var xmltvMap = make(map[string]interface{}, len(xmltv.Channel)) // Pre-allocate
				var skippedChannels int

				for _, c := range xmltv.Channel {
					if c.ID == "" {
						skippedChannels++
						continue
					}
					if _, exists := xmltvMap[c.ID]; exists {
						// Duplicate channel ID in the guide: keep the
						// first definition instead of silently letting
						// the last one win.
						skippedChannels++
						continue
					}
					var channel = make(map[string]interface{}, 4) // Pre-allocate

					channel["id"] = c.ID
					channel["display-name"] = friendlyDisplayName(*c)
					channel["icon"] = imageURL(c.Icon.Src)
					channel["active"] = c.Active

					xmltvMap[c.ID] = channel

				}

				if skippedChannels > 0 {
					showInfo(fmt.Sprintf("XEPG:%s: skipped %d duplicate or empty channel IDs", getProviderParameter(fileID, "xmltv", "name"), skippedChannels))
				}

				tmpMap[getFilenameFromPath(file)] = xmltvMap

			}

		}

		// tmpMap is published below, after the dummy entry is added.

	} else {

		if System.ConfigurationWizard == false {
			showWarning(1007)
		}

	}

	// Auswahl für den Dummy erstellen
	var dummy = make(map[string]interface{})
	var times = []string{"30", "60", "90", "120", "180", "240", "360", "PPV"}

	for _, i := range times {

		var dummyChannel = make(map[string]string)
		if i == "PPV" {
			dummyChannel["display-name"] = "PPV Event"
			dummyChannel["id"] = "PPV"
		} else {
			dummyChannel["display-name"] = i + " Minutes"
			dummyChannel["id"] = i + "_Minutes"
		}
		dummyChannel["icon"] = ""

		dummy[dummyChannel["id"]] = dummyChannel

	}

	tmpMap["Threadfin Dummy"] = dummy

	dataMutex.Lock()
	Data.XMLTV.Files = xmltvFiles
	Data.XMLTV.Mapping = tmpMap
	dataMutex.Unlock()

	return
}

// channelMatchKey is the key historically used to pair an XEPG channel
// with a stream for URL refresh: tvg-id, falling back to tvg-name.
func channelMatchKey(tvgID, tvgName string) string {
	if tvgID != "" {
		return tvgID
	}
	return tvgName
}

// uniqueURLRewrites decides which stored channel URLs may be refreshed
// from the current playlist (M25). A key shared by several streams
// (backup channels carrying the same tvg-id) or by several stored
// channels is ambiguous: rewriting every stored channel to the last
// stream seen collapsed backups onto one URL, after which duplicate
// removal deleted them. Only keys unique on both sides are rewritten;
// ambiguous keys are left untouched and counted for the log. Empty keys
// never match.
func uniqueURLRewrites(streams []M3UChannelStructXEPG, dbChannels map[string]XEPGChannelStruct) (rewrites map[string]string, ambiguous int) {
	streamCounts := make(map[string]int)
	streamURLs := make(map[string]string)
	for _, stream := range streams {
		key := channelMatchKey(stream.TvgID, stream.TvgName)
		if key == "" {
			continue
		}
		streamCounts[key]++
		streamURLs[key] = stream.URL
	}
	dbCounts := make(map[string]int)
	for _, channel := range dbChannels {
		key := channelMatchKey(channel.TvgID, channel.TvgName)
		if key == "" {
			continue
		}
		dbCounts[key]++
	}
	rewrites = make(map[string]string)
	for key, url := range streamURLs {
		if dbCounts[key] == 0 {
			continue
		}
		if streamCounts[key] == 1 && dbCounts[key] == 1 {
			rewrites[key] = url
		} else {
			ambiguous++
		}
	}
	return rewrites, ambiguous
}

// channelIdentityIndex holds fallback identities for channels whose
// primary hash no longer matches (M26): provider URL rotation, tvg-id
// change, or the provider being removed and re-added under a new file ID
// all change the hash and used to orphan the stored channel (mapping,
// number, backups lost, old entry deleted by cleanup in the same
// refresh). A fallback key only resolves when it is unique in the
// database AND unique among the incoming streams, so backup channels
// sharing a tvg-id or a name are never merged by guessing.
type channelIdentityIndex struct {
	byUUID      map[string]XEPGChannelStruct
	byURL       map[string]XEPGChannelStruct
	byTvgID     map[string]XEPGChannelStruct
	byNameGroup map[string]XEPGChannelStruct
}

func identityNameGroupKey(name, group string) string {
	if normalizeEPGKey(name) == "" {
		return ""
	}
	return normalizeEPGKey(name) + "\x00" + normalizeEPGKey(group)
}

func buildChannelIdentityIndex(dbChannels map[string]XEPGChannelStruct, streams []M3UChannelStructXEPG) *channelIdentityIndex {
	incoming := map[string]map[string]int{
		"uuid": {}, "url": {}, "tvgid": {}, "namegroup": {},
	}
	for _, stream := range streams {
		if stream.UUIDValue != "" {
			incoming["uuid"][stream.UUIDValue]++
		}
		if url := strings.TrimSpace(stream.URL); url != "" {
			incoming["url"][url]++
		}
		if key := normalizeEPGKey(stream.TvgID); key != "" {
			incoming["tvgid"][key]++
		}
		if key := identityNameGroupKey(stream.TvgName, stream.GroupTitle); key != "" {
			incoming["namegroup"][key]++
		}
	}

	index := &channelIdentityIndex{
		byUUID:      make(map[string]XEPGChannelStruct),
		byURL:       make(map[string]XEPGChannelStruct),
		byTvgID:     make(map[string]XEPGChannelStruct),
		byNameGroup: make(map[string]XEPGChannelStruct),
	}
	ambiguous := map[string]map[string]bool{
		"uuid": {}, "url": {}, "tvgid": {}, "namegroup": {},
	}
	add := func(kind string, target map[string]XEPGChannelStruct, key string, channel XEPGChannelStruct) {
		if key == "" || incoming[kind][key] != 1 || ambiguous[kind][key] {
			return
		}
		if _, exists := target[key]; exists {
			delete(target, key)
			ambiguous[kind][key] = true
			return
		}
		target[key] = channel
	}
	for _, channel := range dbChannels {
		add("uuid", index.byUUID, channel.UUIDValue, channel)
		add("url", index.byURL, strings.TrimSpace(channel.URL), channel)
		add("tvgid", index.byTvgID, normalizeEPGKey(channel.TvgID), channel)
		add("namegroup", index.byNameGroup, identityNameGroupKey(channel.TvgName, channel.GroupTitle), channel)
	}
	return index
}

// lookup finds the stored channel for a stream whose hash did not match,
// strongest identity first: UUID, then exact URL, then tvg-id
// (case/accent-insensitive), then name+group. Channels already claimed
// by another stream in this refresh, channels whose stored URL is now
// in the inactive list, and candidates carrying a different UUID are
// never taken.
func (index *channelIdentityIndex) lookup(stream M3UChannelStructXEPG, claimed map[string]bool, inactiveURLs map[string]bool) (XEPGChannelStruct, bool) {
	candidates := []struct {
		target map[string]XEPGChannelStruct
		key    string
	}{
		{index.byUUID, stream.UUIDValue},
		{index.byURL, strings.TrimSpace(stream.URL)},
		{index.byTvgID, normalizeEPGKey(stream.TvgID)},
		{index.byNameGroup, identityNameGroupKey(stream.TvgName, stream.GroupTitle)},
	}
	for _, candidate := range candidates {
		if candidate.key == "" {
			continue
		}
		channel, ok := candidate.target[candidate.key]
		if !ok {
			continue
		}
		if claimed[channel.XEPG] || inactiveURLs[channel.URL] {
			continue
		}
		if stream.UUIDValue != "" && channel.UUIDValue != "" && stream.UUIDValue != channel.UUIDValue {
			continue
		}
		return channel, true
	}
	return XEPGChannelStruct{}, false
}

func inactiveStreamURLSet() map[string]bool {
	inactive := snapshotStreamsInactive()
	urls := make(map[string]bool, len(inactive))
	for _, channel := range inactive {
		chMap, ok := channel.(map[string]interface{})
		if !ok {
			continue
		}
		if url, ok := chMap["url"].(string); ok {
			urls[url] = true
		}
	}
	return urls
}

// XEPG Datenbank erstellen / aktualisieren
func createXEPGDatabase() (err error) {

	// Copy-on-write (C6): the rebuild mutates a local channel map
	// and publishes it at each save point; lineup/M3U/UI readers
	// keep the previous complete database during the rebuild.
	cacheActive := make([]string, 0, System.UnfilteredChannelLimit)
	defer func() {
		dataMutex.Lock()
		Data.Cache.Streams.Active = cacheActive
		dataMutex.Unlock()
	}()

	// Clear streaming URL cache
	saveMapToJSONFile(System.File.URLS, resetStreamingURLS())

	channels, err := loadJSONFileToMap(System.File.XEPG)
	if err != nil {
		ShowError(err, 1004)
		return err
	}
	if channels == nil {
		// A database file containing JSON null loads as a nil map;
		// proceeding would panic on assignment or save the nil back
		// over the file. Refuse and keep the file untouched.
		return fmt.Errorf("XEPG database is null, keeping the existing file untouched")
	}

	settings, err := loadJSONFileToMap(System.File.Settings)
	if err != nil {
		return err
	}
	if len(settings) == 0 {
		return fmt.Errorf("settings file is empty, keeping previous settings and XEPG database untouched")
	}
	settings_json, _ := json.Marshal(settings)
	var loadedSettings SettingsStruct
	if err := json.Unmarshal(settings_json, &loadedSettings); err != nil {
		return err
	}
	settingsFilesMutex.Lock()
	Settings = loadedSettings
	settingsFilesMutex.Unlock()

	// Remove duplicate channels from existing XEPG database based on new hash logic
	removeDuplicateChannels(channels)

	// Decode the active streams once; every phase below reuses them
	// instead of re-marshalling each stream per lookup.
	activeStreams := snapshotStreamsActive()
	streams := make([]M3UChannelStructXEPG, 0, len(activeStreams))
	for _, dsa := range activeStreams {
		var m3uChannel M3UChannelStructXEPG
		if err = json.Unmarshal([]byte(mapToJSON(dsa)), &m3uChannel); err != nil {
			return err
		}
		if m3uChannel.TvgName == "" {
			m3uChannel.TvgName = m3uChannel.Name
		}
		streams = append(streams, m3uChannel)
	}

	// Decode the stored channels once, same reason.
	dbChannels := make(map[string]XEPGChannelStruct, len(channels))
	for id, dxc := range channels {
		var xepgChannel XEPGChannelStruct
		if err = json.Unmarshal([]byte(mapToJSON(dxc)), &xepgChannel); err != nil {
			return err
		}
		if xepgChannel.TvgName == "" {
			xepgChannel.TvgName = xepgChannel.Name
		}
		dbChannels[id] = xepgChannel
	}

	// Refresh stored URLs from the playlist, but only where the pairing
	// key is unique on both sides (M25: backup channels sharing a
	// tvg-id must keep their own URLs).
	rewrites, ambiguousKeys := uniqueURLRewrites(streams, dbChannels)
	if ambiguousKeys > 0 {
		showInfo(fmt.Sprintf("XEPG:Skipped URL refresh for %d ambiguous tvg-id/name keys (backup channels keep their own URLs)", ambiguousKeys))
		for _, stale := range staleAmbiguousURLChannels(streams, dbChannels) {
			showInfo(fmt.Sprintf("XEPG:Ambiguous URL refresh, stored URL no longer in playlist for %s; left unchanged, manual check advised", stale))
		}
	}
	urlsChanged := false
	for id, xepgChannel := range dbChannels {
		if url, ok := rewrites[channelMatchKey(xepgChannel.TvgID, xepgChannel.TvgName)]; ok && xepgChannel.URL != url {
			xepgChannel.URL = url
			dbChannels[id] = xepgChannel
			channels[id] = xepgChannel
			urlsChanged = true
		}
	}
	if urlsChanged {
		publishXEPGChannels(channels)
		if err = saveMapToJSONFile(System.File.XEPG, channels); err != nil {
			ShowError(err, 000)
			return err
		}
	}

	// Never reissue an x-ID (F9): allocation starts above every ID in
	// the database AND above the persisted high-water mark, so an ID
	// freed by duplicate removal earlier in this refresh, by cleanup
	// expiry or by manual deletion never lands on a different channel.
	// Jellyfin favorites/guide entries key on channelID="x-ID.<n>".
	nextXEPGID := loadXEPGNextID(channels)
	createNewID := func() string {
		for {
			id := "x-ID." + strconv.FormatInt(int64(nextXEPGID), 10)
			nextXEPGID++
			if _, ok := channels[id]; !ok {
				return id
			}
		}
	}

	showInfo("XEPG:" + "Update database")

	// Delete channels with missing channel numbers, reserve every number
	// in use, and renumber pre-existing duplicates (M31) so the emitted
	// guide never carries two channels with the same ID. Active channels
	// keep their number in priority; order is deterministic.
	allocator := newChannelNumberAllocator()
	sortedIDs := make([]string, 0, len(dbChannels))
	for id := range dbChannels {
		sortedIDs = append(sortedIDs, id)
	}
	sort.Slice(sortedIDs, func(i, j int) bool {
		// Present, active channels keep their number first; a
		// quarantined channel still reserves its number (so restoration
		// is intact), but loses a duplicate-number dispute against a
		// channel that is actually here.
		priI := dbChannels[sortedIDs[i]].XActive && !channelInQuarantine(dbChannels[sortedIDs[i]])
		priJ := dbChannels[sortedIDs[j]].XActive && !channelInQuarantine(dbChannels[sortedIDs[j]])
		if priI != priJ {
			return priI
		}
		return sortedIDs[i] < sortedIDs[j]
	})
	for _, id := range sortedIDs {
		xepgChannel := dbChannels[id]
		if len(xepgChannel.XChannelID) == 0 {
			delete(dbChannels, id)
			delete(channels, id)
			continue
		}
		if allocator.reserve(xepgChannel.XChannelID) {
			duplicate := xepgChannel.XChannelID
			xepgChannel.XChannelID = allocator.freeNumber(Settings.MappingFirstChannel)
			xepgChannel.TvgChno = xepgChannel.XChannelID
			dbChannels[id] = xepgChannel
			channels[id] = xepgChannel
			showInfo(fmt.Sprintf("XEPG:Duplicate channel number %s on %s (%s), renumbered to %s", duplicate, id, xepgChannel.XName, xepgChannel.XChannelID))
		}
	}

	// Primary identity map (hash) plus fallback identities (M26) and the
	// shared indexes, all built once for the whole refresh (M29).
	xepgChannelsValuesMap := make(map[string]XEPGChannelStruct, len(dbChannels))
	for _, channel := range dbChannels {
		hash := channelIdentityHash(channel.URL, channel.TvgID, channel.FileM3UID)
		// Duplicate entries for one stream (F7): a mapped active
		// channel, possibly quarantined, always wins over an
		// inactive duplicate created while its identity did not
		// match, so restoration is deterministic instead of
		// map-iteration luck. The inactive duplicate stays stored
		// and harmless; it is never emitted.
		if existing, ok := xepgChannelsValuesMap[hash]; ok && existing.XActive && !channel.XActive {
			continue
		}
		xepgChannelsValuesMap[hash] = channel
	}
	identityIndex := buildChannelIdentityIndex(dbChannels, streams)
	inactiveURLs := inactiveStreamURLSet()
	filters := decodeFilters()
	xmltvIndex := buildXMLTVChannelIndex(snapshotXMLTVMapping())
	claimed := make(map[string]bool)

	for _, m3uChannel := range streams {
		var channelExists = false
		var channelHasUUID = false
		var currentXEPGID string

		m3uChannelHash := channelIdentityHash(m3uChannel.URL, m3uChannel.TvgID, m3uChannel.FileM3UID)
		cacheActive = append(cacheActive, m3uChannelHash)

		if val, ok := xepgChannelsValuesMap[m3uChannelHash]; ok {
			channelExists = true
			currentXEPGID = val.XEPG
			channelHasUUID = len(m3uChannel.UUIDValue) > 0
		} else if val, ok := identityIndex.lookup(m3uChannel, claimed, inactiveURLs); ok {
			// Hash changed (URL rotation, tvg-id change, provider
			// re-added) but a unique fallback identity matched: keep
			// the stored channel, its number and its mapping.
			channelExists = true
			currentXEPGID = val.XEPG
			channelHasUUID = len(m3uChannel.UUIDValue) > 0 && m3uChannel.UUIDValue == val.UUIDValue
			showInfo(fmt.Sprintf("XEPG:Channel %s (%s) matched by fallback identity after provider change", currentXEPGID, val.XName))
		}

		switch channelExists {

		case true:
			claimed[currentXEPGID] = true
			xepgChannel := dbChannels[currentXEPGID]

			// A quarantined channel that reappears is restored intact
			// (M26): same stored entry, mapping and number, stamp
			// cleared. Its number was reserved for the whole quarantine
			// (the allocator reserves every stored channel), so no new
			// channel could take it meanwhile.
			if channelInQuarantine(xepgChannel) {
				showInfo(fmt.Sprintf("XEPG:Channel %s (%s) reappeared, restored from quarantine", currentXEPGID, xepgChannel.XName))
				xepgChannel.QuarantineSince = 0
			}

			// Identity fields always follow the provider, including for
			// manually deactivated channels: without this, cleanup
			// recomputes the old hash, finds no matching stream and
			// deletes a deactivated channel whose URL merely rotated.
			// Activation, mapping, number and names are not touched here.
			xepgChannel.URL = m3uChannel.URL
			xepgChannel.FileM3UID = m3uChannel.FileM3UID
			xepgChannel.FileM3UName = m3uChannel.FileM3UName
			xepgChannel.FileM3UPath = m3uChannel.FileM3UPath
			xepgChannel.GroupTitle = m3uChannel.GroupTitle
			if m3uChannel.TvgID != "" {
				xepgChannel.TvgID = m3uChannel.TvgID
			}
			if len(m3uChannel.UUIDValue) > 0 {
				xepgChannel.UUIDKey = m3uChannel.UUIDKey
				xepgChannel.UUIDValue = m3uChannel.UUIDValue
			}
			// Live is recomputed in both directions (M28): a channel
			// the provider no longer flags as a live event stops being
			// treated as one.
			xepgChannel.Live = m3uChannel.LiveEvent == "true"
			xepgChannel.ChannelUniqueID = m3uChannelHash

			if !xepgChannel.XActive {
				// Respect manual deactivation; identity was refreshed
				// above so the channel survives cleanup.
				dbChannels[currentXEPGID] = xepgChannel
				channels[currentXEPGID] = xepgChannel
				continue
			}

			// Update channel name - for Live Events, allow name updates even without UUID
			if channelHasUUID {
				if xepgChannel.XUpdateChannelName || strings.Contains(xepgChannel.TvgID, "threadfin-") {
					xepgChannel.XName = m3uChannel.Name
					xepgChannel.TvgName = m3uChannel.TvgName
				} else if m3uChannel.LiveEvent == "true" {
					programData, _ := getProgramData(xepgChannel)
					if len(programData.Program) <= 3 {
						xepgChannel.XName = m3uChannel.Name
						xepgChannel.TvgName = m3uChannel.TvgName
					}
				}
			} else if m3uChannel.LiveEvent == "true" {
				xepgChannel.XName = m3uChannel.Name
				xepgChannel.TvgName = m3uChannel.TvgName
			}

			// Dummy PPV guide only when the live channel has no real
			// mapping (M28): a manual mapping to a sparse real EPG is
			// never overwritten.
			if xepgChannel.Live && !hasRealMapping(xepgChannel) {
				programData, _ := getProgramData(xepgChannel)
				if shouldApplyDummyPPV(xepgChannel, true, len(programData.Program)) {
					showInfo(fmt.Sprintf("XEPG: Updating Live Event channel to use Live EPG: %s", xepgChannel.XName))
					xepgChannel.XmltvFile = "Threadfin Dummy"
					xepgChannel.XMapping = "PPV"
				}
			}

			if xepgChannel.XUpdateChannelIcon {
				xepgChannel.TvgLogo = imageURL(m3uChannel.TvgLogo)
			}

			dbChannels[currentXEPGID] = xepgChannel
			channels[currentXEPGID] = xepgChannel

		case false:
			// Neuer Kanal
			var firstFreeNumber float64 = Settings.MappingFirstChannel
			for _, filter := range filters {
				if m3uChannel.GroupTitle == filter.Filter {
					startNum, _ := strconv.ParseFloat(filter.StartingNumber, 64)
					firstFreeNumber = startNum
				}
			}

			var xepg = createNewID()
			// Provider number is taken only when free (M31).
			xChannelID, collision := allocator.claimProviderNumber(m3uChannel.TvgChno, firstFreeNumber)
			if collision {
				showInfo(fmt.Sprintf("XEPG:Provider channel number %s for %s already in use, assigned %s", m3uChannel.TvgChno, m3uChannel.Name, xChannelID))
			}

			var newChannel XEPGChannelStruct
			newChannel.FileM3UID = m3uChannel.FileM3UID
			newChannel.FileM3UName = m3uChannel.FileM3UName
			newChannel.FileM3UPath = m3uChannel.FileM3UPath
			newChannel.Values = m3uChannel.Values
			newChannel.GroupTitle = m3uChannel.GroupTitle
			newChannel.Name = m3uChannel.Name
			newChannel.TvgID = m3uChannel.TvgID
			newChannel.TvgLogo = m3uChannel.TvgLogo
			newChannel.TvgName = m3uChannel.TvgName
			newChannel.URL = m3uChannel.URL
			newChannel.Live, _ = strconv.ParseBool(m3uChannel.LiveEvent)
			newChannel.XGroupTitle = m3uChannel.GroupTitle

			if file, channelID, ok := xmltvIndex.lookup(m3uChannel.TvgID); ok {
				newChannel.XCategory = applyFilterCategory(newChannel.GroupTitle, newChannel.XCategory, filters, false)
				newChannel.XmltvFile = file
				newChannel.XMapping = channelID
				newChannel.XActive = true
				showInfo(fmt.Sprintf("XEPG:New channel created (active): %s (%s)", newChannel.Name, newChannel.XGroupTitle))
			}

			if newChannel.Live && !hasRealMapping(newChannel) {
				programData, _ := getProgramData(newChannel)
				if shouldApplyDummyPPV(newChannel, true, len(programData.Program)) {
					newChannel.XmltvFile = "Threadfin Dummy"
					newChannel.XMapping = "PPV"
					newChannel.XActive = true
					showInfo(fmt.Sprintf("XEPG:New live channel created (active): %s (%s)", newChannel.Name, newChannel.XGroupTitle))
				}
			}

			if len(m3uChannel.UUIDKey) > 0 {
				newChannel.UUIDKey = m3uChannel.UUIDKey
				newChannel.UUIDValue = m3uChannel.UUIDValue
			}

			newChannel.XName = m3uChannel.Name
			newChannel.XEPG = xepg
			newChannel.TvgChno = xChannelID
			newChannel.XChannelID = xChannelID
			newChannel.ChannelUniqueID = m3uChannelHash
			channels[xepg] = newChannel
			dbChannels[xepg] = newChannel
			xepgChannelsValuesMap[m3uChannelHash] = newChannel
			claimed[xepg] = true

		}
	}

	showInfo("XEPG:" + "Save DB file")

	publishXEPGChannels(channels)
	err = saveMapToJSONFile(System.File.XEPG, channels)
	if err != nil {
		return
	}
	if err := saveXEPGNextID(nextXEPGID); err != nil {
		ShowError(fmt.Errorf("XEPG:could not persist next channel ID counter: %w", err), 000)
	}

	return
}

// backupStreamIndex indexes active streams by name for backup-channel
// resolution, built once per mapping pass. The previous code re-scanned
// and re-decoded every active stream for every channel carrying a backup
// name. Exact names win; a case/accent-insensitive match is used only
// when it is unambiguous. Duplicate exact names keep the historical
// last-stream-wins behaviour.
type backupStreamIndex struct {
	exact      map[string]*BackupStream
	normalized map[string]*BackupStream
	ambiguous  map[string]bool
}

func buildBackupStreamIndex() *backupStreamIndex {
	index := &backupStreamIndex{
		exact:      make(map[string]*BackupStream),
		normalized: make(map[string]*BackupStream),
		ambiguous:  make(map[string]bool),
	}
	normalizedNames := make(map[string]string)
	for _, stream := range snapshotStreamsActive() {
		var m3uChannel M3UChannelStructXEPG
		if err := json.Unmarshal([]byte(mapToJSON(stream)), &m3uChannel); err != nil {
			continue
		}
		if m3uChannel.TvgName == "" {
			m3uChannel.TvgName = m3uChannel.Name
		}
		name := strings.TrimSpace(m3uChannel.TvgName)
		if name == "" {
			continue
		}
		backup := &BackupStream{PlaylistID: m3uChannel.FileM3UID, URL: m3uChannel.URL}
		index.exact[name] = backup
		key := normalizeEPGKey(name)
		if previous, exists := normalizedNames[key]; exists && previous != name {
			index.ambiguous[key] = true
		} else {
			normalizedNames[key] = name
			index.normalized[key] = backup
		}
	}
	return index
}

func (index *backupStreamIndex) lookup(name string) *BackupStream {
	name = strings.TrimSpace(name)
	if name == "" || name == "-" || index == nil {
		return nil
	}
	if backup, ok := index.exact[name]; ok {
		return backup
	}
	key := normalizeEPGKey(name)
	if index.ambiguous[key] {
		return nil
	}
	return index.normalized[key]
}

// Kanäle automatisch zuordnen und das Mapping überprüfen
func mapping() (err error) {
	// Mutate a snapshot clone, publish at the end (C6).
	channels := snapshotXEPGChannels()
	dataMutex.RLock()
	cacheActiveCount := len(Data.Cache.Streams.Active)
	dataMutex.RUnlock()
	if xepgWipeGuardBlocked(len(channels), cacheActiveCount, channels == nil) {
		return fmt.Errorf("XEPG mapping aborted: no active streams collected while the database holds %d channels, keeping the existing mapping untouched", len(channels))
	}
	showInfo("XEPG:" + "Map channels")

	filters := decodeFilters()
	xmltvMapping := snapshotXMLTVMapping()
	xmltvIndex := buildXMLTVChannelIndex(xmltvMapping)
	var backupIndex *backupStreamIndex // built lazily, only if a channel names a backup

	// Guide remap candidates (F9): active channels whose stored guide
	// mapping no longer resolves in the provider XMLTV (provider renamed
	// the guide ID while the stream was fallback-matched). Counted by
	// normalized tvg-id first: remapping only happens when the match is
	// unique on the channel side too, never by guessing between backups.
	guideRemapNeed := make(map[string]int)
	for _, dxc := range channels {
		var candidate XEPGChannelStruct
		if err := json.Unmarshal([]byte(mapToJSON(dxc)), &candidate); err != nil {
			continue
		}
		if candidate.XActive && !candidate.XHideChannel && !channelInQuarantine(candidate) &&
			hasRealMapping(candidate) && !mappingResolves(xmltvMapping, candidate) {
			if key := normalizeEPGKey(candidate.TvgID); key != "" {
				guideRemapNeed[key]++
			}
		}
	}

	for xepg, dxc := range channels {

		var xepgChannel XEPGChannelStruct
		err = json.Unmarshal([]byte(mapToJSON(dxc)), &xepgChannel)
		if err != nil {
			return
		}

		if xepgChannel.TvgName == "" {
			xepgChannel.TvgName = xepgChannel.Name
		}

		// Quarantined channels are absent from the provider: leave
		// their mapping exactly as stored until they reappear or the
		// quarantine expires (M26). No auto-mapping, no dummy PPV, no
		// backup resolution against streams that are not theirs.
		if channelInQuarantine(xepgChannel) {
			continue
		}

		if (xepgChannel.XBackupChannel1 != "" && xepgChannel.XBackupChannel1 != "-") || (xepgChannel.XBackupChannel2 != "" && xepgChannel.XBackupChannel2 != "-") || (xepgChannel.XBackupChannel3 != "" && xepgChannel.XBackupChannel3 != "-") {
			if backupIndex == nil {
				backupIndex = buildBackupStreamIndex()
			}
			if backup := backupIndex.lookup(xepgChannel.XBackupChannel1); backup != nil {
				xepgChannel.BackupChannel1 = backup
			}
			if backup := backupIndex.lookup(xepgChannel.XBackupChannel2); backup != nil {
				xepgChannel.BackupChannel2 = backup
			}
			if backup := backupIndex.lookup(xepgChannel.XBackupChannel3); backup != nil {
				xepgChannel.BackupChannel3 = backup
			}
		}

		// Auto-mapping for inactive, unmapped channels. "-" left by a
		// previous failed attempt is retried (M27): a channel created
		// before its XMLTV source existed, or before the provider
		// published its tvg-id, maps as soon as a match appears instead
		// of staying unmapped forever. Matching is case/accent
		// insensitive when unambiguous. A successful auto-map activates
		// the channel, exactly like the new-channel path; an active
		// channel left unmapped by hand is never touched (shouldAutoMap).
		if shouldAutoMap(xepgChannel) {
			if file, channelID, ok := xmltvIndex.lookup(xepgChannel.TvgID); ok {
				xepgChannel.XCategory = applyFilterCategory(xepgChannel.GroupTitle, xepgChannel.XCategory, filters, false)
				xepgChannel.XmltvFile = file
				xepgChannel.XMapping = channelID
				xepgChannel.XActive = true
				showInfo(fmt.Sprintf("XEPG:Auto-mapped channel %s (%s) to %s/%s and activated it", xepg, xepgChannel.XName, file, channelID))
			} else {
				xepgChannel.XmltvFile = "-"
				xepgChannel.XMapping = "-"
			}
			channels[xepg] = xepgChannel
		}

		// Überprüfen, ob die zugeordneten XMLTV Dateien und Kanäle noch existieren.
		if xepgChannel.XActive && !xepgChannel.XHideChannel {

			var mapping = xepgChannel.XMapping
			var file = xepgChannel.XmltvFile

			// Category from the group filter, unless the mapped XMLTV
			// channel no longer exists (then the mapping is left as-is
			// for the user to fix, as before).
			mappingExists := mappingResolves(xmltvMapping, xepgChannel)
			if !mappingExists && hasRealMapping(xepgChannel) {
				// Broken real mapping (F9): try to re-resolve by
				// normalized tvg-id, unique on both sides only. An
				// active channel left unmapped by hand ("-") is a
				// manual choice and is never forced here; ambiguity
				// leaves the mapping untouched and is logged by name
				// at guide generation.
				key := normalizeEPGKey(xepgChannel.TvgID)
				if key != "" && guideRemapNeed[key] == 1 {
					if newFile, newMapping, ok := xmltvIndex.lookup(xepgChannel.TvgID); ok {
						showInfo(fmt.Sprintf("XEPG:Guide mapping for %s (%s) no longer resolves (%s/%s), remapped by tvg-id to %s/%s", xepg, xepgChannel.XName, file, mapping, newFile, newMapping))
						xepgChannel.XmltvFile = newFile
						xepgChannel.XMapping = newMapping
						file = newFile
						mapping = newMapping
						mappingExists = true
					}
				}
			}
			if mappingExists {
				xepgChannel.XCategory = applyFilterCategory(xepgChannel.GroupTitle, xepgChannel.XCategory, filters, true)
			}

			if len(xepgChannel.XmltvFile) == 0 {
				xepgChannel.XmltvFile = "-"
			}

			if len(xepgChannel.XMapping) == 0 {
				xepgChannel.XMapping = "-"
			}

			channels[xepg] = xepgChannel

		}

	}

	publishXEPGChannels(channels)
	err = saveMapToJSONFile(System.File.XEPG, channels)
	if err != nil {
		return
	}

	return
}

// compressGZIPFileAtomic compresses sourcePath onto targetPath via a
// temporary file in the same directory, renamed into place only once the
// gzip stream is fully written and closed. Readers of the .gz therefore
// always see either the previous complete guide or the new one, and
// close/flush errors are reported instead of dropped (M24).
func compressGZIPFileAtomic(sourcePath, targetPath string) (err error) {
	in, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer in.Close()

	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(targetPath)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	perm := os.FileMode(0644)
	if info, statErr := os.Stat(targetPath); statErr == nil {
		perm = info.Mode().Perm()
	}
	if err = tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}

	gw := gzip.NewWriter(tmp)
	if _, err = io.Copy(gw, in); err != nil {
		gw.Close()
		tmp.Close()
		return err
	}
	if err = gw.Close(); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmpName, targetPath); err != nil {
		return err
	}
	if d, openErr := os.Open(dir); openErr == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

func xmlAttrEscape(value string) string {
	var buf bytes.Buffer
	xml.EscapeText(&buf, []byte(value))
	return buf.String()
}

// channelEmittedInGuide is the single predicate deciding whether a
// channel appears in the generated guide; programmes are emitted for
// exactly the same set (previously programmes could be emitted for a
// channel that had been omitted).
func channelEmittedInGuide(channel XEPGChannelStruct) bool {
	if !channel.XActive || channel.XHideChannel || channelInQuarantine(channel) {
		return false
	}
	return channel.XName != "" || (Settings.XepgReplaceChannelTitle && channel.XMapping == "PPV")
}

// XMLTV Datei erstellen
func createXMLTVFile() (err error) {

	// Local inventory (was shared Data.Cache slices raced by
	// concurrent guide generations, C6).
	imagesCacheFiles := []string{}

	files, err := os.ReadDir(System.Folder.ImagesCache)
	if err == nil {

		for _, file := range files {

			if indexOfString(file.Name(), imagesCacheFiles) == -1 {
				imagesCacheFiles = append(imagesCacheFiles, file.Name())
			}

		}

	}
	_ = imagesCacheFiles

	dataMutex.RLock()
	xmltvFileCount := len(Data.XMLTV.Files)
	dataMutex.RUnlock()
	if xmltvFileCount == 0 && len(snapshotStreamsActive()) == 0 {
		// Nothing to generate from: keep the previous guide and the
		// channel database untouched instead of wiping the database in
		// memory (a later save would have persisted the wipe).
		showInfo("XEPG:" + "No XMLTV files and no active streams, keeping the existing guide")
		return nil
	}

	showInfo("XEPG:" + fmt.Sprintf("Create XMLTV file (%s)", System.File.XML))

	// Stream the guide to a temporary file in the same directory and
	// rename it over the served file only once complete (M24): a
	// Plex/Jellyfin fetch during generation keeps reading the previous
	// complete guide, and the gzip step below can never compress a
	// still-buffered, truncated XML file.
	dir := filepath.Dir(System.File.XML)
	xmlFile, err := os.CreateTemp(dir, "."+filepath.Base(System.File.XML)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := xmlFile.Name()
	published := false
	defer func() {
		xmlFile.Close()
		if !published {
			os.Remove(tmpPath)
		}
	}()

	perm := os.FileMode(0644)
	if info, statErr := os.Stat(System.File.XML); statErr == nil {
		perm = info.Mode().Perm()
	}
	if err = xmlFile.Chmod(perm); err != nil {
		return err
	}

	writer := bufio.NewWriterSize(xmlFile, 1<<20) // 1MB buffer

	var generator = System.Name
	var source string
	if System.Branch == "main" {
		source = fmt.Sprintf("%s - %s", System.Name, System.Version)
	} else {
		source = fmt.Sprintf("%s - %s.%s", System.Name, System.Version, System.Build)
	}

	if _, err = writer.WriteString(xml.Header); err != nil {
		return err
	}
	// Standard XMLTV root attributes instead of non-schema
	// <generator>/<source> child elements.
	if _, err = writer.WriteString(fmt.Sprintf("<tv generator-info-name=\"%s\" source-info-name=\"%s\">\n", xmlAttrEscape(generator), xmlAttrEscape(source))); err != nil {
		return err
	}

	type channelEntry struct {
		ch XEPGChannelStruct
	}
	var entries []channelEntry

	for _, dxc := range snapshotXEPGChannels() {
		var xepgChannel XEPGChannelStruct
		if err := json.Unmarshal([]byte(mapToJSON(dxc)), &xepgChannel); err == nil {
			if xepgChannel.TvgName == "" {
				xepgChannel.TvgName = xepgChannel.Name
			}
			if xepgChannel.XName == "" {
				xepgChannel.XName = xepgChannel.TvgName
			}
			entries = append(entries, channelEntry{ch: xepgChannel})
		}
	}

	sort.SliceStable(entries, func(i, j int) bool {
		chI := entries[i].ch.TvgChno
		chJ := entries[j].ch.TvgChno

		numI, errI := strconv.ParseFloat(chI, 64)
		numJ, errJ := strconv.ParseFloat(chJ, 64)

		if errI == nil && errJ == nil && numI != numJ {
			return numI < numJ
		}
		if (errI == nil) != (errJ == nil) {
			return errI == nil
		}
		if entries[i].ch.XChannelID != entries[j].ch.XChannelID {
			return entries[i].ch.XChannelID < entries[j].ch.XChannelID
		}
		return entries[i].ch.XEPG < entries[j].ch.XEPG
	})

	emittedGuideChannels := 0
	for _, e := range entries {
		xepgChannel := e.ch
		if channelEmittedInGuide(xepgChannel) {
			channel := Channel{ID: xepgChannel.XChannelID, Icon: Icon{Src: imageURL(xepgChannel.TvgLogo)}, DisplayName: []DisplayName{{Value: xepgChannel.XName}}, Active: xepgChannel.XActive, Live: xepgChannel.Live}
			channelBytes, marshalErr := xml.MarshalIndent(channel, "  ", "    ")
			if marshalErr != nil {
				showDebug(fmt.Sprintf("XEPG:Skipping channel %s in guide: %s", xepgChannel.XChannelID, marshalErr), 2)
				continue
			}
			if _, err = writer.Write(channelBytes); err != nil {
				return err
			}
			if _, err = writer.WriteString("\n"); err != nil {
				return err
			}
			emittedGuideChannels++
		}
	}

	var channelsWithoutPrograms, programErrors int
	xmltvMapping := snapshotXMLTVMapping()
	for _, e := range entries {
		xepgChannel := e.ch
		if channelEmittedInGuide(xepgChannel) {
			tmpProgram, programErr := getProgramData(xepgChannel)
			if programErr != nil {
				programErrors++
				showDebug("XEPG:"+fmt.Sprintf("Error: %s", programErr), 3)
				continue
			}
			if len(tmpProgram.Program) == 0 {
				channelsWithoutPrograms++
				showInfo(fmt.Sprintf("XEPG:Guide channel %s (%s, number %s) has no programmes: %s", xepgChannel.XEPG, xepgChannel.XName, xepgChannel.XChannelID, guideNoProgramReason(xmltvMapping, xepgChannel)))
			}
			for _, program := range tmpProgram.Program {
				programBytes, marshalErr := xml.MarshalIndent(program, "  ", "    ")
				if marshalErr != nil {
					showDebug(fmt.Sprintf("XEPG:Skipping programme on channel %s: %s", xepgChannel.XChannelID, marshalErr), 2)
					continue
				}
				if _, err = writer.Write(programBytes); err != nil {
					return err
				}
				if _, err = writer.WriteString("\n"); err != nil {
					return err
				}
			}
		}
	}

	// Visible summary instead of a silent hole in the guide (M30).
	if channelsWithoutPrograms > 0 || programErrors > 0 {
		showInfo(fmt.Sprintf("XEPG:Guide generated with %d active channels without programmes and %d programme errors", channelsWithoutPrograms, programErrors))
	}

	if _, err = writer.WriteString("</tv>\n"); err != nil {
		return err
	}

	// Flush, sync and close are all checked before anything is
	// published or compressed (M24).
	if err = writer.Flush(); err != nil {
		return err
	}
	if err = xmlFile.Sync(); err != nil {
		return err
	}
	if err = xmlFile.Close(); err != nil {
		return err
	}
	// Empty-guide guard (F7), same spirit as buildM3U: never replace
	// a guide holding channels with a zero-channel guide. The old
	// file (and its .gz) stays served; first boot is unaffected.
	if emittedGuideChannels == 0 && fileContainsMarker(System.File.XML, "<channel") {
		ShowError(fmt.Errorf("XEPG:Guide generation produced zero channels; keeping the existing guide %s instead of overwriting it", System.File.XML), 000)
		return nil
	}
	if err = os.Rename(tmpPath, System.File.XML); err != nil {
		return err
	}
	published = true
	if d, openErr := os.Open(dir); openErr == nil {
		d.Sync()
		d.Close()
	}

	showInfo("XEPG:" + fmt.Sprintf("Compress XMLTV file (%s)", System.Compressed.GZxml))
	if err = compressGZIPFileAtomic(System.File.XML, System.Compressed.GZxml); err != nil {
		return err
	}

	return
}

// parseProgramTime parses the two XMLTV timestamp forms providers use.
// ok=false means "unknown form": the programme is kept as-is rather than
// dropped on a format guess.
func parseProgramTime(value string) (parsed time.Time, ok bool) {
	for _, layout := range []string{"20060102150405 -0700", "20060102150405"} {
		if t, err := time.Parse(layout, strings.TrimSpace(value)); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// Programmdaten erstellen (createXMLTVFile)
func getProgramData(xepgChannel XEPGChannelStruct) (xepgXML XMLTV, err error) {
	var channelID = xepgChannel.XMapping

	var xmltv XMLTV

	if xepgChannel.XmltvFile == "Threadfin Dummy" {
		xmltv = createDummyProgram(xepgChannel)
	} else if isUnmappedMapping(xepgChannel.XmltvFile, xepgChannel.XMapping) {
		return xepgXML, nil
	} else {
		// The mapping value is a file name inside the data folder, never
		// a path: refuse traversal out of it.
		if xepgChannel.XmltvFile != filepath.Base(xepgChannel.XmltvFile) {
			return xepgXML, fmt.Errorf("invalid XMLTV file name in mapping: %s", xepgChannel.XmltvFile)
		}
		if err = getLocalXMLTV(System.Folder.Data+xepgChannel.XmltvFile, &xmltv); err != nil {
			return xepgXML, err
		}
	}

	// Programmes for this channel come from the per-file index built at
	// parse time (M29), not from scanning every programme in the file.
	programs := xmltv.programsByChannel[channelID]
	if xmltv.programsByChannel == nil {
		buildProgramIndex(&xmltv)
		programs = xmltv.programsByChannel[channelID]
	}

	seen := make(map[string]bool, len(programs))
	var skippedInvalid int
	for _, xmltvProgram := range programs {
		// Drop programmes whose interval is provably invalid
		// (stop <= start) and exact duplicates; unknown timestamp
		// forms are passed through untouched.
		if start, okStart := parseProgramTime(xmltvProgram.Start); okStart {
			if stop, okStop := parseProgramTime(xmltvProgram.Stop); okStop && !stop.After(start) {
				skippedInvalid++
				continue
			}
		}
		titleValue := ""
		if len(xmltvProgram.Title) > 0 {
			titleValue = xmltvProgram.Title[0].Value
		}
		dedupKey := xmltvProgram.Start + "\x00" + xmltvProgram.Stop + "\x00" + titleValue
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true

		var program = &Program{}

		program.Channel = xepgChannel.XChannelID
		program.Start = xmltvProgram.Start
		program.Stop = xmltvProgram.Stop

		// Title: copied before any in-place edit so the cached parse
		// shared by every channel is never mutated (M29).
		if len(xmltvProgram.Title) > 0 {
			titles := make([]*Title, len(xmltvProgram.Title))
			for i, title := range xmltvProgram.Title {
				copied := *title
				titles[i] = &copied
			}
			if !Settings.EnableNonAscii {
				titles[0].Value = strings.TrimSpace(strings.Map(func(r rune) rune {
					if r > unicode.MaxASCII {
						return -1
					}
					return r
				}, titles[0].Value))
			}
			program.Title = titles
		}

		getCategory(program, xmltvProgram, xepgChannel)

		program.SubTitle = xmltvProgram.SubTitle
		program.Desc = xmltvProgram.Desc
		program.Credits = xmltvProgram.Credits
		program.Rating = xmltvProgram.Rating
		program.StarRating = xmltvProgram.StarRating
		program.Country = xmltvProgram.Country

		getPoster(program, xmltvProgram, xepgChannel, Settings.ForceHttps)

		program.Language = xmltvProgram.Language

		getEpisodeNum(program, xmltvProgram, xepgChannel)

		getVideo(program, xmltvProgram, xepgChannel)

		program.Date = xmltvProgram.Date
		program.Length = xmltvProgram.Length
		program.Audio = xmltvProgram.Audio
		program.Subtitles = xmltvProgram.Subtitles
		program.PreviouslyShown = xmltvProgram.PreviouslyShown
		program.New = xmltvProgram.New
		program.Live = xmltvProgram.Live
		program.Premiere = xmltvProgram.Premiere

		xepgXML.Program = append(xepgXML.Program, program)
	}

	if skippedInvalid > 0 {
		showDebug(fmt.Sprintf("XEPG:Skipped %d programmes with stop <= start on channel %s", skippedInvalid, xepgChannel.XChannelID), 2)
	}

	return
}

var liveEventTimePattern = regexp.MustCompile(`(?i)(?:(\d{1,2})[./](\d{1,2})[-\s]+)?(\d{1,2})(?::(\d{2}))?\s*(AM|PM)?(?:\s*(EDT|EST|CDT|CST|MDT|MST|PDT|PST|ET|CT|MT|PT))?`)

var liveEventTimezones = map[string]string{
	"ET": "America/New_York", "EST": "America/New_York", "EDT": "America/New_York",
	"CT": "America/Chicago", "CST": "America/Chicago", "CDT": "America/Chicago",
	"MT": "America/Denver", "MST": "America/Denver", "MDT": "America/Denver",
	"PT": "America/Los_Angeles", "PST": "America/Los_Angeles", "PDT": "America/Los_Angeles",
}

// liveEventStart extracts an event start time from a channel name such as
// "ESPN 2: Game 7PM ET" or "12/31-11:59 PM". A bare number is never a
// time: minutes or an AM/PM marker are required, so the "2" in "ESPN 2"
// is skipped in favour of the real time later in the name. Daylight
// abbreviations (EDT, CDT, ...) resolve to the same zone as their
// standard counterparts; the offset follows the event date. The result
// is expressed in now's location.
func liveEventStart(name string, now time.Time) (time.Time, bool) {
	for _, matches := range liveEventTimePattern.FindAllStringSubmatch(name, -1) {
		monthStr, dayStr, hourStr, minuteStr, meridiem, zone := matches[1], matches[2], matches[3], matches[4], strings.ToUpper(matches[5]), strings.ToUpper(matches[6])
		if minuteStr == "" && meridiem == "" {
			continue // bare number (channel number, year fragment, ...)
		}
		hour, err := strconv.Atoi(hourStr)
		if err != nil {
			continue
		}
		minute := 0
		if minuteStr != "" {
			if minute, err = strconv.Atoi(minuteStr); err != nil || minute > 59 {
				continue
			}
		}
		switch meridiem {
		case "AM":
			if hour < 1 || hour > 12 {
				continue
			}
			if hour == 12 {
				hour = 0
			}
		case "PM":
			if hour < 1 || hour > 12 {
				continue
			}
			if hour != 12 {
				hour += 12
			}
		default:
			if hour > 23 {
				continue
			}
		}

		location := now.Location()
		if zoneName, ok := liveEventTimezones[zone]; ok {
			if loaded, loadErr := time.LoadLocation(zoneName); loadErr == nil {
				location = loaded
			}
		}

		year, month, day := now.Date()
		if monthStr != "" {
			parsedMonth, monthErr := strconv.Atoi(monthStr)
			parsedDay, dayErr := strconv.Atoi(dayStr)
			if monthErr != nil || dayErr != nil || parsedMonth < 1 || parsedMonth > 12 || parsedDay < 1 || parsedDay > 31 {
				continue
			}
			month, day = time.Month(parsedMonth), parsedDay
		}

		start := time.Date(year, month, day, hour, minute, 0, 0, location)
		if monthStr != "" {
			if start.Month() != month || start.Day() != day {
				continue // e.g. February 30 normalized into March
			}
			// An event dated early January seen in late December
			// belongs to next year, not to a past January.
			if start.Before(now.Add(-24 * time.Hour)) {
				start = time.Date(year+1, month, day, hour, minute, 0, 0, location)
			}
		}
		return start.In(now.Location()), true
	}
	return time.Time{}, false
}

func createLiveProgram(xepgChannel XEPGChannelStruct, channelId string) []*Program {
	var programs []*Program

	var currentTime = time.Now()
	localLocation := currentTime.Location()

	name := ""
	if xepgChannel.XName != "" {
		name = xepgChannel.XName
	} else {
		name = xepgChannel.TvgName
	}

	startTime, found := liveEventStart(name, currentTime)
	if !found {
		startTime = time.Date(currentTime.Year(), currentTime.Month(), currentTime.Day(), 0, 0, 0, 0, localLocation)
	}
	// The event runs to the end of its own day, so an event starting
	// tomorrow no longer gets a stop time today (invalid interval).
	stopTime := time.Date(startTime.Year(), startTime.Month(), startTime.Day(), 23, 59, 59, 0, localLocation)

	// "CHANNEL OFFLINE" covers everything before the event, from the
	// start of today (or of the event day for a past event).
	offlineFrom := time.Date(startTime.Year(), startTime.Month(), startTime.Day(), 0, 0, 0, 0, localLocation)
	if startTime.After(currentTime) {
		offlineFrom = time.Date(currentTime.Year(), currentTime.Month(), currentTime.Day(), 0, 0, 0, 0, localLocation)
	}

	var offlineText = "CHANNEL OFFLINE"
	if !Settings.EnableNonAscii {
		offlineText = stripNonASCII(offlineText)
	}

	if startTime.After(offlineFrom) {
		programs = append(programs, &Program{
			Channel: channelId,
			Start:   offlineFrom.Format("20060102150405 -0700"),
			Stop:    startTime.Format("20060102150405 -0700"),
			Title:   []*Title{{Lang: "en", Value: offlineText}},
			Desc:    []*Desc{{Lang: "en", Value: offlineText}},
		})
	}

	// The main programme always carries a title: a programme without one
	// is ignored by guide consumers. The replace-title setting only
	// controls whether the PPV extra text is appended.
	titleText := name
	if Settings.XepgReplaceChannelTitle && xepgChannel.XMapping == "PPV" && xepgChannel.XPpvExtra != "" {
		titleText = fmt.Sprintf("%s %s", name, xepgChannel.XPpvExtra)
	}
	if !Settings.EnableNonAscii {
		titleText = stripNonASCII(titleText)
	}
	programs = append(programs, &Program{
		Channel: channelId,
		Start:   startTime.Format("20060102150405 -0700"),
		Stop:    stopTime.Format("20060102150405 -0700"),
		Title:   []*Title{{Lang: "en", Value: titleText}},
		Desc:    []*Desc{{Lang: "en", Value: titleText}},
	})

	midnightNextDayStart := time.Date(stopTime.Year(), stopTime.Month(), stopTime.Day()+1, 0, 0, 0, 0, localLocation)
	midnightNextDayStop := time.Date(stopTime.Year(), stopTime.Month(), stopTime.Day()+1, 23, 59, 59, 0, localLocation)
	programs = append(programs, &Program{
		Channel: channelId,
		Start:   midnightNextDayStart.Format("20060102150405 -0700"),
		Stop:    midnightNextDayStop.Format("20060102150405 -0700"),
		Title:   []*Title{{Lang: "en", Value: offlineText}},
		Desc:    []*Desc{{Lang: "en", Value: offlineText}},
	})

	return programs
}

func stripNonASCII(value string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII {
			return -1
		}
		return r
	}, value))
}

// dummyLengthMinutes parses a dummy mapping such as "60_Minutes". A zero
// or negative length (hand-edited database) used to loop forever
// generating programmes until OOM; it now falls back to 30 minutes.
func dummyLengthMinutes(mapping string) int {
	parts := strings.Split(mapping, "_")
	if len(parts) > 0 {
		if length, err := strconv.Atoi(parts[0]); err == nil && length > 0 {
			if length > 1440 {
				return 1440
			}
			return length
		}
	}
	return 30
}

// dummyProgramSlots returns the start/stop pairs for four days of dummy
// programmes. Each slot is built as a wall-clock time in day's location,
// so the UTC offset printed for a slot is the offset in force at that
// slot instead of today's offset frozen across a DST change.
func dummyProgramSlots(day time.Time, lengthMinutes int) [][2]time.Time {
	if lengthMinutes <= 0 {
		lengthMinutes = 30
	}
	location := day.Location()
	var slots [][2]time.Time
	for d := 0; d < 4; d++ {
		date := time.Date(day.Year(), day.Month(), day.Day()+d, 0, 0, 0, 0, location)
		for startMinute := 0; startMinute < 1440; startMinute += lengthMinutes {
			start := time.Date(date.Year(), date.Month(), date.Day(), 0, startMinute, 0, 0, location)
			stop := time.Date(date.Year(), date.Month(), date.Day(), 0, startMinute+lengthMinutes, 0, 0, location)
			slots = append(slots, [2]time.Time{start, stop})
		}
	}
	return slots
}

// Dummy Daten erstellen (createXMLTVFile)
func createDummyProgram(xepgChannel XEPGChannelStruct) (dummyXMLTV XMLTV) {
	if xepgChannel.XMapping == "PPV" {
		dummyXMLTV.Program = createLiveProgram(xepgChannel, xepgChannel.XMapping)
		return
	}

	dummyLength := dummyLengthMinutes(xepgChannel.XMapping)

	for _, slot := range dummyProgramSlots(time.Now(), dummyLength) {
		epgStartTime, epgStopTime := slot[0], slot[1]

		var epg Program
		epg.Channel = xepgChannel.XMapping
		epg.Start = epgStartTime.Format("20060102150405 -0700")
		epg.Stop = epgStopTime.Format("20060102150405 -0700")

		var titleValue = xepgChannel.XName + " (" + epgStartTime.Weekday().String()[0:2] + ". " + epgStartTime.Format("15:04") + " - " + epgStopTime.Format("15:04") + ")"
		if !Settings.EnableNonAscii {
			titleValue = stripNonASCII(titleValue)
		}
		epg.Title = append(epg.Title, &Title{Value: titleValue, Lang: "en"})

		var descValue string
		if len(xepgChannel.XDescription) == 0 {
			descValue = "Threadfin: (" + strconv.Itoa(dummyLength) + " Minutes) " + epgStartTime.Weekday().String() + " " + epgStartTime.Format("15:04") + " - " + epgStopTime.Format("15:04")
		} else {
			descValue = xepgChannel.XDescription
		}
		if !Settings.EnableNonAscii {
			descValue = stripNonASCII(descValue)
		}
		epg.Desc = append(epg.Desc, &Desc{Value: descValue, Lang: "en"})

		if Settings.XepgReplaceMissingImages {
			epg.Poster = append(epg.Poster, Poster{Src: imageURL(xepgChannel.TvgLogo)})
		}

		if xepgChannel.XCategory != "Movie" {
			epg.EpisodeNum = append(epg.EpisodeNum, &EpisodeNum{Value: epgStartTime.Format("2006-01-02 15:04:05"), System: "original-air-date"})
		}

		epg.New = &New{Value: ""}

		dummyXMLTV.Program = append(dummyXMLTV.Program, &epg)
	}

	return
}

// Kategorien erweitern (createXMLTVFile)
func getCategory(program *Program, xmltvProgram *Program, xepgChannel XEPGChannelStruct) {

	for _, i := range xmltvProgram.Category {

		category := &Category{}
		category.Value = i.Value
		category.Lang = i.Lang
		program.Category = append(program.Category, category)

	}

	if len(xepgChannel.XCategory) > 0 {

		category := &Category{}
		category.Value = strings.ToLower(xepgChannel.XCategory)
		category.Lang = "en"
		program.Category = append(program.Category, category)

	}
}

// Programm Poster Cover aus der XMLTV Datei laden
func getPoster(program *Program, xmltvProgram *Program, xepgChannel XEPGChannelStruct, forceHttps bool) {

	for _, poster := range xmltvProgram.Poster {
		poster.Src = imageURL(poster.Src)
		program.Poster = append(program.Poster, poster)
	}

	if Settings.XepgReplaceMissingImages {

		if len(xmltvProgram.Poster) == 0 {
			var poster Poster
			poster.Src = imageURL(xepgChannel.TvgLogo)
			program.Poster = append(program.Poster, poster)
		}

	}

}

// Episodensystem übernehmen, falls keins vorhanden ist und eine Kategorie im Mapping eingestellt wurden, wird eine Episode erstellt
func getEpisodeNum(program *Program, xmltvProgram *Program, xepgChannel XEPGChannelStruct) {

	program.EpisodeNum = xmltvProgram.EpisodeNum

	if len(xepgChannel.XCategory) > 0 && xepgChannel.XCategory != "Movie" {

		if len(xmltvProgram.EpisodeNum) == 0 {

			var timeLayout = "20060102150405"

			t, err := time.Parse(timeLayout, strings.Split(xmltvProgram.Start, " ")[0])
			if err == nil {
				program.EpisodeNum = append(program.EpisodeNum, &EpisodeNum{Value: t.Format("2006-01-02 15:04:05"), System: "original-air-date"})
			} else {
				ShowError(err, 0)
			}

		}

	}

	return
}

// Videoparameter erstellen (createXMLTVFile)
func getVideo(program *Program, xmltvProgram *Program, xepgChannel XEPGChannelStruct) {

	var video Video
	video.Present = xmltvProgram.Video.Present
	video.Colour = xmltvProgram.Video.Colour
	video.Aspect = xmltvProgram.Video.Aspect
	video.Quality = xmltvProgram.Video.Quality

	if len(xmltvProgram.Video.Quality) == 0 {

		if strings.Contains(strings.ToUpper(xepgChannel.XName), " HD") || strings.Contains(strings.ToUpper(xepgChannel.XName), " FHD") {
			video.Quality = "HDTV"
		}

		if strings.Contains(strings.ToUpper(xepgChannel.XName), " UHD") || strings.Contains(strings.ToUpper(xepgChannel.XName), " 4K") {
			video.Quality = "UHDTV"
		}

	}

	program.Video = video

	return
}

// Lokale Provider XMLTV Datei laden
func getLocalXMLTV(file string, xmltv *XMLTV) (err error) {

	fileInfo, err := os.Stat(file)
	if err != nil {
		return errors.New("Local copy of the file no longer exists")
	}

	// Serve the cached parse only while the file on disk is unchanged:
	// keying the cache by path alone re-served a stale parse after the
	// provider file was replaced inside the same cycle (M29).
	xmltvCacheMutex.RLock()
	cached, ok := Data.Cache.XMLTV[file]
	xmltvCacheMutex.RUnlock()
	if ok && cached.cacheSize == fileInfo.Size() && cached.cacheModTime.Equal(fileInfo.ModTime()) {
		*xmltv = cached
		return nil
	}

	var parsed XMLTV
	// For large files (>50MB), use streaming parser
	if fileInfo.Size() > 50*1024*1024 {
		showInfo("XEPG:" + "Using streaming parser for large XMLTV file: " + file)
		err = parseXMLTVStream(file, &parsed)
	} else {
		var content []byte
		content, err = readByteFromFile(file)
		if err != nil {
			return errors.New("Local copy of the file no longer exists")
		}
		parsed, err = parseXMLTVBytes(content)
	}
	if err != nil {
		return err
	}

	buildProgramIndex(&parsed)
	parsed.cacheModTime = fileInfo.ModTime()
	parsed.cacheSize = fileInfo.Size()
	xmltvCacheMutex.Lock()
	if Data.Cache.XMLTV == nil {
		Data.Cache.XMLTV = make(map[string]XMLTV)
	}
	Data.Cache.XMLTV[file] = parsed
	xmltvCacheMutex.Unlock()
	*xmltv = parsed

	return nil
}

// parseXMLTVStream : Streaming XML parser for large XMLTV files. It
// decodes channel/programme elements one at a time (bounded decoder
// memory), honouring the declared charset; a malformed element is
// skipped instead of rejecting the whole guide. Programmes are still
// accumulated for the cache/index, so total memory remains proportional
// to the guide size.
func parseXMLTVStream(file string, xmltv *XMLTV) error {
	xmlFile, err := os.Open(file)
	if err != nil {
		return err
	}
	defer xmlFile.Close()

	decoder := xml.NewDecoder(xmlFile)
	decoder.CharsetReader = charsetReader

	xmltv.Channel = make([]*Channel, 0)
	xmltv.Program = make([]*Program, 0)

	var channelCount, programCount int

	for {
		token, err := decoder.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}

		se, ok := token.(xml.StartElement)
		if !ok {
			continue
		}

		switch se.Name.Local {
		case "tv":
			for _, attr := range se.Attr {
				switch attr.Name.Local {
				case "generator-info-name":
					xmltv.Generator = attr.Value
				case "source-info-name":
					xmltv.Source = attr.Value
				}
			}

		case "channel":
			var channel Channel
			if err := decoder.DecodeElement(&channel, &se); err != nil {
				showDebug("XMLTV Stream:Error parsing channel: "+err.Error(), 2)
				continue
			}
			xmltv.Channel = append(xmltv.Channel, &channel)
			channelCount++

		case "programme":
			var program Program
			if err := decoder.DecodeElement(&program, &se); err != nil {
				showDebug("XMLTV Stream:Error parsing program: "+err.Error(), 3)
				continue
			}
			xmltv.Program = append(xmltv.Program, &program)
			programCount++
		}
	}

	showInfo(fmt.Sprintf("XMLTV Stream:Completed - %d channels, %d programs", channelCount, programCount))
	return nil
}

// M3U Datei erstellen
func createM3UFile() {

	showInfo("XEPG:" + fmt.Sprintf("Create M3U file (%s)", System.File.M3U))
	_, err := buildM3U([]string{})
	if err != nil {
		ShowError(err, 000)
	}

	saveMapToJSONFile(System.File.URLS, snapshotStreamingURLS())

	return
}

// xepgWipeGuardBlocked reports whether mapping/cleanup must abort instead of
// deleting channels: a nil database (failed load) must never be saved back
// over the file on disk, and zero collected active streams against a
// non-empty database means an upstream failure, not a legitimate removal of
// every channel. A genuinely empty database with zero streams (first run)
// is not blocked.
func xepgWipeGuardBlocked(channelCount, activeStreamCount int, databaseNil bool) bool {
	if databaseNil {
		return true
	}
	return channelCount > 0 && activeStreamCount == 0
}

// quarantineDuration is how long a vanished channel's mapping is kept
// before definitive deletion (M26, decided 2026-12-10: 30 days).
const quarantineDuration = 30 * 24 * time.Hour

// channelInQuarantine reports whether a channel is currently quarantined:
// kept in the database with its mapping and number, but excluded from
// the lineup and the guide until it reappears or the quarantine expires.
func channelInQuarantine(channel XEPGChannelStruct) bool {
	return channel.QuarantineSince > 0
}

// quarantineAction decides the fate of a stored channel at cleanup time.
// present means the channel was matched among the active streams of this
// refresh (primary hash or fallback identity). It returns whether the
// channel stays in the database and the quarantine stamp to persist:
// present clears the stamp (restoration), a first absence stamps now, a
// continued absence keeps the original stamp, and an absence lasting
// quarantineDuration or more deletes the channel for good.
func quarantineAction(since int64, present bool, now time.Time) (keep bool, stamp int64) {
	if present {
		return true, 0
	}
	if since <= 0 {
		return true, now.Unix()
	}
	if now.Unix()-since >= int64(quarantineDuration/time.Second) {
		return false, 0
	}
	return true, since
}

// setQuarantineStamp persists a quarantine stamp on a stored channel
// without dropping unknown fields: channels loaded from disk are generic
// maps, channels touched during this refresh may already be structs.
func setQuarantineStamp(channels map[string]interface{}, id string, channel XEPGChannelStruct, stamp int64) {
	if stored, ok := channels[id].(map[string]interface{}); ok {
		if stamp > 0 {
			stored["x-quarantine-since"] = stamp
		} else {
			delete(stored, "x-quarantine-since")
		}
		channels[id] = stored
		return
	}
	channel.QuarantineSince = stamp
	channels[id] = channel
}

// massQuarantineBlocked is the circuit breaker against mass quarantine
// (F7): if more than half of the stored channels would newly enter
// quarantine (or be deleted) in a single cleanup while at least half as
// many active streams were collected, the signature is an identity
// mismatch (parser/URL/tvg-id change), not a provider removing its
// lineup — a legitimate removal of over half the channels also drops
// the active stream count below half the stored count and passes.
// Below 20 stored channels the sample is too small to judge and normal
// quarantine applies. Aborting keeps the previous mapping served; a
// legitimate mass removal that still trips the breaker (other sources
// keeping the active count high) is resolved by deleting the channels
// in the UI, which the abort log states.
func massQuarantineBlocked(stored, newlyAbsent, activeStreams int) bool {
	if stored < 20 {
		return false
	}
	return newlyAbsent*2 > stored && activeStreams*2 >= stored
}

// fileContainsMarker reports whether the file at path contains marker,
// streaming so a large playlist or guide is never loaded whole. A
// missing or unreadable file reports false: the empty-output guards
// only protect an existing non-empty file (first boot stays allowed).
func fileContainsMarker(path, marker string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), marker) {
			return true
		}
	}
	return false
}

// XEPG Datenbank bereinigen
func cleanupXEPG() {

	channels := snapshotXEPGChannels()
	dataMutex.RLock()
	cacheActive := Data.Cache.Streams.Active
	dataMutex.RUnlock()
	if xepgWipeGuardBlocked(len(channels), len(cacheActive), channels == nil) {
		ShowError(fmt.Errorf("XEPG cleanup aborted: no active streams collected while the database holds %d channels, keeping the existing mapping untouched", len(channels)), 000)
		return
	}

	settingsFilesMutex.RLock()
	sourceIDs := make(map[string]bool, len(Settings.Files.M3U)+len(Settings.Files.HDHR))
	for source := range Settings.Files.M3U {
		sourceIDs[source] = true
	}
	for source := range Settings.Files.HDHR {
		sourceIDs[source] = true
	}
	settingsFilesMutex.RUnlock()

	// Set lookup instead of a linear scan of every active stream hash
	// for every stored channel (quadratic on large databases, M29).
	activeHashes := make(map[string]bool, len(cacheActive))
	for _, hash := range cacheActive {
		activeHashes[hash] = true
	}

	showInfo("XEPG:" + fmt.Sprintf("Cleanup database"))
	activeCount := 0
	now := time.Now()

	// Two passes (F7): decide every channel's fate first, apply after
	// the mass-quarantine breaker has had its say, so an aborted
	// cleanup stamps and saves nothing.
	type cleanupDecision struct {
		id      string
		channel XEPGChannelStruct
		present bool
		keep    bool
		stamp   int64
	}
	decisions := make([]cleanupDecision, 0, len(channels))
	newlyAbsent := 0
	for id, dxc := range channels {
		var xepgChannel XEPGChannelStruct
		if err := json.Unmarshal([]byte(mapToJSON(dxc)), &xepgChannel); err != nil {
			continue
		}
		if xepgChannel.TvgName == "" {
			xepgChannel.TvgName = xepgChannel.Name
		}
		m3uChannelHash := channelIdentityHash(xepgChannel.URL, xepgChannel.TvgID, xepgChannel.FileM3UID)

		// A channel absent from the active streams (or whose
		// source was removed) is quarantined instead of deleted
		// (M26): mapping and number are kept for 30 days, excluded
		// from lineup and guide, restored intact on reappearance,
		// deleted for good only after 30 continuous days absent.
		present := activeHashes[m3uChannelHash] && sourceIDs[xepgChannel.FileM3UID]
		keep, stamp := quarantineAction(xepgChannel.QuarantineSince, present, now)
		if !keep || (stamp > 0 && xepgChannel.QuarantineSince == 0) {
			newlyAbsent++
		}
		decisions = append(decisions, cleanupDecision{id: id, channel: xepgChannel, present: present, keep: keep, stamp: stamp})
	}

	if massQuarantineBlocked(len(decisions), newlyAbsent, len(cacheActive)) {
		ShowError(fmt.Errorf("XEPG cleanup aborted: %d of %d stored channels would enter quarantine or be deleted in one cleanup while %d active streams were collected; this looks like a channel identity mismatch, not a provider removal, so the existing mapping is kept untouched. If the provider really removed these channels, delete them in the UI", newlyAbsent, len(decisions), len(cacheActive)), 000)
		return
	}

	for _, d := range decisions {
		switch {
		case !d.keep:
			delete(channels, d.id)
			showInfo(fmt.Sprintf("XEPG:Channel %s (%s) deleted after 30 days in quarantine", d.id, d.channel.XName))
		case d.stamp != d.channel.QuarantineSince:
			setQuarantineStamp(channels, d.id, d.channel, d.stamp)
			if d.stamp > 0 {
				showInfo(fmt.Sprintf("XEPG:Channel %s (%s) vanished, mapping quarantined for 30 days", d.id, d.channel.XName))
			}
		}
		if d.keep && d.present && d.channel.XActive && !d.channel.XHideChannel {
			activeCount++
		}
	}

	publishXEPGChannels(channels)
	dataMutex.Lock()
	Data.XEPG.XEPGCount = int64(activeCount)
	dataMutex.Unlock()
	err := saveMapToJSONFile(System.File.XEPG, channels)
	if err != nil {
		ShowError(err, 000)
		return
	}

	showInfo("XEPG Channels:" + fmt.Sprintf("%d", activeCount))

	if len(snapshotStreamsActive()) > 0 && activeCount == 0 {
		showWarning(2005)
	}

	return
}

// Remove duplicate channels from XEPG database using consistent hash logic
func removeDuplicateChannels(channels map[string]interface{}) {
	showInfo("XEPG:" + "Remove duplicate channels")

	// Track channels by hash to identify exact duplicates (same URL +
	// tvg-id + source). A hash twin whose name or number differs is a
	// distinct lineup entry (backup variant converged onto the same
	// provider URL by identity matching) and is kept (F9): deleting it
	// made lineup entries vanish from Jellyfin while Plex played on its
	// cached lineup. Only exact name+number twins are deduplicated.
	// Iteration is sorted so the kept channel is deterministic.
	hashToChannelIDs := make(map[string][]string)
	var channelsToRemove []string
	var duplicatesFound int

	sortedIDs := make([]string, 0, len(channels))
	for id := range channels {
		sortedIDs = append(sortedIDs, id)
	}
	sort.Strings(sortedIDs)

	for _, id := range sortedIDs {
		dxc := channels[id]
		var xepgChannel XEPGChannelStruct
		err := json.Unmarshal([]byte(mapToJSON(dxc)), &xepgChannel)
		if err != nil {
			continue
		}

		if xepgChannel.TvgName == "" {
			xepgChannel.TvgName = xepgChannel.Name
		}

		channelHash := channelIdentityHash(xepgChannel.URL, xepgChannel.TvgID, xepgChannel.FileM3UID)

		removed := false
		for _, existingChannelID := range hashToChannelIDs[channelHash] {
			existingChannel := getChannelByID(channels, existingChannelID)
			if existingChannel == nil {
				continue
			}
			if sameChannelNameNumber(xepgChannel, *existingChannel) {
				channelsToRemove = append(channelsToRemove, handleDuplicate(channels, id, existingChannelID, "hash"))
				duplicatesFound++
				removed = true
				break
			}
			showInfo(fmt.Sprintf("XEPG:Keeping hash twin %s (%s, number %s): name or number differs from %s (%s, number %s), distinct lineup entry", id, xepgChannel.XName, xepgChannel.XChannelID, existingChannelID, existingChannel.XName, existingChannel.XChannelID))
		}
		if !removed {
			hashToChannelIDs[channelHash] = append(hashToChannelIDs[channelHash], id)
		}

		// DISABLED: Name-based duplicate removal - backup channels with different URLs are legitimate
		// Only remove true duplicates (exact same URL + tvg-id + source) via hash-based detection
		//
		// Note: Channels like "NFL RedZone (1)", "NFL RedZone (2)", "NFL RedZone (3)" with same tvg-id
		// but different URLs are backup channels and should be preserved, not treated as duplicates
	}

	// Remove duplicate channels
	for _, channelID := range channelsToRemove {
		delete(channels, channelID)
	}

	if duplicatesFound > 0 {
		showInfo(fmt.Sprintf("XEPG:Removed %d duplicate channels", duplicatesFound))
		// Save the cleaned database
		publishXEPGChannels(channels)
		err := saveMapToJSONFile(System.File.XEPG, channels)
		if err != nil {
			ShowError(err, 000)
		}
	} else {
		showInfo("XEPG:No duplicate channels found")
	}
}

// Helper function to get channel by ID
func getChannelByID(channels map[string]interface{}, id string) *XEPGChannelStruct {
	if dxc, exists := channels[id]; exists {
		var channel XEPGChannelStruct
		if err := json.Unmarshal([]byte(mapToJSON(dxc)), &channel); err == nil {
			return &channel
		}
	}
	return nil
}

// Helper function to handle duplicate channel removal
func handleDuplicate(channels map[string]interface{}, currentID, existingID, duplicateType string) string {
	currentChannel := getChannelByID(channels, currentID)
	existingChannel := getChannelByID(channels, existingID)

	if currentChannel == nil || existingChannel == nil {
		return currentID // Default to removing current
	}

	// Prefer active channels over inactive ones
	if currentChannel.XActive && !existingChannel.XActive {
		showInfo(fmt.Sprintf("XEPG:Removing %s duplicate %s (%s), keeping %s (%s)",
			duplicateType, existingID, existingChannel.XName, currentID, currentChannel.XName))
		return existingID
	} else if !currentChannel.XActive && existingChannel.XActive {
		showInfo(fmt.Sprintf("XEPG:Removing %s duplicate %s (%s), keeping %s (%s)",
			duplicateType, currentID, currentChannel.XName, existingID, existingChannel.XName))
		return currentID
	}

	// Both have same active status, prefer one with XMLTV mapping
	currentHasMapping := currentChannel.XmltvFile != "" && currentChannel.XmltvFile != "-"
	existingHasMapping := existingChannel.XmltvFile != "" && existingChannel.XmltvFile != "-"

	if currentHasMapping && !existingHasMapping {
		showInfo(fmt.Sprintf("XEPG:Removing %s duplicate %s (%s), keeping %s (%s)",
			duplicateType, existingID, existingChannel.XName, currentID, currentChannel.XName))
		return existingID
	} else if !currentHasMapping && existingHasMapping {
		showInfo(fmt.Sprintf("XEPG:Removing %s duplicate %s (%s), keeping %s (%s)",
			duplicateType, currentID, currentChannel.XName, existingID, existingChannel.XName))
		return currentID
	}

	// Prefer the one created later (larger XEPG ID suggests later creation)
	if currentID > existingID {
		showInfo(fmt.Sprintf("XEPG:Removing %s duplicate %s (%s), keeping %s (%s)",
			duplicateType, existingID, existingChannel.XName, currentID, currentChannel.XName))
		return existingID
	} else {
		showInfo(fmt.Sprintf("XEPG:Removing %s duplicate %s (%s), keeping %s (%s)",
			duplicateType, currentID, currentChannel.XName, existingID, existingChannel.XName))
		return currentID
	}
}

// Streaming URL für die Channels App generieren
func getStreamByChannelID(channelID string) (playlistID, streamURL string, err error) {

	err = errors.New("Channel not found")

	for _, dxc := range snapshotXEPGChannels() {

		var xepgChannel XEPGChannelStruct
		err := json.Unmarshal([]byte(mapToJSON(dxc)), &xepgChannel)

		if err == nil {

			if xepgChannel.TvgName == "" {
				xepgChannel.TvgName = xepgChannel.Name
			}

			if channelID == xepgChannel.XChannelID {

				playlistID = xepgChannel.FileM3UID
				streamURL = xepgChannel.URL

				return playlistID, streamURL, nil
			}

		}

	}

	return
}
