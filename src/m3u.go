package src

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	m3u "threadfin/src/internal/m3u-parser"
)

// Playlisten parsen
func parsePlaylist(filename, fileType string) (channels []interface{}, err error) {

	content, err := readByteFromFile(filename)
	var id = strings.TrimSuffix(getFilenameFromPath(filename), path.Ext(getFilenameFromPath(filename)))
	var playlistName = getProviderParameter(id, fileType, "name")

	if err == nil {

		switch fileType {
		case "m3u":
			channels, err = m3u.MakeInterfaceFromM3U(content)
		case "hdhr":
			channels, err = makeInteraceFromHDHR(content, playlistName, id)
		}

	}

	return
}

// Filter condition patterns: !{...} excludes, {...} must also match. The
// condition text may contain dots (e.g. a domain or "5.1"); the former
// [^.]+ class silently failed to recognise such conditions at all.
var (
	filterExcludeRegex = regexp.MustCompile(`!\{([^}]+)\}`)
	filterIncludeRegex = regexp.MustCompile(`\{([^}]+)\}`)
)

// Streams filtern
func filterThisStream(s interface{}, filters []Filter) (status bool, liveEvent bool) {

	status = false
	stream, ok := s.(map[string]string)
	if !ok {
		return false, false
	}

	for _, filter := range filters {

		if filter.Rule == "" {
			continue
		}

		var group, name, search string
		var exclude, include string
		var match = false

		var streamValues = strings.Replace(stream["_values"], "\r", "", -1)

		if v, ok := stream["group-title"]; ok {
			group = v
		}

		if v, ok := stream["name"]; ok {
			name = v
		}

		// Unerwünschte Streams !{DEU}
		if val := filterExcludeRegex.FindStringSubmatch(filter.Rule); len(val) == 2 {

			exclude = val[1]
			filter.Rule = strings.Replace(filter.Rule, " "+val[0], "", -1)
			filter.Rule = strings.Replace(filter.Rule, val[0], "", -1)

		}

		// Muss zusätzlich erfüllt sein {DEU}
		if val := filterIncludeRegex.FindStringSubmatch(filter.Rule); len(val) == 2 {

			include = val[1]
			filter.Rule = strings.Replace(filter.Rule, " "+val[0], "", -1)
			filter.Rule = strings.Replace(filter.Rule, val[0], "", -1)

		}

		switch filter.CaseSensitive {

		case false:

			streamValues = strings.ToLower(streamValues)
			filter.Rule = strings.ToLower(filter.Rule)
			exclude = strings.ToLower(exclude)
			include = strings.ToLower(include)
			group = strings.ToLower(group)
			name = strings.ToLower(name)

		}

		switch filter.Type {

		case "group-title":
			search = name

			if group == filter.Rule {
				match = true
			}

		case "custom-filter":
			search = streamValues
			if strings.Contains(search, filter.Rule) {
				match = true
			}
		}

		if match == true {

			if len(exclude) > 0 {
				var status = checkConditions(search, exclude, "exclude")
				if status == false {
					return false, false
				}
			}

			if len(include) > 0 {
				var status = checkConditions(search, include, "include")
				if status == false {
					return false, false
				}
			}

			// liveEvent comes from the filter that actually matched,
			// never from the last filter examined.
			return true, filter.LiveEvent

		}

	}

	return false, false
}

// Bedingungen für den Filter
func checkConditions(streamValues, conditions, coType string) (status bool) {

	switch coType {

	case "exclude":
		status = true

	case "include":
		status = false

	}

	conditions = strings.Replace(conditions, ", ", ",", -1)
	conditions = strings.Replace(conditions, " ,", ",", -1)

	var keys = strings.Split(conditions, ",")

	for _, key := range keys {

		// An empty key (trailing comma) is contained in every string
		// and must not make the condition trivially true.
		if key == "" {
			continue
		}

		if strings.Contains(streamValues, key) {

			switch coType {

			case "exclude":
				return false

			case "include":
				return true

			}

		}

	}

	return
}

