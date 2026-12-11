package src

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/avfs/avfs"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// System : Beinhaltet alle Systeminformationen
var System SystemStruct

// WebScreenLog : Logs werden im RAM gespeichert und für das Webinterface bereitgestellt
var WebScreenLog WebScreenLogStruct

// Settings : Inhalt der settings.json
var Settings SettingsStruct

// Data : Alle Daten werden hier abgelegt. (Lineup, XMLTV)
var Data DataStruct

// SystemFiles : Alle Systemdateien
var SystemFiles = []string{"authentication.json", "pms.json", "settings.json", "xepg.json", "urls.json"}

// BufferInformation : Informationen über den Buffer (aktive Streams, maximale Streams)
var BufferInformation sync.Map

// bufferVFS : Filesystem to use for the Buffer
var bufferVFS avfs.VFS

// BufferClients : Anzahl der Clients die einen Stream über den Buffer abspielen
var BufferClients sync.Map

// Lock : Lock Map
var Lock = sync.RWMutex{}

var (
	xepgMutex   sync.Mutex
	infoMutex   sync.Mutex
	logMutex    sync.Mutex
	systemMutex sync.Mutex
	// streamingURLsMutex guards Data.Cache.StreamingURLS (C6):
	// lineup/M3U generation inserts while stream requests look up
	// and refresh paths reset the map. Leaf lock, held only for
	// map access and snapshot copies, never during I/O.
	streamingURLsMutex sync.RWMutex
	// dataMutex guards the published Data snapshots (C6):
	// XEPG.Channels, XMLTV.Mapping, Streams, Playlist groups,
	// StreamPreviewUI and Filter. Builders work on local
	// copy-on-write values and publish with a short swap; readers
	// take snapshots. It is never held during downloads, parsing
	// or file writes, so streaming and UI stay responsive during
	// a refresh. Leaf lock: no other lock is taken while holding
	// it.
	dataMutex sync.RWMutex
	// xepgBuildClaim serializes XEPG database builds (buildXEPG /
	// updateXEPG): the loser skips, exactly like the old
	// ScanInProgress check, but the claim is atomic instead of
	// check-then-set on a plain int. Streams never take it.
	xepgBuildClaim atomic.Bool
	// regenMutex guards xepgRegenPending and
	// System.BackgroundProcess in saveXEpgMapping.
	regenMutex sync.Mutex
	// pmsCacheMutex guards Data.Cache.PMS (guide-number cache,
	// PMS lineup path); xmltvCacheMutex guards Data.Cache.XMLTV
	// (parsed-guide cache). Both leaf locks, map access only;
	// parsing and file writes happen outside.
	pmsCacheMutex   sync.Mutex
	xmltvCacheMutex sync.RWMutex
	// settingsFilesMutex guards Settings.Files.* maps and their
	// inner provider entries (C6): stream admission reads them
	// while refresh/DVR builds mutate counters and compatibility.
	// Leaf lock, short sections only.
	settingsFilesMutex sync.RWMutex
	// settingsSaveMutex serializes saveSettings so concurrent
	// saves cannot interleave marshal/write/assign.
	settingsSaveMutex sync.Mutex
	// providerClaimMutex + providerClaims: one download run per
	// provider file type at a time (maintenance vs UI update).
	providerClaimMutex sync.Mutex
	providerClaims     = make(map[string]bool)
	// scanCounter counts running scans/builds (C6). It lives
	// outside SystemStruct so copying System stays lock-free.
	scanCounter atomic.Int32
)

