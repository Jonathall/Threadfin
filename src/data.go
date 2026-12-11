package src

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"threadfin/src/internal/authentication"
	"threadfin/src/internal/imgcache"
)

// Einstellungen ändern (WebUI)
func updateServerSettings(request RequestStruct) (settings SettingsStruct, err error) {

	var oldSettings = jsonToMap(mapToJSON(Settings))
	var newSettings = jsonToMap(mapToJSON(request.Settings))
	var reloadData = false
	var cacheImages = false
	var createXEPGFiles = false
	var debug string

	// -vvv [URL] --sout '#transcode{vcodec=mp4v, acodec=mpga} :standard{access=http, mux=ogg}'

	for key, value := range newSettings {

		if _, ok := oldSettings[key]; ok {

			switch key {

			case "tuner":
				showWarning(2105)

			case "epgSource":
				reloadData = true

			case "update":
				// Leerzeichen aus den Werten entfernen und Formatierung der Uhrzeit überprüfen (0000 - 2359)
				var newUpdateTimes = make([]string, 0)

				times, ok := value.([]interface{})
				if !ok {
					err = fmt.Errorf("update: expected a list of times")
					ShowError(err, 1012)
					return Settings, err
				}

				for _, v := range times {

					str, ok := v.(string)
					if !ok {
						err = fmt.Errorf("update: expected time strings")
						ShowError(err, 1012)
						return Settings, err
					}

					str = strings.Replace(str, " ", "", -1)

					_, err := time.Parse("1504", str)
					if err != nil {
						ShowError(err, 1012)
						return Settings, err
					}

					newUpdateTimes = append(newUpdateTimes, str)

				}

				newUpdateTimes = dedupeSchedules(newUpdateTimes)

				if len(newUpdateTimes) == 0 {
					//newUpdateTimes = append(newUpdateTimes, "0000")
				}

				value = newUpdateTimes

			case "cache.images":
				cacheImages = true

			case "xepg.replace.missing.images":
			case "xepg.replace.channel.title":
				createXEPGFiles = true

			case "backup.path":
				str, ok := value.(string)
				if !ok || len(strings.TrimSpace(str)) == 0 {
					err = fmt.Errorf("backup.path: expected a non-empty path")
					return Settings, err
				}
				value = strings.TrimRight(str, string(os.PathSeparator)) + string(os.PathSeparator)
				if filepath.Clean(value.(string)) == filepath.Dir(filepath.Clean(value.(string))) {
					err = fmt.Errorf("backup.path %s is a filesystem root", value)
					return Settings, err
				}
				if pathsOverlap(value.(string), Settings.TempPath) {
					err = fmt.Errorf("backup.path %s overlaps temp.path %s", value, Settings.TempPath)
					return Settings, err
				}
				err = checkFolder(value.(string))
				if err != nil {
					return
				}
				err = checkFilePermission(value.(string))
				if err != nil {
					return
				}

			case "temp.path":
				str, ok := value.(string)
				if !ok {
					err = fmt.Errorf("temp.path: expected a path")
					return Settings, err
				}
				value = strings.TrimRight(str, string(os.PathSeparator)) + string(os.PathSeparator)
				// Refuse a temp folder overlapping config/data/backup:
				// its instance subfolder is wiped recursively (M34).
				err = validateTempPath(value.(string))
				if err != nil {
					ShowError(err, 0)
					return Settings, err
				}
				err = checkFolder(value.(string))
				if err != nil {
					return
				}
				err = checkFilePermission(value.(string))
				if err != nil {
					return
				}

			case "ffmpeg.path", "vlc.path":
				path, ok := value.(string)
				if !ok {
					err = fmt.Errorf("%s: expected a path", key)
					return Settings, err
				}
				if len(path) > 0 {

					err = checkFile(path)
					if err != nil {
						return
					}

				}

			case "scheme.m3u", "scheme.xml":
				createXEPGFiles = true

			}

			oldSettings[key] = value

			switch fmt.Sprintf("%T", value) {

			case "bool":
				debug = fmt.Sprintf("Save Setting:Key: %s | Value: %t (%T)", key, value, value)

			case "string":
				debug = fmt.Sprintf("Save Setting:Key: %s | Value: %s (%T)", key, value, value)

			case "[]interface {}":
				debug = fmt.Sprintf("Save Setting:Key: %s | Value: %v (%T)", key, value, value)

			case "float64":
				debug = fmt.Sprintf("Save Setting:Key: %s | Value: %d (%T)", key, int(value.(float64)), value)

			default:
				debug = fmt.Sprintf("%T", value)
			}

			showDebug(debug, 1)

		}

	}

	// Einstellungen aktualisieren: validate on a candidate copy and only
	// commit through saveSettings, so a rejected change never leaves the
	// global Settings mutated in RAM but not on disk (M36).
	var candidate SettingsStruct
	err = json.Unmarshal([]byte(mapToJSON(oldSettings)), &candidate)
	if err != nil {
		return
	}

	if candidate.AuthenticationWEB == false {

		candidate.AuthenticationAPI = false
		candidate.AuthenticationM3U = false
		candidate.AuthenticationPMS = false
		candidate.AuthenticationWEB = false
		candidate.AuthenticationXML = false

	}

	// Buffer Einstellungen überprüfen
	if len(candidate.FFmpegOptions) == 0 {
		candidate.FFmpegOptions = System.FFmpeg.DefaultOptions
	}

	if len(candidate.VLCOptions) == 0 {
		candidate.VLCOptions = System.VLC.DefaultOptions
	}

	switch candidate.Buffer {

	case "ffmpeg":

		if len(candidate.FFmpegPath) == 0 {
			err = errors.New(getErrMsg(2020))
			return
		}

	case "vlc":

		if len(candidate.VLCPath) == 0 {
			err = errors.New(getErrMsg(2021))
			return
		}

	}

	err = saveSettings(candidate)
	if err == nil {

		settings = Settings

		if reloadData == true {

			err = buildDatabaseDVR()
			if err != nil {
				return
			}

			buildXEPG(false)

		}

		if cacheImages == true {

			if Settings.EpgSource == "XEPG" {

				var newImagesCache *imgcache.Cache
				newImagesCache, err = imgcache.New(System.Folder.ImagesCache, fmt.Sprintf("%s://%s/images/", System.ServerProtocol.WEB, System.Domain), Settings.CacheImages)
				setImagesCache(newImagesCache)
				if err != nil {
					ShowError(err, 0)
				}

				switch Settings.CacheImages {

				case false:
					createXMLTVFile()
					createM3UFile()

				case true:
					// Claim before launching so the maintenance purge
					// cannot delete the cache mid-write (M40).
					if imgc := imagesCache(); imgc != nil && claimImageCaching() {
						go func() {
							defer releaseImageCaching()

							createXMLTVFile()
							createM3UFile()

							showInfo("Image Caching:Images are cached")

							imgc.Image.Caching()
							showInfo("Image Caching:Done")

							buildXEPG(false)

						}()
					}

				}

			}

		}

		if createXEPGFiles == true {

			go func() {
				createXMLTVFile()
				createM3UFile()
			}()

		}

	}

	return
}