// Threadfin M3U Datei erstellen
func buildM3U(groups []string) (m3u string, err error) {

	var imgc = imagesCache()
	// Preserve every active channel as a distinct entry by iteration order, not keyed by number
	type channelEntry struct {
		idx int
		ch  XEPGChannelStruct
	}
	var entries []channelEntry

	// Build a map of group -> expectedCount from Data.Playlist.M3U.Groups.Text (format: "Group (N)")
	dataMutex.RLock()
	groupsText := Data.Playlist.M3U.Groups.Text
	dataMutex.RUnlock()
	channels := snapshotXEPGChannels()
	expectedGroupCount := make(map[string]int)
	for _, label := range groupsText {
		// label example: "nfl (42)"
		open := strings.LastIndex(label, " (")
		close := strings.LastIndex(label, ")")
		if open > 0 && close > open+2 {
			name := label[:open]
			countStr := label[open+2 : close]
			if n, e := strconv.Atoi(countStr); e == nil {
				expectedGroupCount[name] = n
			}
		}
	}

	// Count deactivated channels per group
	deactivatedPerGroup := make(map[string]int)
	for _, dxc := range channels {
		var ch XEPGChannelStruct
		if err := json.Unmarshal([]byte(mapToJSON(dxc)), &ch); err == nil {
			group := ch.XGroupTitle
			if ch.XCategory != "" {
				group = ch.XCategory
			}
			if group == "" {
				group = ch.GroupTitle
			}
			if !ch.XActive || ch.XHideChannel || channelInQuarantine(ch) {
				deactivatedPerGroup[group] = deactivatedPerGroup[group] + 1
			}
		}
	}

	for _, dxc := range channels {
		var xepgChannel XEPGChannelStruct
		err := json.Unmarshal([]byte(mapToJSON(dxc)), &xepgChannel)
		if err == nil {
			if xepgChannel.TvgName == "" {
				xepgChannel.TvgName = xepgChannel.Name
			}
			if xepgChannel.XActive && !xepgChannel.XHideChannel && !channelInQuarantine(xepgChannel) {
				if len(groups) > 0 {

					if indexOfString(xepgChannel.XGroupTitle, groups) == -1 {
						goto Done
					}

				}
				entries = append(entries, channelEntry{idx: len(entries), ch: xepgChannel})
			}
		}

	Done:
	}

	// Prepare header
	var xmltvURL = fmt.Sprintf("%s://%s/xmltv/threadfin.xml", System.ServerProtocol.XML, System.Domain)
	if Settings.ForceHttps && Settings.HttpsThreadfinDomain != "" {
		xmltvURL = fmt.Sprintf("https://%s/xmltv/threadfin.xml", Settings.HttpsThreadfinDomain)
	}
	header := fmt.Sprintf(`#EXTM3U url-tvg="%s" x-tvg-url="%s"`+"\n", xmltvURL, xmltvURL)

	// If generating the full file, stream to a temporary file in the same
	// folder and rename it over threadfin.m3u at the end, so a fetch
	// during regeneration (or a failed build) never sees a truncated
	// playlist. The unique temp name also keeps concurrent builds from
	// tearing each other's file; the last rename wins.
	var writer *bufio.Writer
	var file *os.File
	var filename string
	if len(groups) == 0 {
		filename = System.Folder.Data + "threadfin.m3u"
		file, err = os.CreateTemp(System.Folder.Data, "threadfin.m3u.tmp-*")
		if err != nil {
			return "", err
		}
		defer os.Remove(file.Name())              // no-op after a successful rename
		writer = bufio.NewWriterSize(file, 1<<20) // 1MB buffer
		if _, err = writer.WriteString(header); err != nil {
			file.Close()
			return "", err
		}
	} else {
		m3u = header
	}

	// Sort entries by tvg-chno numerically, with deterministic tie-breaks:
	// entries come from map iteration, so equal channel numbers must not
	// shuffle between builds.
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i].ch, entries[j].ch

		// Try to parse as numbers for proper numeric sorting
		numI, errI := strconv.ParseFloat(a.TvgChno, 64)
		numJ, errJ := strconv.ParseFloat(b.TvgChno, 64)

		if errI == nil && errJ == nil && numI != numJ {
			return numI < numJ
		}
		// If one is a number and other isn't, number comes first
		if errI == nil && errJ != nil {
			return true
		}
		if errI != nil && errJ == nil {
			return false
		}
		if a.TvgChno != b.TvgChno {
			return a.TvgChno < b.TvgChno
		}
		if a.XName != b.XName {
			return a.XName < b.XName
		}
		if a.XChannelID != b.XChannelID {
			return a.XChannelID < b.XChannelID
		}
		return a.XEPG < b.XEPG
	})

	// Avoid duplicate exact stream URLs within the same group and cap per-group by expected minus deactivated
	seenURLInGroup := make(map[string]struct{})
	emittedGroupCount := make(map[string]int)
	var droppedByCap, droppedByDedup, droppedByError int
	for _, e := range entries {
		var channel = e.ch

		group := channel.XGroupTitle
		if channel.XCategory != "" {
			group = channel.XCategory
		}
		if group == "" {
			group = channel.GroupTitle
		}

		// Determine allowed active count = expected - deactivated
		if expected, ok := expectedGroupCount[group]; ok {
			allowed := expected - deactivatedPerGroup[group]
			if allowed < 0 {
				allowed = 0
			}
			if emittedGroupCount[group] >= allowed {
				droppedByCap++
				continue
			}
		}

		// Note: ForceHttps applies to the Threadfin stream URL inside
		// createStreamingURL. The provider URL (channel.URL) must never
		// be rewritten to https://<provider host>:<https port> — that
		// broke the upstream connection and poisoned StreamInfo.URL.

		logo := ""
		if channel.TvgLogo != "" {
			logo = imgc.Image.GetURL(channel.TvgLogo, Settings.HttpThreadfinDomain, Settings.Port, Settings.ForceHttps, Settings.HttpsPort, Settings.HttpsThreadfinDomain)
		}
		var parameter = fmt.Sprintf(`#EXTINF:0 channelID="%s" tvg-chno="%s" tvg-name="%s" tvg-id="%s" tvg-logo="%s" group-title="%s",%s`+"\n", channel.XEPG, channel.XChannelID, channel.XName, channel.XChannelID, logo, group, channel.XName)
		var stream, err = createStreamingURL("M3U", channel.FileM3UID, channel.XChannelID, channel.XName, channel.URL, channel.BackupChannel1, channel.BackupChannel2, channel.BackupChannel3)
		if err != nil {
			droppedByError++
			continue
		}
		key := group + "|" + stream
		if _, ok := seenURLInGroup[key]; ok {
			droppedByDedup++
			continue
		}
		seenURLInGroup[key] = struct{}{}
		if writer != nil {
			if _, err = writer.WriteString(parameter); err != nil {
				file.Close()
				return "", err
			}
			if _, err = writer.WriteString(stream + "\n"); err != nil {
				file.Close()
				return "", err
			}
		} else {
			m3u = m3u + parameter + stream + "\n"
		}
		emittedGroupCount[group] = emittedGroupCount[group] + 1

	}

	if droppedByCap+droppedByDedup+droppedByError > 0 {
		showInfo(fmt.Sprintf("buildM3U: %d active channels dropped (group cap: %d, duplicate stream in group: %d, streaming URL error: %d)",
			droppedByCap+droppedByDedup+droppedByError, droppedByCap, droppedByDedup, droppedByError))
	}

	if writer != nil {
		if err = writer.Flush(); err != nil {
			file.Close()
			return "", err
		}
		if err = file.Chmod(0644); err != nil {
			file.Close()
			return "", err
		}
		if err = file.Close(); err != nil {
			return "", err
		}
		// Empty-playlist guard (F7): a build that emitted zero
		// channels must never overwrite a threadfin.m3u that holds
		// channels — clients fetching it (Jellyfin) reject a
		// header-only playlist as an unreachable provider. The old
		// file stays served and is returned; first boot, where no
		// non-empty file exists, writes the empty playlist as before.
		emitted := 0
		for _, n := range emittedGroupCount {
			emitted += n
		}
		if emitted == 0 && fileContainsMarker(filename, "#EXTINF") {
			ShowError(fmt.Errorf("buildM3U: generated playlist has zero channels; keeping the existing %s instead of overwriting it", filename), 000)
			content, readErr := os.ReadFile(filename)
			if readErr != nil {
				return "", readErr
			}
			return string(content), nil
		}
		if err = os.Rename(file.Name(), filename); err != nil {
			return "", err
		}
		// Return the content as well as writing the file: the caller
		// serves the return value, and an empty first response (file
		// did not exist yet) was the old behaviour.
		content, err := os.ReadFile(filename)
		if err != nil {
			return "", err
		}
		m3u = string(content)
	}

	return
}