// getSettingsFiles returns the provider map for a file type.
// Callers must not mutate it; writers clone and publish through
// setSettingsFiles.
func getSettingsFiles(fileType string) map[string]interface{} {
	settingsFilesMutex.RLock()
	defer settingsFilesMutex.RUnlock()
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

func setSettingsFiles(fileType string, files map[string]interface{}) {
	settingsFilesMutex.Lock()
	defer settingsFilesMutex.Unlock()
	switch fileType {
	case "m3u":
		Settings.Files.M3U = files
	case "hdhr":
		Settings.Files.HDHR = files
	case "xmltv":
		Settings.Files.XMLTV = files
	}
}

func setSettingsFilter(filter map[int64]interface{}) {
	settingsFilesMutex.Lock()
	defer settingsFilesMutex.Unlock()
	Settings.Filter = filter
}

// claimProviderDownload claims the download slot for a file type;
// the loser skips instead of downloading the same provider files
// concurrently (double provider connections, torn counters).
func claimProviderDownload(fileType string) (release func(), ok bool) {
	providerClaimMutex.Lock()
	defer providerClaimMutex.Unlock()
	if providerClaims[fileType] {
		return nil, false
	}
	providerClaims[fileType] = true
	return func() {
		providerClaimMutex.Lock()
		delete(providerClaims, fileType)
		providerClaimMutex.Unlock()
	}, true
}

// Scan status helpers (C6). The scan counter is not a
// flag: overlapping scans (DVR build + XEPG build + mapping regen)
// each begin/end once, so one finishing no longer clears the
// status of another still running.
func scanInProgress() bool { return scanCounter.Load() != 0 }

func scanInProgressInt() int {
	if scanInProgress() {
		return 1
	}
	return 0
}

func beginScan() { scanCounter.Add(1) }
func endScan()   { scanCounter.Add(-1) }

// claimXEPGBuild atomically claims the XEPG build slot.
func claimXEPGBuild() bool {
	if !xepgBuildClaim.CompareAndSwap(false, true) {
		return false
	}
	beginScan()
	return true
}

func releaseXEPGBuild() {
	endScan()
	xepgBuildClaim.Store(false)
}

// Init : Systeminitialisierung
func Init() (err error) {

	var debug string

	// System Einstellungen
	System.AppName = strings.ToLower(System.Name)
	System.ARCH = runtime.GOARCH
	System.OS = runtime.GOOS
	System.ServerProtocol.API = "http"
	System.ServerProtocol.DVR = "http"
	System.ServerProtocol.M3U = "http"
	System.ServerProtocol.WEB = "http"
	System.ServerProtocol.XML = "http"
	System.PlexChannelLimit = 480
	System.UnfilteredChannelLimit = 480
	System.Compatibility = "0.1.0"

	// FFmpeg Default Einstellungen
	System.FFmpeg.DefaultOptions = "-hide_banner -loglevel error -analyzeduration 1000000 -probesize 1000000 -i [URL] -map 0:v -map 0:a:0 -c:v copy -c:a aac -b:a 192k -ac 2 -c:s copy -f mpegts -fflags +genpts -movflags +faststart -copyts pipe:1"
	System.VLC.DefaultOptions = "-I dummy [URL] --sout #std{mux=ts,access=file,dst=-}"

	// Default Logeinträge, wird später von denen aus der settings.json überschrieben. Muss gemacht werden, damit die ersten Einträge auch im Log (webUI aangezeigt werden)
	Settings.LogEntriesRAM = 500

	// Ordnerpfade festlegen
	var tempFolder = os.TempDir() + string(os.PathSeparator) + System.AppName + string(os.PathSeparator)
	tempFolder = getPlatformPath(strings.Replace(tempFolder, "//", "/", -1))

	if len(System.Folder.Config) == 0 {
		System.Folder.Config = GetUserHomeDirectory() + string(os.PathSeparator) + "." + System.AppName + string(os.PathSeparator)
	} else {
		System.Folder.Config = strings.TrimRight(System.Folder.Config, string(os.PathSeparator)) + string(os.PathSeparator)
	}

	System.Folder.Config = getPlatformPath(System.Folder.Config)

	System.Folder.Backup = System.Folder.Config + "backup" + string(os.PathSeparator)
	System.Folder.Data = System.Folder.Config + "data" + string(os.PathSeparator)
	System.Folder.Cache = System.Folder.Config + "cache" + string(os.PathSeparator)
	System.Folder.ImagesCache = System.Folder.Cache + "images" + string(os.PathSeparator)
	System.Folder.ImagesUpload = System.Folder.Data + "images" + string(os.PathSeparator)
	System.Folder.Temp = tempFolder

	// Dev Info
	showDevInfo()

	// System Ordner erstellen
	err = createSystemFolders()
	if err != nil {
		ShowError(err, 1070)
		return
	}

	if len(System.Flag.Restore) > 0 {
		// Einstellungen werden über CLI wiederhergestellt. Weitere Initialisierung ist nicht notwendig.
		return
	}

	System.File.XML = getPlatformFile(fmt.Sprintf("%s%s.xml", System.Folder.Data, System.AppName))
	System.File.M3U = getPlatformFile(fmt.Sprintf("%s%s.m3u", System.Folder.Data, System.AppName))

	System.Compressed.GZxml = getPlatformFile(fmt.Sprintf("%s%s.xml.gz", System.Folder.Data, System.AppName))

	err = activatedSystemAuthentication()
	if err != nil {
		return
	}

	err = resolveHostIP()
	if err != nil {
		ShowError(err, 1002)
	}

	// Menü für das Webinterface
	System.WEB.Menu = []string{"playlist", "xmltv", "filter", "mapping", "users", "settings", "log", "logout"}

	fmt.Println("For help run: " + getPlatformFile(os.Args[0]) + " -h")
	fmt.Println()

	// Überprüfen ob Threadfin als root läuft
	if os.Geteuid() == 0 {
		showWarning(2110)
	}

	if System.Flag.Debug > 0 {
		debug = fmt.Sprintf("Debug Level:%d", System.Flag.Debug)
		showDebug(debug, 1)
	}

	showInfo(fmt.Sprintf("Version:%s Build: %s", System.Version, System.Build))
	showInfo(fmt.Sprintf("Database Version:%s", System.DBVersion))
	showInfo(fmt.Sprintf("System IP Addresses:IPv4: %d | IPv6: %d", len(System.IPAddressesV4), len(System.IPAddressesV6)))
	showInfo("Hostname:" + System.Hostname)
	showInfo(fmt.Sprintf("System Folder:%s", getPlatformPath(System.Folder.Config)))

	// Systemdateien erstellen (Falls nicht vorhanden)
	err = createSystemFiles()
	if err != nil {
		ShowError(err, 1071)
		return
	}

	err = conditionalUpdateChanges()
	if err != nil {
		return
	}

	// Einstellungen laden (settings.json)
	showInfo(fmt.Sprintf("Load Settings:%s", System.File.Settings))

	_, err = loadSettings()
	if err != nil {
		// Corrupt or unreadable settings.json: quarantine it and restore
		// the newest auto-backup instead of refusing to start (M33). If
		// no usable backup exists, fail with the original error and
		// leave the file in place for manual repair.
		ShowError(err, 0)
		if recoverErr := recoverSettingsFromBackup(); recoverErr != nil {
			ShowError(recoverErr, 0)
			return
		}
		_, err = loadSettings()
		if err != nil {
			ShowError(err, 0)
			return
		}
	}

	// Separaten tmp Ordner für jede Instanz
	showInfo(fmt.Sprintf("Temporary Folder:%s", getPlatformPath(System.Folder.Temp)))

	err = checkFolder(System.Folder.Temp)
	if err != nil {
		return
	}

	// Only wipe a temp folder that is ours (sentinel), never a folder a
	// mistyped temp.path happens to point at (M34).
	err = wipeTempFolder(getPlatformPath(System.Folder.Temp))
	if err != nil {
		return
	}

	// Berechtigung aller Ordner überprüfen: a read-only config volume
	// must be reported here, not masked by the next check.
	err = checkFilePermission(System.Folder.Config)
	if err != nil {
		ShowError(err, 0)
		return
	}
	err = checkFilePermission(System.Folder.Temp)
	if err != nil {
		ShowError(err, 0)
		return
	}

	// Branch festlegen
	System.Branch = cases.Title(language.English).String(Settings.Branch)

	if System.Dev {
		System.Branch = cases.Title(language.English).String("development")
	}

	if len(System.Branch) == 0 {
		System.Branch = cases.Title(language.English).String("main")
	}

	showInfo(fmt.Sprintf("GitHub:https://github.com/%s", System.GitHub.User))
	showInfo(fmt.Sprintf("Git Branch:%s [%s]", System.Branch, System.GitHub.User))

	// Set base URI
	if Settings.HttpThreadfinDomain != "" {
		setGlobalDomain(getBaseUrl(Settings.HttpThreadfinDomain, Settings.Port))
	} else {
		setGlobalDomain(fmt.Sprintf("%s:%s", System.IPAddress, Settings.Port))
	}

	System.URLBase = fmt.Sprintf("%s://%s:%s", System.ServerProtocol.WEB, System.IPAddress, Settings.Port)

	// HTML Dateien erstellen, mit dev == true werden die lokalen HTML Dateien verwendet
	if System.Dev == true {

		HTMLInit("webUI", "src", "html"+string(os.PathSeparator), "src"+string(os.PathSeparator)+"webUI.go")
		err = BuildGoFile()
		if err != nil {
			return
		}

	}

	// DLNA Server starten
	if Settings.SSDP {
		err = SSDP()
		if err != nil {
			return
		}
	}

	// HTML Datein laden
	loadHTMLMap()

	return
}

// StartSystem : System wird gestartet
func StartSystem(updateProviderFiles bool) (err error) {

	setDeviceID()

	if scanInProgress() {
		showInfo("StartSystem:scan already in progress, skipping")
		return
	}

	// Systeminformationen in der Konsole ausgeben
	showInfo(fmt.Sprintf("UUID:%s", Settings.UUID))
	showInfo(fmt.Sprintf("Tuner (Plex / Emby):%d", Settings.Tuner))
	showInfo(fmt.Sprintf("EPG Source:%s", Settings.EpgSource))
	showInfo(fmt.Sprintf("Plex Channel Limit:%d", System.PlexChannelLimit))
	showInfo(fmt.Sprintf("Unfiltered Chan. Limit:%d", System.UnfilteredChannelLimit))

	// Providerdaten aktualisieren
	if len(Settings.Files.M3U) > 0 && Settings.FilesUpdate == true || updateProviderFiles == true {

		err = ThreadfinAutoBackup()
		if err != nil {
			ShowError(err, 1090)
		}

		getProviderData("m3u", "")
		getProviderData("hdhr", "")

		if Settings.EpgSource == "XEPG" {
			getProviderData("xmltv", "")
		}

	}

	err = buildDatabaseDVR()
	if err != nil {
		ShowError(err, 0)
		return
	}

	buildXEPG(true)

	return
}