// Providerdaten speichern (WebUI)
func saveFiles(request RequestStruct, fileType string) (err error) {

	var filesMap = make(map[string]interface{})
	var newData = make(map[string]interface{})
	var indicator string
	var reloadData = false

	switch fileType {
	case "m3u":
		filesMap = cloneProviderMap(getSettingsFiles("m3u"))
		newData = request.Files.M3U
		indicator = "M"

	case "hdhr":
		filesMap = cloneProviderMap(getSettingsFiles("hdhr"))
		newData = request.Files.HDHR
		indicator = "H"

	case "xmltv":
		filesMap = cloneProviderMap(getSettingsFiles("xmltv"))
		newData = request.Files.XMLTV
		indicator = "X"
	}

	if filesMap == nil {
		filesMap = make(map[string]interface{})
	}

	// Snapshot for rollback: a failure before the settings are saved
	// must not leave RAM mutated with state disk does not have (M36).
	var snapshot = jsonToMap(mapToJSON(filesMap))
	var restoreSnapshot = func() {
		switch fileType {
		case "m3u":
			setSettingsFiles("m3u", snapshot)
		case "hdhr":
			setSettingsFiles("hdhr", snapshot)
		case "xmltv":
			setSettingsFiles("xmltv", snapshot)
		}
	}

	for dataID, data := range newData {

		dataMap, ok := data.(map[string]interface{})
		if !ok {
			restoreSnapshot()
			return fmt.Errorf("saveFiles: provider entry %s is not an object", dataID)
		}

		if dataID == "-" {

			// Neue Providerdatei
			dataID = indicator + randomString(19)
			dataMap["new"] = true
			filesMap[dataID] = dataMap

		} else {

			// Bereits vorhandene Providerdatei. An ID deleted in
			// another tab is an error, not a panic (M37).
			oldData, ok := filesMap[dataID].(map[string]interface{})
			if !ok {
				restoreSnapshot()
				return fmt.Errorf("saveFiles: provider %s no longer exists", dataID)
			}
			for key, value := range dataMap {
				oldData[key] = value
			}

		}

		switch fileType {

		case "m3u":
			setSettingsFiles("m3u", filesMap)

		case "hdhr":
			setSettingsFiles("hdhr", filesMap)

		case "xmltv":
			setSettingsFiles("xmltv", filesMap)

		}

		// Neue Providerdatei
		if _, ok := dataMap["new"]; ok {

			reloadData = true
			err = getProviderData(fileType, dataID)
			delete(dataMap, "new")
			// The download published its own clone (counters,
			// last.update); adopt it so the next entry does not
			// overwrite those updates with this stale clone.
			filesMap = cloneProviderMap(getSettingsFiles(fileType))

			if err != nil {
				restoreSnapshot()
				return err
			}

		}

		// Deletion: remove the entry now, but the local file only after
		// the settings save succeeded, so a crash or save failure never
		// leaves settings referencing a vanished provider (M36).
		var pendingFileRemoval string
		if _, ok := dataMap["delete"]; ok {
			pendingFileRemoval = removeProviderEntry(dataID, fileType)
			reloadData = true
		}

		err = saveSettings(Settings)
		if err != nil {
			restoreSnapshot()
			return err
		}

		if len(pendingFileRemoval) > 0 {
			os.RemoveAll(pendingFileRemoval)
		}

		// The snapshot for a possible next entry is the state just saved.
		snapshot = jsonToMap(mapToJSON(filesMap))

		if reloadData == true {

			err = buildDatabaseDVR()
			if err != nil {
				return err
			}

			buildXEPG(false)

		}

		// No reload of settings.json here: reassigning the global from a
		// possibly failed load zeroed Settings in RAM (M32). The state
		// just saved is already the state in RAM.

	}

	return
}

