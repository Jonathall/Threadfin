package src

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"reflect"
	"strings"
	"time"
)

// Entwicklerinfos anzeigen
func showDevInfo() {

	if System.Dev == true {

		fmt.Print("\033[31m")
		fmt.Println("* * * * * D E V   M O D E * * * * *")
		fmt.Println("Version: ", System.Version)
		fmt.Println("Build:   ", System.Build)
		fmt.Println("* * * * * * * * * * * * * * * * * *")
		fmt.Print("\033[0m")
		fmt.Println()

	}

	return
}

// Alle Systemordner erstellen
func createSystemFolders() (err error) {

	e := reflect.ValueOf(&System.Folder).Elem()

	for i := 0; i < e.NumField(); i++ {

		var folder = e.Field(i).Interface().(string)

		err = checkFolder(folder)

		if err != nil {
			return
		}

	}

	// Config and backup hold provider credentials and password hashes:
	// tighten existing folders too, not only newly created ones (M41).
	// Best effort: a volume that refuses chmod must not block startup.
	os.Chmod(System.Folder.Config, 0700)
	os.Chmod(System.Folder.Backup, 0700)

	return
}

// Alle Systemdateien erstellen
func createSystemFiles() (err error) {
	var debug string
	for _, file := range SystemFiles {

		var filename = getPlatformFile(System.Folder.Config + file)

		err = checkFile(filename)
		if err != nil {
			if !os.IsNotExist(err) {
				return err
			}
			// File does not exist, will be created now
			err = saveMapToJSONFile(filename, make(map[string]interface{}))
			if err != nil {
				return
			}

			debug = fmt.Sprintf("Create File:%s", filename)
			showDebug(debug, 1)

		}

		// Corrective chmod: WriteFile(0600) in the auth package does not
		// change the mode of an already existing file (M41).
		os.Chmod(filename, 0600)

		switch file {

		case "authentication.json":
			System.File.Authentication = filename
		case "pms.json":
			System.File.PMS = filename
		case "settings.json":
			System.File.Settings = filename
		case "xepg.json":
			System.File.XEPG = filename
		case "urls.json":
			System.File.URLS = filename

		}

	}

	return
}

func updateUrlsJson() {

	getProviderData("m3u", "")
	getProviderData("hdhr", "")

	if Settings.EpgSource == "XEPG" {
		getProviderData("xmltv", "")
	}
	err := buildDatabaseDVR()
	if err != nil {
		ShowError(err, 0)
		return
	}

	buildXEPG(false)
}

