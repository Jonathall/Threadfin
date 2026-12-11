package src

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	m3u "threadfin/src/internal/m3u-parser"
)

// fileType: Welcher Dateityp soll aktualisiert werden (m3u, hdhr, xml) | fileID: Update einer bestimmten Datei (Provider ID)
func getProviderData(fileType, fileID string) (err error) {

	// One download run per file type (C6): maintenance and a UI
	// update previously downloaded the same provider files
	// concurrently and mutated the same counter maps.
	releaseClaim, claimed := claimProviderDownload(fileType)
	if !claimed {
		showInfo("Update:" + fileType + " download already in progress, skipping")
		return nil
	}
	defer releaseClaim()

	var fileExtension, serverFileName string
	var body = make([]byte, 0)
	var newProvider = false
	var dataMap = make(map[string]interface{})

	var saveDateFromProvider = func(fileSource, serverFileName, id string, body []byte) (err error) {

		var data = make(map[string]interface{})

		if value, ok := dataMap[id].(map[string]interface{}); ok {
			data = value
		} else {
			data["id.provider"] = id
			dataMap[id] = data
		}

		// Default keys für die Providerdaten
		var keys = []string{"name", "description", "type", "file." + System.AppName, "file.source", "tuner", "http_proxy.ip", "http_proxy.port", "last.update", "compatibility", "counter.error", "counter.download", "provider.availability"}

		for _, key := range keys {

			if _, ok := data[key]; !ok {

				switch key {

				case "name":
					data[key] = serverFileName

				case "description":
					data[key] = ""

				case "type":
					data[key] = fileType

				case "file." + System.AppName:
					data[key] = id + fileExtension

				case "file.source":
					data[key] = fileSource

				case "http_proxy.ip":
					data[key] = ""

				case "http_proxy.port":
					data[key] = ""

				case "last.update":
					data[key] = time.Now().Format("2006-01-02 15:04:05")

				case "tuner":
					if fileType == "m3u" || fileType == "hdhr" {
						if _, ok := data[key].(float64); !ok {
							data[key] = 1
						}
					}

				case "compatibility":
					data[key] = make(map[string]interface{})

				case "counter.download":
					data[key] = 0.0

				case "counter.error":
					data[key] = 0.0

				case "provider.availability":
					data[key] = 100
				}

			}

		}

		if _, ok := data["id.provider"]; !ok {
			data["id.provider"] = id
		}

		// Datei extrahieren
		body, err = extractGZIP(body, fileSource)
		if err != nil {
			ShowError(err, 000)
			return
		}

		// Daten überprüfen
		showInfo("Check File:" + fileSource)

		switch fileType {

		case "m3u":
			newM3u, err := m3u.MakeInterfaceFromM3U(body)
			if err != nil {
				return err
			}
			if len(newM3u) == 0 {
				return fmt.Errorf("refusing to replace playlist with an empty M3U (0 channels parsed)")
			}

			var m3uContent strings.Builder
			m3uContent.WriteString("#EXTM3U\n")

			for _, channel := range newM3u {
				channelMap, ok := channel.(map[string]string)
				if !ok {
					continue
				}

				m3uContent.WriteString(formatExtinfLine(channelMap) + "\n")
				// Preserved per-stream directives (#EXTVLCOPT,
				// #EXTGRP, #KODIPROP, #EXTHTTP) go back between the
				// #EXTINF line and the URL, where players read them.
				for _, directive := range strings.Split(channelMap["_directives"], "\n") {
					if strings.HasPrefix(directive, "#") {
						m3uContent.WriteString(directive + "\n")
					}
				}
				m3uContent.WriteString(resolveStreamURL(fileSource, channelMap["url"]) + "\n")
			}

			m3uBytes := []byte(m3uContent.String())
			body = m3uBytes

		case "hdhr":
			var lineup interface{}
			lineup, err = jsonToInterface(string(body))
			if err == nil {
				err = validateHDHRLineup(lineup)
			}

		case "xmltv":
			err = checkXMLCompatibility(id, body)

		}

		if err != nil {
			return
		}

		fileName, _ := data["file."+System.AppName].(string)
		if fileName == "" {
			fileName = id + fileExtension
		}
		var filePath = System.Folder.Data + fileName

		err = writeByteToFile(filePath, body)

		if err == nil {
			data["last.update"] = time.Now().Format("2006-01-02 15:04:05")
			data["counter.download"] = providerCounter(data, "counter.download") + 1
		}

		return

	}

	switch fileType {

	case "m3u":
		fileExtension = ".m3u"

	case "hdhr":
		fileExtension = ".json"

	case "xmltv":
		fileExtension = ".xml"

	}

	// Mutate a clone during the downloads, publish per provider
	// below: stream admission reads the live entries meanwhile.
	dataMap = cloneProviderMap(getSettingsFiles(fileType))

	var providerErrs []error

	for dataID, d := range dataMap {

		data, ok := d.(map[string]interface{})
		if !ok {
			providerErrs = append(providerErrs, fmt.Errorf("provider %s: malformed settings entry, skipping", dataID))
			continue
		}
		fileSource, _ := data["file.source"].(string)
		fileSource = strings.TrimSpace(fileSource)
		httpProxyIp, _ := data["http_proxy.ip"].(string)
		httpProxyPort, _ := data["http_proxy.port"].(string)
		var httpProxyUrl = ""
		if httpProxyIp != "" && httpProxyPort != "" {
			httpProxyUrl = fmt.Sprintf("http://%s:%s", httpProxyIp, httpProxyPort)
		}

		newProvider = false

		if _, ok := data["new"]; ok {
			newProvider = true
			delete(data, "new")
		}

		// Wenn eine ID vorhanden ist und nicht mit der aus der Datanbank übereinstimmt, wird die Aktualisierung übersprungen (goto)
		if len(fileID) > 0 && newProvider == false {
			if dataID != fileID {
				goto Done
			}
		}

		switch fileType {

		case "hdhr":

			// Laden vom HDHomeRun Tuner
			showInfo("Tuner:" + fileSource)
			var tunerURL = "http://" + fileSource + "/lineup.json"
			serverFileName, body, err = downloadFileFromServer(tunerURL, httpProxyUrl)

		default:

			if lowerSource := strings.ToLower(fileSource); strings.HasPrefix(lowerSource, "http://") || strings.HasPrefix(lowerSource, "https://") {

				// Laden vom Remote Server
				showInfo("Download:" + fileSource)
				serverFileName, body, err = downloadFileFromServer(fileSource, httpProxyUrl)

			} else {

				// Laden einer lokalen Datei
				showInfo("Open:" + fileSource)

				err = checkFile(fileSource)
				if err == nil {
					body, err = readByteFromFile(fileSource)
					serverFileName = getFilenameFromPath(fileSource)
				}

			}

		}

		if err == nil {

			err = saveDateFromProvider(fileSource, serverFileName, dataID, body)
			if err == nil {
				showInfo("Save File:" + fileSource + " [ID: " + dataID + "]")
			}

		}

		if err != nil {

			ShowError(err, 000)
			var downloadErr = err

			if newProvider == false {

				// Prüfen ob ältere Datei vorhanden ist
				var file = System.Folder.Data + dataID + fileExtension

				err = checkFile(file)
				if err == nil {

					if len(fileID) == 0 {
						showWarning(1011)
					}

					err = downloadErr
				}

				// Fehler Counter um 1 erhöhen. The counters may not
				// exist yet (they are only created on a successful
				// download), so read them through providerCounter
				// instead of asserting float64.
				if value, ok := dataMap[dataID].(map[string]interface{}); ok {

					value["counter.error"] = providerCounter(value, "counter.error") + 1
					value["counter.download"] = providerCounter(value, "counter.download") + 1

				}

			} else {
				return downloadErr
			}

		}

		// Berechnen der Fehlerquote
		if newProvider == false {

			if value, ok := dataMap[dataID].(map[string]interface{}); ok {

				counterError := providerCounter(value, "counter.error")
				counterDownload := providerCounter(value, "counter.download")

				if counterError == 0 || counterDownload == 0 {
					if counterError == 0 {
						value["provider.availability"] = 100
					} else {
						value["provider.availability"] = 0
					}
				} else {
					value["provider.availability"] = int(counterError*100/counterDownload*-1 + 100)
				}

			}

		}

		setSettingsFiles(fileType, dataMap)

		switch fileType {

		case "xmltv":
			xmltvCacheMutex.Lock()
			delete(Data.Cache.XMLTV, System.Folder.Data+dataID+fileExtension)
			xmltvCacheMutex.Unlock()

		}

		saveSettings(Settings)

	Done:
		// Keep every provider's error, not just the last one's.
		if err != nil {
			providerErrs = append(providerErrs, err)
			err = nil
		}
	}

	return errors.Join(providerErrs...)
}