// Providerdaten manuell aktualisieren (WebUI)
func updateFile(request RequestStruct, fileType string) (err error) {

	var updateData = make(map[string]interface{})

	switch fileType {

	case "m3u":
		updateData = request.Files.M3U

	case "hdhr":
		updateData = request.Files.HDHR

	case "xmltv":
		updateData = request.Files.XMLTV
	}

	for dataID := range updateData {

		err = getProviderData(fileType, dataID)
		if err == nil {
			// For playlist updates, just update EPG data and Live Event channel names
			updateXEPG(false)
		}

	}

	return
}

// removeProviderEntry removes the provider entry from Settings and
// returns the local file path to delete once the settings are saved.
// It returns "" when there is nothing (safe) to remove.
func removeProviderEntry(dataID, fileType string) string {

	var removeData = make(map[string]interface{})
	var fileExtension string

	switch fileType {

	case "m3u":
		fileExtension = ".m3u"

	case "hdhr":
		fileExtension = ".json"

	case "xmltv":
		fileExtension = ".xml"
	}

	removeData = cloneProviderMap(getSettingsFiles(fileType))

	if _, ok := removeData[dataID]; !ok {
		return ""
	}

	delete(removeData, dataID)
	setSettingsFiles(fileType, removeData)

	// A dataID containing path separators must never turn the file
	// removal into a traversal outside the data folder.
	if filepath.Base(dataID) != dataID || strings.Contains(dataID, "..") {
		ShowError(fmt.Errorf("refusing to delete provider file for unsafe ID %s", dataID), 0)
		return ""
	}

	return System.Folder.Data + dataID + fileExtension
}