// Einstellungen laden und default Werte setzen (Threadfin)
func loadSettings() (settings SettingsStruct, err error) {

	settingsMap, err := loadJSONFileToMap(System.File.Settings)
	if err != nil {
		return SettingsStruct{}, err
	}

	// Deafult Werte setzten
	var defaults = make(map[string]interface{})
	var dataMap = make(map[string]interface{})

	dataMap["xmltv"] = make(map[string]interface{})
	dataMap["m3u"] = make(map[string]interface{})
	dataMap["hdhr"] = make(map[string]interface{})

	defaults["api"] = false
	defaults["authentication.api"] = false
	defaults["authentication.m3u"] = false
	defaults["authentication.pms"] = false
	defaults["authentication.web"] = false
	defaults["authentication.xml"] = false
	defaults["backup.keep"] = 10
	defaults["backup.path"] = System.Folder.Backup
	defaults["buffer"] = "-"
	defaults["buffer.size.kb"] = 1024
	defaults["buffer.timeout"] = 500
	defaults["cache.images"] = false
	defaults["epgSource"] = "PMS"
	defaults["ffmpeg.options"] = System.FFmpeg.DefaultOptions
	defaults["vlc.options"] = System.VLC.DefaultOptions
	defaults["files"] = dataMap
	defaults["files.update"] = true
	defaults["filter"] = make(map[string]interface{})
	defaults["git.branch"] = System.Branch
	defaults["language"] = "en"
	defaults["log.entries.ram"] = 500
	defaults["mapping.first.channel"] = 1000
	defaults["xepg.replace.missing.images"] = true
	defaults["xepg.replace.channel.title"] = false
	defaults["m3u8.adaptive.bandwidth.mbps"] = 10
	defaults["port"] = "34400"
	defaults["ssdp"] = true
	defaults["storeBufferInRAM"] = true
	defaults["forceHttps"] = false
	defaults["excludeStreamHttps"] = false
	defaults["httpsPort"] = 443
	defaults["httpsThreadfinDomain"] = ""
	defaults["httpThreadfinDomain"] = ""
	defaults["enableNonAscii"] = false
	defaults["epgCategories"] = "Kids:kids|News:news|Movie:movie|Series:series|Sports:sports"
	defaults["epgCategoriesColors"] = "kids:mediumpurple|news:tomato|movie:royalblue|series:gold|sports:yellowgreen"
	defaults["tuner"] = 1
	defaults["update"] = []string{"0000"}
	defaults["user.agent"] = System.Name
	defaults["uuid"] = createUUID()
	defaults["udpxy"] = ""
	defaults["version"] = System.DBVersion
	defaults["ThreadfinAutoUpdate"] = true
	if isRunningInContainer() {
		defaults["ThreadfinAutoUpdate"] = false
	}
	defaults["temp.path"] = System.Folder.Temp

	// Default Werte setzen
	for key, value := range defaults {
		if _, ok := settingsMap[key]; !ok {
			settingsMap[key] = value
		}
	}
	err = json.Unmarshal([]byte(mapToJSON(settingsMap)), &settings)
	if err != nil {
		return SettingsStruct{}, err
	}

	// Remember keys the struct does not know (hand-edited, newer version)
	// so saveSettings writes them back instead of dropping them at every
	// startup (M33).
	preservedSettingsKeys = unknownSettingsKeys(settingsMap, settings)

	// Normalize nil maps from "null" values in a hand-edited or old
	// settings.json: assignment into a nil map panics later (M37).
	if settings.Filter == nil {
		settings.Filter = make(map[int64]interface{})
	}
	if settings.Files.M3U == nil {
		settings.Files.M3U = make(map[string]interface{})
	}
	if settings.Files.HDHR == nil {
		settings.Files.HDHR = make(map[string]interface{})
	}
	if settings.Files.XMLTV == nil {
		settings.Files.XMLTV = make(map[string]interface{})
	}
	if len(settings.TempPath) == 0 {
		settings.TempPath = defaultTempPath()
	}

	// Einstellungen von den Flags übernehmen
	if len(System.Flag.Port) > 0 {
		settings.Port = System.Flag.Port
	}

	if len(System.Flag.Branch) > 0 {
		settings.Branch = System.Flag.Branch
		showInfo(fmt.Sprintf("Git Branch:Switching Git Branch to -> %s", settings.Branch))
	}

	if len(settings.FFmpegPath) == 0 {
		settings.FFmpegPath = searchFileInOS("ffmpeg")
	}

	if len(settings.VLCPath) == 0 {
		settings.VLCPath = searchFileInOS("cvlc")
	}

	// Initialze virutal filesystem for the Buffer
	initBufferVFS()

	settings.Version = System.DBVersion

	err = saveSettings(settings)
	if err != nil {
		return SettingsStruct{}, err
	}

	// Warung wenn FFmpeg nicht gefunden wurde
	if len(Settings.FFmpegPath) == 0 && Settings.Buffer == "ffmpeg" {
		showWarning(2020)
	}

	if len(Settings.VLCPath) == 0 && Settings.Buffer == "vlc" {
		showWarning(2021)
	}

	return settings, nil
}

// Einstellungen speichern (Threadfin)
// preservedSettingsKeys holds settings.json keys unknown to
// SettingsStruct, merged back on every save (M33).
var preservedSettingsKeys = make(map[string]interface{})

func unknownSettingsKeys(settingsMap map[string]interface{}, settings SettingsStruct) map[string]interface{} {
	known := jsonToMap(mapToJSON(settings))
	unknown := make(map[string]interface{})
	for key, value := range settingsMap {
		if _, ok := known[key]; !ok {
			unknown[key] = value
		}
	}
	return unknown
}

func defaultTempPath() string {
	return getPlatformPath(os.TempDir() + string(os.PathSeparator) + System.AppName + string(os.PathSeparator))
}