// probeChannel runs ffprobe against a stream URL. The probe opens a real
// provider connection (one of the limited slots), so it is bounded: http(s)
// URLs only (no file://, pipe:, or option injection via a leading '-'),
// a 10s I/O timeout inside ffprobe and a 15s hard kill outside it.
func probeChannel(request RequestStruct) (string, string, string, error) {

	probeURL, err := url.Parse(request.ProbeURL)
	if err != nil || (probeURL.Scheme != "http" && probeURL.Scheme != "https") || probeURL.Host == "" {
		return "", "", "", fmt.Errorf("probe URL must be an http(s) URL: %s", redactLogText(request.ProbeURL))
	}

	ffmpegPath := Settings.FFmpegPath
	ffprobePath := strings.Replace(ffmpegPath, "ffmpeg", "ffprobe", 1)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, ffprobePath, "-rw_timeout", "10000000", "-v", "error", "-show_streams", "-of", "json", request.ProbeURL)
	cmd.WaitDelay = 5 * time.Second
	output, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", "", "", fmt.Errorf("ffprobe timed out after 15s for %s", redactLogText(request.ProbeURL))
		}
		return "", "", "", fmt.Errorf("failed to execute ffprobe: %v", err)
	}

	var ffprobeOutput FFProbeOutput
	err = json.Unmarshal(output, &ffprobeOutput)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to parse ffprobe output: %v", err)
	}

	var resolution, frameRate, audioChannels string

	for _, stream := range ffprobeOutput.Streams {
		if stream.CodecType == "video" {
			resolution = fmt.Sprintf("%dp", stream.Height)
			frameRateParts := strings.Split(stream.RFrameRate, "/")
			if len(frameRateParts) == 2 {
				frameRate = fmt.Sprintf("%d", parseFrameRate(frameRateParts))
			} else {
				frameRate = stream.RFrameRate
			}
		}
		if stream.CodecType == "audio" {
			audioChannels = stream.ChannelLayout
			if audioChannels == "" {
				switch stream.Channels {
				case 1:
					audioChannels = "Mono"
				case 2:
					audioChannels = "Stereo"
				case 6:
					audioChannels = "5.1"
				case 8:
					audioChannels = "7.1"
				default:
					audioChannels = fmt.Sprintf("%d channels", stream.Channels)
				}
			}
		}
	}

	return resolution, frameRate, audioChannels, nil
}

func parseFrameRate(parts []string) int {
	numerator, denom := 1, 1
	fmt.Sscanf(parts[0], "%d", &numerator)
	fmt.Sscanf(parts[1], "%d", &denom)
	if denom == 0 {
		return 0
	}
	return int(math.Round(float64(numerator) / float64(denom)))
}