// Filtereinstellungen speichern (WebUI)
func saveFilter(request RequestStruct) (settings SettingsStruct, err error) {
	var filterMap = make(map[int64]interface{})
	var newData = make(map[int64]interface{})
	var defaultFilter FilterStruct

	defaultFilter.Active = true
	defaultFilter.CaseSensitive = false
	defaultFilter.LiveEvent = false

	// Clone-on-write (C6): mutating the live Settings.Filter map
	// raced UI marshals of the same map.
	settingsFilesMutex.RLock()
	filterMap = jsonToMapInt64(mapToJSON(Settings.Filter))
	settingsFilesMutex.RUnlock()
	if filterMap == nil {
		filterMap = make(map[int64]interface{})
	}
	newData = request.Filter

	// Snapshot for rollback on validation/save failure (M36).
	var snapshot = jsonToMapInt64(mapToJSON(filterMap))

	var createNewID = func() (id int64) {

	newID:
		if _, ok := filterMap[id]; ok {
			id++
			goto newID
		}

		return id
	}

	for dataID, data := range newData {

		dataMap, ok := data.(map[string]interface{})
		if !ok {
			setSettingsFilter(snapshot)
			return settings, fmt.Errorf("saveFilter: filter %d is not an object", dataID)
		}

		if dataID == -1 {

			// New Filter: store this filter only, not the whole request
			// (which persisted a bogus "-1" key inside the new filter).
			dataID = createNewID()
			filterMap[dataID] = jsonToMap(mapToJSON(dataMap))
		}

		// Update / delete filters
		for key, value := range dataMap {

			// Clear Filters
			if _, ok := dataMap["delete"]; ok {
				delete(filterMap, dataID)
				break
			}

			if filter, ok := dataMap["filter"].(string); ok {

				if len(filter) == 0 {

					err = errors.New(getErrMsg(1014))
					setSettingsFilter(snapshot)
					return settings, err
				}

			}

			if oldData, ok := filterMap[dataID].(map[string]interface{}); ok {
				oldData[key] = value
			}

		}

	}

	setSettingsFilter(filterMap)

	err = saveSettings(Settings)
	if err != nil {
		setSettingsFilter(snapshot)
		return settings, err
	}

	settings = Settings

	err = buildDatabaseDVR()
	if err != nil {
		return
	}

	buildXEPG(false)

	return
}

// validateXEpgMapping refuses a mapping that would wipe an existing
// one, and entries that are not channel objects (M38). Pure, for tests.
func validateXEpgMapping(newMapping map[string]interface{}, existingCount int) error {
	if len(newMapping) == 0 && existingCount > 0 {
		return fmt.Errorf("refusing to replace %d XEPG channel mappings with an empty mapping", existingCount)
	}
	for key, value := range newMapping {
		if len(key) == 0 {
			return fmt.Errorf("XEPG mapping contains an empty channel key")
		}
		if _, ok := value.(map[string]interface{}); !ok {
			return fmt.Errorf("XEPG mapping entry %s is not a channel object", key)
		}
	}
	return nil
}

// Published-Data snapshot helpers (C6). Writers build replacement
// values locally and publish them with one short swap; readers copy
// the map/slice header under the read lock and then work lock-free.
// Channel entries are always replaced wholesale, never mutated in
// place, so a shallow map copy is a stable snapshot.

func snapshotXEPGChannels() map[string]interface{} {
	dataMutex.RLock()
	defer dataMutex.RUnlock()
	snapshot := make(map[string]interface{}, len(Data.XEPG.Channels))
	for id, channel := range Data.XEPG.Channels {
		snapshot[id] = channel
	}
	return snapshot
}

func publishXEPGChannels(channels map[string]interface{}) {
	dataMutex.Lock()
	defer dataMutex.Unlock()
	Data.XEPG.Channels = channels
}

func snapshotXMLTVMapping() map[string]interface{} {
	dataMutex.RLock()
	defer dataMutex.RUnlock()
	snapshot := make(map[string]interface{}, len(Data.XMLTV.Mapping))
	for file, mapping := range Data.XMLTV.Mapping {
		snapshot[file] = mapping
	}
	return snapshot
}

func publishXMLTVMapping(mapping map[string]interface{}) {
	dataMutex.Lock()
	defer dataMutex.Unlock()
	Data.XMLTV.Mapping = mapping
}

func snapshotStreamsActive() []interface{} {
	dataMutex.RLock()
	defer dataMutex.RUnlock()
	return Data.Streams.Active
}

func snapshotStreamsInactive() []interface{} {
	dataMutex.RLock()
	defer dataMutex.RUnlock()
	return Data.Streams.Inactive
}

func streamCounts() (active, all int) {
	dataMutex.RLock()
	defer dataMutex.RUnlock()
	return len(Data.Streams.Active), len(Data.Streams.All)
}

func xepgCount() int64 {
	dataMutex.RLock()
	defer dataMutex.RUnlock()
	return int64(Data.XEPG.XEPGCount)
}

// imagesCache/setImagesCache guard the cache pointer swap (C6):
// builders replace it while guide/M3U generation reads it.
func imagesCache() *imgcache.Cache {
	dataMutex.RLock()
	defer dataMutex.RUnlock()
	return Data.Cache.Images
}

func setImagesCache(cache *imgcache.Cache) {
	dataMutex.Lock()
	defer dataMutex.Unlock()
	Data.Cache.Images = cache
}