// Bounds for provider downloads. There is deliberately NO total timeout:
// playlist and XMLTV files can be very large and served slowly, so a fixed
// cap aborts legitimate updates. (A 30s default derived from the stream
// buffer timeout was introduced in the 1.2.38-1.2.40 dev cycle;
// buffer.timeout is a per-stream setting in milliseconds, unrelated to
// download duration.) What is bounded instead is inactivity — no response
// headers, or no body bytes, for providerDownloadIdleTimeout — and the
// total size, so a stalled or endless response cannot wedge the refresh
// goroutine or exhaust memory.
const providerDownloadIdleTimeout = 60 * time.Second
const providerDownloadMaxBytes = 512 << 20

// providerRedirectPolicy caps redirects and refuses an https -> http
// downgrade, which would resend the provider credentials in clear text.
func providerRedirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 && via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme == "http" {
		return fmt.Errorf("refusing https to http redirect downgrade to %s", redactLogText(req.URL.String()))
	}
	return nil
}

// readAllWithIdleTimeout reads body fully, failing if no bytes arrive for
// idle or if the payload grows past maxBytes. The deadline slides with
// every chunk, so a slow but progressing download is never cut.
func readAllWithIdleTimeout(body io.ReadCloser, idle time.Duration, maxBytes int64) ([]byte, error) {
	type chunk struct {
		data []byte
		err  error
	}
	chunks := make(chan chunk)
	done := make(chan struct{})
	defer close(done)

	go func() {
		for {
			buf := make([]byte, 32*1024)
			n, err := body.Read(buf)
			select {
			case chunks <- chunk{buf[:n], err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	var out []byte
	for {
		timer := time.NewTimer(idle)
		select {
		case c := <-chunks:
			timer.Stop()
			if len(c.data) > 0 {
				out = append(out, c.data...)
				if int64(len(out)) > maxBytes {
					body.Close()
					return nil, fmt.Errorf("provider download exceeds %d bytes, refusing", maxBytes)
				}
			}
			if c.err != nil {
				if c.err == io.EOF {
					return out, nil
				}
				return nil, c.err
			}
		case <-timer.C:
			body.Close()
			return nil, fmt.Errorf("provider download stalled: no data for %s", idle)
		}
	}
}

// sanitizeDownloadError strips the full provider URL (credentials in the
// query) out of *url.Error values before they can reach logs or the UI.
func sanitizeDownloadError(providerURL string, err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("download %s failed: %v", redactLogText(providerURL), urlErr.Err)
	}
	return err
}

func downloadFileFromServer(providerURL string, proxyUrl string) (filename string, body []byte, err error) {
	if _, err = url.ParseRequestURI(providerURL); err != nil {
		return "", nil, fmt.Errorf("invalid provider URL %s", redactLogText(providerURL))
	}

	// Clone the default transport so dial/TLS timeouts survive, including
	// on the proxy path (a bare &http.Transport{} loses them all).
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = providerDownloadIdleTimeout

	if proxyUrl != "" {
		proxyURL, err := url.Parse(proxyUrl)
		if err != nil {
			return "", nil, fmt.Errorf("invalid proxy URL %s", redactLogText(proxyUrl))
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	}

	httpClient := &http.Client{
		Transport:     transport,
		CheckRedirect: providerRedirectPolicy,
	}

	req, err := http.NewRequest("GET", providerURL, nil)
	if err != nil {
		return "", nil, sanitizeDownloadError(providerURL, err)
	}

	req.Header.Set("User-Agent", Settings.UserAgent)

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", nil, sanitizeDownloadError(providerURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("%d: %s %s", resp.StatusCode, redactLogText(providerURL), http.StatusText(resp.StatusCode))
		return
	}

	// Get filename from the header. The header is remote-controlled: a
	// "filename" token without '=' must not panic, and the value is only
	// ever used as a display name, never as a path.
	var index = strings.Index(resp.Header.Get("Content-Disposition"), "filename")

	if index > -1 {
		var headerFilename = resp.Header.Get("Content-Disposition")[index:]
		if value := strings.SplitN(headerFilename, `=`, 2); len(value) == 2 {
			f := strings.SplitN(value[1], `;`, 2)[0]
			f = strings.Replace(f, `"`, "", -1)
			filename = getFilenameFromPath(strings.ReplaceAll(strings.TrimSpace(f), `\`, "/"))
			if filename != "." {
				showInfo("Header filename:" + filename)
			}
		}
	}
	if filename == "" || filename == "." {
		var cleanFilename = strings.SplitN(getFilenameFromPath(providerURL), "?", 2)
		filename = cleanFilename[0]
	}

	body, err = readAllWithIdleTimeout(resp.Body, providerDownloadIdleTimeout, providerDownloadMaxBytes)
	if err != nil {
		return "", nil, err
	}

	return
}

// providerCounter reads a numeric provider counter that may be missing or
// stored as int (defaults) instead of float64 (JSON round-trip).
func providerCounter(data map[string]interface{}, key string) float64 {
	switch value := data[key].(type) {
	case float64:
		return value
	case int:
		return float64(value)
	case int64:
		return float64(value)
	}
	return 0
}

// knownExtinfKeys are written explicitly by formatExtinfLine; every other
// parsed attribute is re-emitted after them, sorted, so provider attributes
// (catchup, tvg-shift, ...) survive the local re-emission instead of being
// dropped. Internal parser keys are never emitted.
var knownExtinfKeys = map[string]bool{
	"tvg-id": true, "tvg-name": true, "tvg-chno": true, "tvg-logo": true,
	"group-title": true, "name": true, "url": true,
	"_values": true, "_uuid.key": true, "_uuid.value": true, "_directives": true,
}

func formatExtinfLine(channelMap map[string]string) string {
	attr := func(key string) string {
		// A value parsed from single quotes may contain a double quote;
		// emitting it raw would corrupt the line for the next parse.
		return strings.ReplaceAll(channelMap[key], `"`, `'`)
	}

	var b strings.Builder
	fmt.Fprintf(&b, `#EXTINF:-1 tvg-id="%s" tvg-name="%s" tvg-chno="%s" tvg-logo="%s" group-title="%s"`,
		attr("tvg-id"), attr("tvg-name"), attr("tvg-chno"), attr("tvg-logo"), attr("group-title"))

	var extra []string
	for key := range channelMap {
		if !knownExtinfKeys[key] {
			extra = append(extra, key)
		}
	}
	sort.Strings(extra)
	for _, key := range extra {
		fmt.Fprintf(&b, ` %s="%s"`, key, attr(key))
	}

	b.WriteString("," + channelMap["name"])
	return b.String()
}

// resolveStreamURL resolves a relative stream URL against the playlist
// source URL. Absolute URLs (any scheme: http, udp, rtp, ...) and local
// file sources are returned unchanged.
func resolveStreamURL(fileSource, streamURL string) string {
	if streamURL == "" {
		return streamURL
	}
	if u, err := url.Parse(streamURL); err == nil && u.Scheme != "" {
		return streamURL
	}
	base, err := url.Parse(fileSource)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") {
		return streamURL
	}
	ref, err := url.Parse(streamURL)
	if err != nil {
		return streamURL
	}
	return base.ResolveReference(ref).String()
}

// validateHDHRLineup refuses a lineup payload that is not a non-empty JSON
// array, so an empty or malformed-but-valid response cannot replace the
// previously downloaded lineup.
func validateHDHRLineup(lineup interface{}) error {
	entries, ok := lineup.([]interface{})
	if !ok {
		return fmt.Errorf("refusing to replace HDHR lineup: payload is not a JSON array")
	}
	if len(entries) == 0 {
		return fmt.Errorf("refusing to replace HDHR lineup with an empty lineup (0 entries)")
	}
	return nil
}