func saveSettings(settings SettingsStruct) (err error) {

	// Serialize saves (C6): concurrent callers (provider refresh,
	// DVR compatibility, UI) interleaved marshal/write/assign.
	settingsSaveMutex.Lock()
	defer settingsSaveMutex.Unlock()

	// 0 is not offered by the UI (5-50) and means "unset"; a negative
	// hand-edited value must never reach the backup rotation (M35).
	if settings.BackupKeep < 1 {
		settings.BackupKeep = 10
	}

	if len(settings.BackupPath) == 0 {
		settings.BackupPath = System.Folder.Backup
	}

	if settings.BufferTimeout < 0 {
		settings.BufferTimeout = 0
	}

	// A temp.path overlapping config/data/backup (typo, copied path)
	// must not become the recursively wiped folder: fall back to the
	// default temp folder and say so (M34).
	tempErr := validateTempPath(settings.TempPath)
	if tempErr == nil && pathsOverlap(settings.TempPath, settings.BackupPath) {
		tempErr = fmt.Errorf("temp.path %s overlaps backup.path %s", settings.TempPath, settings.BackupPath)
	}
	if tempErr != nil {
		err := tempErr
		ShowError(err, 0)
		showInfo("Temp Folder:falling back to default temp folder")
		settings.TempPath = defaultTempPath()
	}

	System.Folder.Temp = settings.TempPath + settings.UUID + string(os.PathSeparator)

	settingsMap := jsonToMap(mapToJSON(settings))
	for key, value := range preservedSettingsKeys {
		if _, ok := settingsMap[key]; !ok {
			settingsMap[key] = value
		}
	}

	err = writeByteToFile(System.File.Settings, []byte(mapToJSON(settingsMap)))
	if err != nil {
		return
	}

	settingsFilesMutex.Lock()
	Settings = settings
	settingsFilesMutex.Unlock()

	if System.Dev == true {
		Settings.UUID = "2019-01-DEV-Threadfin!"
	}

	setDeviceID()

	return
}

// Zugriff über die Domain ermöglichen
func setGlobalDomain(domain string) {

	System.Domain = domain

	switch Settings.AuthenticationPMS {
	case true:
		System.Addresses.DVR = "username:password@" + System.Domain
	case false:
		System.Addresses.DVR = System.Domain
	}

	switch Settings.AuthenticationM3U {
	case true:
		System.Addresses.M3U = System.ServerProtocol.M3U + "://" + System.Domain + "/m3u/threadfin.m3u?username=xxx&password=yyy"
	case false:
		System.Addresses.M3U = System.ServerProtocol.M3U + "://" + System.Domain + "/m3u/threadfin.m3u"
	}

	switch Settings.AuthenticationXML {
	case true:
		System.Addresses.XML = System.ServerProtocol.XML + "://" + System.Domain + "/xmltv/threadfin.xml?username=xxx&password=yyy"
	case false:
		System.Addresses.XML = System.ServerProtocol.XML + "://" + System.Domain + "/xmltv/threadfin.xml"
	}

	if Settings.EpgSource != "XEPG" {
		log.Println("SOURCE: ", Settings.EpgSource)
		System.Addresses.M3U = getErrMsg(2106)
		System.Addresses.XML = getErrMsg(2106)
	}

	return
}

// UUID generieren
func createUUID() (uuid string) {
	uuid = time.Now().Format("2006-01") + "-" + randomString(4) + "-" + randomString(6)
	return
}

// Eindeutige Geräte ID für Plex generieren
func setDeviceID() {

	var id = Settings.UUID

	switch Settings.Tuner {
	case 1:
		System.DeviceID = id

	default:
		System.DeviceID = fmt.Sprintf("%s:%d", id, Settings.Tuner)
	}

	return
}

// copyStreamInfo deep-copies the backup pointers so callers can
// trim or marshal the result without racing the cached entry.
func copyStreamInfo(info StreamInfo) StreamInfo {
	for _, slot := range []**BackupStream{&info.BackupChannel1, &info.BackupChannel2, &info.BackupChannel3} {
		if *slot != nil {
			backup := **slot
			*slot = &backup
		}
	}
	return info
}

// resetStreamingURLS clears the streaming URL cache under its lock
// and returns the empty map to persist, so callers never marshal
// the live map while stream requests insert into it (C6).
func resetStreamingURLS() map[string]StreamInfo {
	streamingURLsMutex.Lock()
	defer streamingURLsMutex.Unlock()
	Data.Cache.StreamingURLS = make(map[string]StreamInfo)
	return Data.Cache.StreamingURLS
}

// snapshotStreamingURLS copies the cache for marshaling outside the
// lock.
func snapshotStreamingURLS() map[string]StreamInfo {
	streamingURLsMutex.RLock()
	defer streamingURLsMutex.RUnlock()
	snapshot := make(map[string]StreamInfo, len(Data.Cache.StreamingURLS))
	for id, info := range Data.Cache.StreamingURLS {
		snapshot[id] = copyStreamInfo(info)
	}
	return snapshot
}