func resetXMLTVCache() {
	xmltvCacheMutex.Lock()
	defer xmltvCacheMutex.Unlock()
	Data.Cache.XMLTV = make(map[string]XMLTV)
}

func snapshotFilter() []Filter {
	dataMutex.RLock()
	defer dataMutex.RUnlock()
	return Data.Filter
}

// xepgRegenPending coalesces mapping saves that arrive while a deferred
// regeneration is already running, so the last save is never lost (M38).
var xepgRegenPending bool

// XEPG Mapping speichern
func saveXEpgMapping(request RequestStruct) (err error) {

	// Validate before touching any state: the previous code unmarshalled
	// into a throwaway copy (validating nothing, the mapping keys match
	// no struct field) and wrote the raw request, so an absent/empty
	// epgMapping wiped xepg.json (M38).
	existingCount := len(snapshotXEPGChannels())
	if existingCount == 0 {
		if onDisk, err := loadJSONFileToMap(System.File.XEPG); err == nil {
			existingCount = len(onDisk)
		}
	}

	err = validateXEpgMapping(request.EpgMapping, existingCount)
	if err != nil {
		ShowError(err, 0)
		return err
	}

	if request.EpgMapping == nil {
		request.EpgMapping = make(map[string]interface{})
	}

	// Keep one backup generation before overwriting the mapping.
	if current, err := os.ReadFile(System.File.XEPG); err == nil && len(current) > 2 {
		if err := writeFileAtomic(System.File.XEPG+".bak", current, 0600); err != nil {
			return err
		}
	}

	resetStreamingURLS()

	var newImagesCache *imgcache.Cache
	newImagesCache, err = imgcache.New(System.Folder.ImagesCache, fmt.Sprintf("%s://%s/images/", System.ServerProtocol.WEB, System.Domain), Settings.CacheImages)
	setImagesCache(newImagesCache)
	if err != nil {
		ShowError(err, 0)
	}

	err = saveMapToJSONFile(System.File.XEPG, request.EpgMapping)
	if err != nil {
		return err
	}

	publishXEPGChannels(request.EpgMapping)

	var regenerate = func() {
		beginScan()
		defer endScan()
		createXMLTVFile()
		createM3UFile()
		showInfo("XEPG:" + fmt.Sprintf("Ready to use"))
	}

	if !scanInProgress() {

		regenerate()

	} else {

		// Wenn während des erstellen der Datanbank das Mapping erneut gespeichert wird, wird die Datenbank erst später erneut aktualisiert.
		regenMutex.Lock()
		xepgRegenPending = true

		if System.BackgroundProcess == true {
			regenMutex.Unlock()
			return
		}

		System.BackgroundProcess = true
		regenMutex.Unlock()

		go func() {

			defer func() {
				regenMutex.Lock()
				System.BackgroundProcess = false
				regenMutex.Unlock()
			}()

			for {
				regenMutex.Lock()
				pending := xepgRegenPending
				regenMutex.Unlock()
				if !pending {
					break
				}

				for scanInProgress() {
					time.Sleep(time.Duration(1) * time.Second)
				}

				regenMutex.Lock()
				xepgRegenPending = false
				regenMutex.Unlock()
				regenerate()

			}

		}()

	}

	return
}

// Benutzerdaten speichern (WebUI)
func saveUserData(request RequestStruct) (err error) {

	var userData = request.UserData

	var newCredentials = func(userID string, newUserData map[string]interface{}) (err error) {

		var newUsername, newPassword string
		if username, ok := newUserData["username"].(string); ok {
			newUsername = username
		}

		if password, ok := newUserData["password"].(string); ok {
			newPassword = password
		}

		if len(newUsername) > 0 {
			err = authentication.ChangeCredentials(userID, newUsername, newPassword)
		}

		return
	}

	for userID, newUserData := range userData {

		userDataMap, ok := newUserData.(map[string]interface{})
		if !ok {
			return fmt.Errorf("saveUserData: user entry %s is not an object", userID)
		}

		err = newCredentials(userID, userDataMap)
		if err != nil {
			return
		}

		if request.DeleteUser == true {
			err = authentication.RemoveUser(userID)
			return
		}

		delete(userDataMap, "password")
		delete(userDataMap, "confirm")

		if _, ok := userDataMap["delete"]; ok {

			authentication.RemoveUser(userID)

		} else {

			err = authentication.WriteUserData(userID, userDataMap)
			if err != nil {
				return
			}

		}

	}

	return
}

// Neuen Benutzer anlegen (WebUI)
func saveNewUser(request RequestStruct) (err error) {

	var data = request.UserData
	username, ok := data["username"].(string)
	if !ok {
		return fmt.Errorf("saveNewUser: username missing")
	}
	password, ok := data["password"].(string)
	if !ok {
		return fmt.Errorf("saveNewUser: password missing")
	}

	delete(data, "password")
	delete(data, "confirm")

	userID, err := authentication.CreateNewUser(username, password)
	if err != nil {
		return
	}

	err = authentication.WriteUserData(userID, data)
	return
}

// Wizard (WebUI)
func saveWizard(request RequestStruct) (nextStep int, err error) {

	var wizard = jsonToMap(mapToJSON(request.Wizard))

	// Rollback snapshot: a failed wizard step must not leave half-applied
	// settings in RAM to be persisted by the next unrelated save (M36).
	var snapshot SettingsStruct
	if err := json.Unmarshal([]byte(mapToJSON(Settings)), &snapshot); err != nil {
		return nextStep, err
	}
	var rollback = func() {
		settingsFilesMutex.Lock()
		Settings = snapshot
		settingsFilesMutex.Unlock()
	}

	for key, value := range wizard {

		switch key {

		case "tuner":
			tuner, ok := value.(float64)
			if !ok {
				rollback()
				return nextStep, fmt.Errorf("saveWizard: tuner is not a number")
			}
			Settings.Tuner = int(tuner)
			nextStep = 1

		case "epgSource":
			epgSource, ok := value.(string)
			if !ok {
				rollback()
				return nextStep, fmt.Errorf("saveWizard: epgSource is not a string")
			}
			Settings.EpgSource = epgSource
			nextStep = 2

		case "m3u", "xmltv":

			var filesMap = make(map[string]interface{})
			var data = make(map[string]interface{})
			var indicator, dataID string

			source, ok := value.(string)
			if !ok {
				rollback()
				return nextStep, fmt.Errorf("saveWizard: %s source is not a string", key)
			}

			data["type"] = key
			data["new"] = true

			switch key {

			case "m3u":
				filesMap = getSettingsFiles("m3u")
				data["name"] = "M3U"
				indicator = "M"

			case "xmltv":
				filesMap = getSettingsFiles("xmltv")
				data["name"] = "XMLTV"
				indicator = "X"

			}

			if filesMap == nil {
				filesMap = make(map[string]interface{})
			}

			dataID = indicator + randomString(19)
			data["file.source"] = source

			filesMap[dataID] = data

			switch key {
			case "m3u":
				setSettingsFiles("m3u", filesMap)
				nextStep = 3

				err = getProviderData(key, dataID)

				if err != nil {
					ShowError(err, 000)
					rollback()
					return nextStep, err
				}

				err = buildDatabaseDVR()
				if err != nil {
					ShowError(err, 000)
					rollback()
					return nextStep, err
				}

				if Settings.EpgSource == "PMS" {
					nextStep = 10
				}

			case "xmltv":
				setSettingsFiles("xmltv", filesMap)
				nextStep = 10

				err = getProviderData(key, dataID)

				if err != nil {

					ShowError(err, 000)
					rollback()
					return nextStep, err

				}

				// buildXEPG releases its own claim; the stray
				// ScanInProgress reset that used to follow here
				// could clear another scan's status.
				buildXEPG(false)

			}

		}

	}

	err = saveSettings(Settings)
	if err != nil {
		rollback()
		return nextStep, err
	}

	return
}

// Filterregeln erstellen
func createFilterRules() (filters []Filter, err error) {

	var dataFilter Filter

	settingsFilesMutex.RLock()
	filterSettings := Settings.Filter
	settingsFilesMutex.RUnlock()
	for _, f := range filterSettings {

		var filter FilterStruct

		var exclude, include string

		err = json.Unmarshal([]byte(mapToJSON(f)), &filter)
		if err != nil {
			ShowError(err, 0)
			err = nil
			continue
		}

		switch filter.Type {

		case "custom-filter":
			dataFilter.CaseSensitive = filter.CaseSensitive
			dataFilter.Rule = filter.Filter
			dataFilter.Type = filter.Type

			filters = append(filters, dataFilter)

		case "group-title":
			if len(filter.Include) > 0 {
				include = fmt.Sprintf(" {%s}", filter.Include)
			}

			if len(filter.Exclude) > 0 {
				exclude = fmt.Sprintf(" !{%s}", filter.Exclude)
			}

			dataFilter.CaseSensitive = filter.CaseSensitive
			dataFilter.LiveEvent = filter.LiveEvent
			dataFilter.Rule = fmt.Sprintf("%s%s%s", filter.Filter, include, exclude)
			dataFilter.Type = filter.Type

			filters = append(filters, dataFilter)
		}

	}

	return
}