// Provider Streaming-URL zu Threadfin Streaming-URL konvertieren
func createStreamingURL(streamingType, playlistID, channelNumber, channelName, url string, backup_channel_1 *BackupStream, backup_channel_2 *BackupStream, backup_channel_3 *BackupStream) (streamingURL string, err error) {

	var streamInfo StreamInfo
	var serverProtocol string

	var urlID = getMD5(fmt.Sprintf("%s-%s", playlistID, url))

	// Get-or-create under the cache lock (C6): lineup generation
	// inserts here while stream requests and resets touch the same
	// map. Only the map access is locked; URL formatting below is
	// outside.
	streamingURLsMutex.Lock()
	if Data.Cache.StreamingURLS == nil {
		Data.Cache.StreamingURLS = make(map[string]StreamInfo)
	}
	if s, ok := Data.Cache.StreamingURLS[urlID]; ok {
		streamInfo = copyStreamInfo(s)
	} else {
		streamInfo.URL = url
		streamInfo.BackupChannel1 = backup_channel_1
		streamInfo.BackupChannel2 = backup_channel_2
		streamInfo.BackupChannel3 = backup_channel_3
		streamInfo.Name = channelName
		streamInfo.PlaylistID = playlistID
		streamInfo.ChannelNumber = channelNumber
		streamInfo.URLid = urlID

		Data.Cache.StreamingURLS[urlID] = copyStreamInfo(streamInfo)
	}
	streamingURLsMutex.Unlock()

	switch streamingType {

	case "DVR":
		serverProtocol = System.ServerProtocol.DVR

	case "M3U":
		serverProtocol = System.ServerProtocol.M3U

	}

	systemMutex.Lock()
	if Settings.ForceHttps {
		if Settings.HttpsThreadfinDomain != "" {
			serverProtocol = "https"
			System.Domain = Settings.HttpsThreadfinDomain
		}
	}
	domain := System.Domain
	systemMutex.Unlock()

	streamingURL = fmt.Sprintf("%s://%s/stream/%s", serverProtocol, domain, streamInfo.URLid)
	return
}

func getStreamInfo(urlID string) (streamInfo StreamInfo, err error) {

	streamingURLsMutex.RLock()
	empty := len(Data.Cache.StreamingURLS) == 0
	streamingURLsMutex.RUnlock()

	if empty {
		// Lazy load outside the lock, install only if still empty:
		// a concurrent lineup build may have populated the cache
		// meanwhile, and overwriting it would drop live entries.
		tmp, err := loadJSONFileToMap(System.File.URLS)
		if err != nil {
			return streamInfo, err
		}

		var loaded map[string]StreamInfo
		err = json.Unmarshal([]byte(mapToJSON(tmp)), &loaded)
		if err != nil {
			return streamInfo, err
		}

		streamingURLsMutex.Lock()
		if len(Data.Cache.StreamingURLS) == 0 {
			Data.Cache.StreamingURLS = loaded
		}
		streamingURLsMutex.Unlock()
	}

	streamingURLsMutex.RLock()
	s, ok := Data.Cache.StreamingURLS[urlID]
	if ok {
		s = copyStreamInfo(s)
	}
	streamingURLsMutex.RUnlock()

	if ok {
		s.URL = strings.Trim(s.URL, "\r\n")
		for _, backup := range []*BackupStream{s.BackupChannel1, s.BackupChannel2, s.BackupChannel3} {
			if backup != nil {
				backup.URL = strings.Trim(backup.URL, "\r\n")
			}
		}

		streamInfo = s
	} else {
		err = errors.New("streaming error")
	}

	return
}

func isRunningInContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err != nil {
		return false
	}
	return true
}

// claimImageCaching atomically claims the image-cache slot. It is used
// both by the caching goroutines (claimed before launch, M40) and by the
// maintenance purge, so deletion and caching never run at the same time.
func claimImageCaching() bool {
	systemMutex.Lock()
	defer systemMutex.Unlock()
	if System.ImageCachingInProgress != 0 {
		return false
	}
	System.ImageCachingInProgress = 1
	return true
}

func releaseImageCaching() {
	systemMutex.Lock()
	defer systemMutex.Unlock()
	System.ImageCachingInProgress = 0
}