// Datenbank für das DVR System erstellen
func buildDatabaseDVR() (err error) {

	beginScan()
	// Always release the flag, including on error paths: a stuck
	// ScanInProgress silently disabled every later refresh (M39).
	defer endScan()

	// Build into locals and publish once at the end (C6): readers
	// (lineup, M3U, UI) keep seeing the previous complete lists
	// during the rebuild instead of torn, half-appended slices,
	// and a failed rebuild no longer zeroes the published data.
	streamsAll := make([]interface{}, 0, System.UnfilteredChannelLimit)
	streamsActive := make([]interface{}, 0, System.UnfilteredChannelLimit)
	streamsInactive := make([]interface{}, 0, System.UnfilteredChannelLimit)
	groupsText := []string{}
	groupsValue := []string{}
	previewActive := []string{}
	previewInactive := []string{}

	var availableFileTypes = []string{"m3u", "hdhr"}

	var tmpGroupsM3U = make(map[string]int64)

	filters, err := createFilterRules()
	if err != nil {
		return
	}

	for _, fileType := range availableFileTypes {

		var playlistFile = getLocalProviderFiles(fileType)

		for _, i := range playlistFile {

			var channels []interface{}
			var groupTitle, tvgID, uuid int = 0, 0, 0
			var keys = []string{"group-title", "tvg-id", "uuid"}
			var compatibility = make(map[string]int)

			var id = strings.TrimSuffix(getFilenameFromPath(i), path.Ext(getFilenameFromPath(i)))
			var playlistName = getProviderParameter(id, fileType, "name")

			var parseErr error
			channels, parseErr = parsePlaylist(i, fileType)

			if parseErr != nil {
				// One missing/broken local copy must not block startup
				// or the other providers (M39).
				ShowError(parseErr, 1005)
				ShowError(errors.New(playlistName+": Local copy of the file no longer exists"), 0)
				continue
			}

			// Streams analysieren
			for _, stream := range channels {
				s, ok := stream.(map[string]string)
				if !ok {
					continue
				}
				s["_file.m3u.path"] = i
				s["_file.m3u.name"] = playlistName
				s["_file.m3u.id"] = id

				// Kompatibilität berechnen
				for _, key := range keys {

					switch key {
					case "uuid":
						if value, ok := s["_uuid.key"]; ok {
							if len(value) > 0 {
								uuid++
							}
						}

					case "group-title":
						if value, ok := s[key]; ok {
							if len(value) > 0 {

								if _, ok := tmpGroupsM3U[value]; ok {
									tmpGroupsM3U[value]++
								} else {
									tmpGroupsM3U[value] = 1
								}

								groupTitle++
							}
						}

					case "tvg-id":
						if value, ok := s[key]; ok {
							if len(value) > 0 {
								tvgID++
							}
						}

					}

				}

				streamsAll = append(streamsAll, stream)

				// Neuer Filter ab Version 1.3.0
				var preview string
				var status bool

				if Settings.IgnoreFilters {
					status = true
				} else {
					var liveEvent bool
					status, liveEvent = filterThisStream(stream, filters)
					s["liveEvent"] = strconv.FormatBool(liveEvent)
				}

				if name, ok := s["name"]; ok {
					var group string

					if v, ok := s["group-title"]; ok {
						group = v
					}

					preview = fmt.Sprintf("%s [%s]", name, group)

				}

				switch status {

				case true:
					previewActive = append(previewActive, preview)
					streamsActive = append(streamsActive, stream)

				case false:
					previewInactive = append(previewInactive, preview)
					streamsInactive = append(streamsInactive, stream)

				}

			}

			if tvgID == 0 {
				compatibility["tvg.id"] = 0
			} else {
				compatibility["tvg.id"] = int(tvgID * 100 / len(channels))
			}

			if groupTitle == 0 {
				compatibility["group.title"] = 0
			} else {
				compatibility["group.title"] = int(groupTitle * 100 / len(channels))
			}

			if uuid == 0 {
				compatibility["stream.id"] = 0
			} else {
				compatibility["stream.id"] = int(uuid * 100 / len(channels))
			}

			compatibility["streams"] = len(channels)

			setProviderCompatibility(id, fileType, compatibility)

		}

	}

	for group, count := range tmpGroupsM3U {
		var text = fmt.Sprintf("%s (%d)", group, count)
		var value = fmt.Sprintf("%s", group)
		groupsText = append(groupsText, text)
		groupsValue = append(groupsValue, value)
	}

	sort.Strings(groupsText)
	sort.Strings(groupsValue)

	if len(streamsActive) == 0 && len(streamsAll) <= System.UnfilteredChannelLimit && len(Settings.Filter) == 0 {
		streamsActive = streamsAll
		streamsInactive = make([]interface{}, 0)

		previewActive = previewInactive
		previewInactive = []string{}

	}

	if len(streamsActive) > System.PlexChannelLimit {
		showWarning(2000)
	}

	if len(Settings.Filter) == 0 && len(streamsAll) > System.UnfilteredChannelLimit {
		showWarning(2001)
	}

	showInfo(fmt.Sprintf("All streams:%d", len(streamsAll)))
	showInfo(fmt.Sprintf("Active streams:%d", len(streamsActive)))
	showInfo(fmt.Sprintf("Filter:%d", len(filters)))

	sort.Strings(previewActive)
	sort.Strings(previewInactive)

	dataMutex.Lock()
	Data.Streams.All = streamsAll
	Data.Streams.Active = streamsActive
	Data.Streams.Inactive = streamsInactive
	Data.Playlist.M3U.Groups.Text = groupsText
	Data.Playlist.M3U.Groups.Value = groupsValue
	Data.StreamPreviewUI.Active = previewActive
	Data.StreamPreviewUI.Inactive = previewInactive
	Data.Filter = filters
	dataMutex.Unlock()

	return
}

// Speicherort aller lokalen Providerdateien laden, immer für eine Dateityp (M3U, XMLTV usw.)
func getLocalProviderFiles(fileType string) (localFiles []string) {

	var fileExtension string

	switch fileType {
	case "m3u":
		fileExtension = ".m3u"
	case "hdhr":
		fileExtension = ".json"
	case "xmltv":
		fileExtension = ".xml"
	}

	settingsFilesMutex.RLock()
	defer settingsFilesMutex.RUnlock()
	for dataID := range getSettingsFilesLocked(fileType) {
		localFiles = append(localFiles, System.Folder.Data+dataID+fileExtension)
	}

	return
}

// getSettingsFilesLocked returns the provider map; caller holds
// settingsFilesMutex (read or write).
func getSettingsFilesLocked(fileType string) map[string]interface{} {
	switch fileType {
	case "m3u":
		return Settings.Files.M3U
	case "hdhr":
		return Settings.Files.HDHR
	case "xmltv":
		return Settings.Files.XMLTV
	}
	return nil
}

// cloneProviderMap deep-copies the two map levels writers mutate,
// so a refresh can update counters on its clone and publish with
// one swap instead of mutating entries stream admission reads.
func cloneProviderMap(in map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(in))
	for id, entry := range in {
		if inner, ok := entry.(map[string]interface{}); ok {
			copied := make(map[string]interface{}, len(inner))
			for key, value := range inner {
				copied[key] = value
			}
			out[id] = copied
		} else {
			out[id] = entry
		}
	}
	return out
}

// Providerparameter anhand von dem Key ausgeben
func getProviderParameter(id, fileType, key string) (s string) {

	settingsFilesMutex.RLock()
	defer settingsFilesMutex.RUnlock()

	if data, ok := getSettingsFilesLocked(fileType)[id].(map[string]interface{}); ok {

		if v, ok := data[key].(string); ok {
			s = v
		}

		if v, ok := data[key].(float64); ok {
			s = strconv.Itoa(int(v))
		}

	}

	return
}

// Provider Statistiken Kompatibilität aktualisieren
func setProviderCompatibility(id, fileType string, compatibility map[string]int) {

	settingsFilesMutex.Lock()
	dataMap := cloneProviderMap(getSettingsFilesLocked(fileType))
	if data, ok := dataMap[id].(map[string]interface{}); ok {
		data["compatibility"] = compatibility
		switch fileType {
		case "m3u":
			Settings.Files.M3U = dataMap
		case "hdhr":
			Settings.Files.HDHR = dataMap
		case "xmltv":
			Settings.Files.XMLTV = dataMap
		}
		settingsFilesMutex.Unlock()

		if err := saveSettings(Settings); err != nil {
			ShowError(err, 0)
		}
		return
	}
	settingsFilesMutex.Unlock()

}
