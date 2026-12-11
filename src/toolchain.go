package src

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"

	"github.com/avfs/avfs"
)

// --- System Tools ---

// Checks if the folder exists, if not, the folder is created
func checkFolder(path string) (err error) {

	var debug string
	info, err := os.Stat(getPlatformPath(path))

	if err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s: %s", path, getErrMsg(1072))
		}
		return nil
	}

	if !os.IsNotExist(err) {
		return err
	}

	// Ordner existiert nicht, wird jetzt erstellt
	err = os.MkdirAll(getPlatformPath(path), 0700)
	if err != nil {
		return err
	}

	debug = fmt.Sprintf("Create Folder:%s", path)
	showDebug(debug, 1)

	return nil
}

// pathsOverlap reports whether a and b are the same directory or one
// contains the other. Paths are compared cleaned and absolute.
func pathsOverlap(a, b string) bool {
	absA, errA := filepath.Abs(filepath.Clean(a))
	absB, errB := filepath.Abs(filepath.Clean(b))
	if errA != nil || errB != nil {
		return true
	}
	if absA == absB {
		return true
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(absA, absB+sep) || strings.HasPrefix(absB, absA+sep)
}

// validateTempPath rejects a temp.path that would put the recursively
// wiped instance folder inside (or around) the config/data/backup tree
// or on a system root (M34).
func validateTempPath(tempPath string) error {
	if len(strings.TrimSpace(tempPath)) == 0 {
		return fmt.Errorf("temp.path is empty")
	}
	abs, err := filepath.Abs(filepath.Clean(tempPath))
	if err != nil {
		return err
	}
	if abs == filepath.Dir(abs) {
		return fmt.Errorf("temp.path %s is a filesystem root", abs)
	}
	for _, root := range []string{"/etc", "/usr", "/bin", "/sbin", "/boot", "/proc", "/sys", "/dev"} {
		if pathsOverlap(abs, root) {
			return fmt.Errorf("temp.path %s overlaps system directory %s", abs, root)
		}
	}
	if home := GetUserHomeDirectory(); len(home) > 0 && abs == filepath.Clean(home) {
		return fmt.Errorf("temp.path %s is the home directory", abs)
	}
	for _, protected := range []string{System.Folder.Config, System.Folder.Data, System.Folder.Backup} {
		if len(protected) > 0 && pathsOverlap(abs, protected) {
			return fmt.Errorf("temp.path %s overlaps %s", abs, protected)
		}
	}
	if len(Settings.BackupPath) > 0 && pathsOverlap(abs, Settings.BackupPath) {
		return fmt.Errorf("temp.path %s overlaps backup.path %s", abs, Settings.BackupPath)
	}
	return nil
}

// wipeTempFolder empties the per-instance temp folder at startup, but
// only if it carries our sentinel file (or is empty): a folder without
// the sentinel was never created by Threadfin and is left untouched (M34).
func wipeTempFolder(dir string) error {
	const sentinel = ".threadfin-temp"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	hasSentinel := false
	for _, e := range entries {
		if e.Name() == sentinel {
			hasSentinel = true
		}
	}
	if len(entries) > 0 && !hasSentinel {
		showInfo("Temp Folder:not wiped, sentinel file missing in " + dir)
	} else if err := removeChildItems(dir); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, sentinel), []byte(""), 0600)
}

// checkVFSFolder : Checks whether the Folder exists in provided virtual filesystem, if not, the Folder is created
func checkVFSFolder(path string, vfs avfs.VFS) (err error) {

	var debug string
	_, err = vfs.Stat(filepath.Dir(path))

	if fsIsNotExistErr(err) {
		// Folder does not exist, will now be created

		// If we are on Windows and the cache location path is NOT on C:\ we need to create the volume it is located on
		// Failure to do so here will result in a panic error and the stream not playing
		vm := vfs.(avfs.VolumeManager)
		if vfs.OSType() == avfs.OsWindows && avfs.VolumeName(vfs, path) != "C:" {
			vm.VolumeAdd(path)
		}

		err = vfs.MkdirAll(getPlatformPath(path), 0755)
		if err == nil {

			debug = fmt.Sprintf("Create virtual filesystem Folder:%s", path)
			showDebug(debug, 1)

		} else {
			return err
		}

		return nil
	}

	return nil
}

// fsIsNotExistErr : Returns true whether the <err> is known to report that a file or directory does not exist,
// including virtual file system errors
func fsIsNotExistErr(err error) bool {
	if errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, avfs.ErrWinPathNotFound) ||
		errors.Is(err, avfs.ErrNoSuchFileOrDir) ||
		errors.Is(err, avfs.ErrWinFileNotFound) {
		return true
	}

	return false
}

// Prüft ob die Datei im Dateisystem existiert
func checkFile(filename string) (err error) {

	var file = getPlatformFile(filename)

	if _, err = os.Stat(file); os.IsNotExist(err) {
		return err
	}

	fi, err := os.Stat(file)
	if err != nil {
		return err
	}

	switch mode := fi.Mode(); {
	case mode.IsDir():
		err = fmt.Errorf("%s: %s", file, getErrMsg(1072))
	case mode.IsRegular():
		break
	}

	return
}

// GetUserHomeDirectory : Benutzer Homer Verzeichnis
func GetUserHomeDirectory() (userHomeDirectory string) {

	usr, err := user.Current()

	if err != nil {

		for _, name := range []string{"HOME", "USERPROFILE"} {

			if dir := os.Getenv(name); dir != "" {
				userHomeDirectory = dir
				break
			}

		}

	} else {
		userHomeDirectory = usr.HomeDir
	}

	return
}

// Prüft Dateiberechtigung
func checkFilePermission(dir string) (err error) {

	var filename = dir + "permission.test"

	err = os.WriteFile(filename, []byte(""), 0600)
	if err == nil {
		err = os.RemoveAll(filename)
	}

	return
}

// Ordnerpfad für das laufende OS generieren
func getPlatformPath(path string) string {
	return filepath.Dir(path) + string(os.PathSeparator)
}

// Dateipfad für das laufende OS generieren
func getPlatformFile(filename string) (osFilePath string) {

	path, file := filepath.Split(filename)
	var newPath = filepath.Dir(path)
	osFilePath = newPath + string(os.PathSeparator) + file

	return
}

// Dateinamen aus dem Dateipfad ausgeben
func getFilenameFromPath(path string) (file string) {
	return filepath.Base(path)
}

// Nicht mehr verwendete Systemdaten löschen
func removeOldSystemData() {
	// Temporären Ordner löschen
	os.RemoveAll(System.Folder.Temp)
}

// Sucht eine Datei im OS
func searchFileInOS(file string) (path string) {

	switch runtime.GOOS {

	case "linux", "darwin", "freebsd":
		var args = file
		var cmd = exec.Command("which", strings.Split(args, " ")...)

		out, err := cmd.CombinedOutput()
		if err == nil {

			var slice = strings.Split(strings.Replace(string(out), "\r\n", "\n", -1), "\n")

			if len(slice) > 0 {
				path = strings.Trim(slice[0], "\r\n")
			}

		}

	default:
		return

	}

	return
}

func removeChildItems(dir string) error {

	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil {
		return err
	}

	for _, file := range files {

		err = os.RemoveAll(file)
		if err != nil {
			return err
		}

	}

	return nil
}

// JSON
func mapToJSON(tmpMap interface{}) string {

	jsonString, err := json.MarshalIndent(tmpMap, "", "  ")
	if err != nil {
		return "{}"
	}

	return string(jsonString)
}

func jsonToMap(content string) map[string]interface{} {

	var tmpMap = make(map[string]interface{})
	json.Unmarshal([]byte(content), &tmpMap)

	return (tmpMap)
}

func jsonToMapInt64(content string) map[int64]interface{} {

	var tmpMap = make(map[int64]interface{})
	json.Unmarshal([]byte(content), &tmpMap)

	return (tmpMap)
}

func jsonToInterface(content string) (tmpMap interface{}, err error) {

	err = json.Unmarshal([]byte(content), &tmpMap)
	return

}

// writeFileAtomic replaces filename with data atomically: the content is
// written to a temporary file in the same directory, flushed to disk, then
// renamed over the target. A crash, kill or redeploy at any point leaves
// either the old file or the new file in place, never a truncated one.
// An existing target keeps its mode unless perm is stricter; a new file gets perm.
func writeFileAtomic(filename string, data []byte, perm os.FileMode) error {

	if info, err := os.Stat(filename); err == nil {
		// Never widen an existing file, but tighten it to the requested
		// mode so a pre-created 0644 credentials file becomes 0600 (M41).
		perm = perm & info.Mode().Perm()
	}

	dir := filepath.Dir(filename)

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(filename)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()

	// Best-effort cleanup; after a successful rename tmpName no longer exists.
	defer os.Remove(tmpName)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}

	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}

	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	if err := os.Rename(tmpName, filename); err != nil {
		return err
	}

	// Flush the directory entry so the rename itself survives a crash.
	// Best effort: not supported on every platform.
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}

	return nil
}

func saveMapToJSONFile(file string, tmpMap interface{}) error {

	var filename = getPlatformFile(file)
	jsonString, err := json.MarshalIndent(tmpMap, "", "  ")

	if err != nil {
		return err
	}

	return writeFileAtomic(filename, jsonString, 0600)
}

func loadJSONFileToMap(file string) (tmpMap map[string]interface{}, err error) {
	content, err := os.ReadFile(getPlatformFile(file))
	if err != nil {
		return nil, err
	}

	err = json.Unmarshal(content, &tmpMap)
	if err != nil {
		return nil, err
	}

	// A file containing "null" must not hand callers a nil map (M37).
	if tmpMap == nil {
		tmpMap = make(map[string]interface{})
	}

	return
}

// Binary
func readByteFromFile(file string) (content []byte, err error) {

	content, err = os.ReadFile(getPlatformFile(file))

	return
}

func writeByteToFile(file string, data []byte) (err error) {

	var filename = getPlatformFile(file)
	err = writeFileAtomic(filename, data, 0600)

	return
}

func readStringFromFile(file string) (str string, err error) {

	var content []byte
	var filename = getPlatformFile(file)

	err = checkFile(filename)
	if err != nil {
		return
	}

	content, err = os.ReadFile(filename)
	if err != nil {
		ShowError(err, 0)
		return
	}

	str = string(content)

	return
}

// Netzwerk
func resolveHostIP() error {
	// An IP given via -bind must survive enumeration: it is the address
	// the webserver binds and SSDP announces. The wildcard addresses
	// are not an explicit bind though: the Docker image passes
	// -bind=0.0.0.0 by default, and keeping it as System.IPAddress
	// poisoned the global domain, so every stream URL in the served
	// M3U pointed at http://0.0.0.0:34400 and no client could play.
	// Treat wildcards like no bind and let enumeration pick the real
	// interface address, as upstream did.
	boundIP := System.IPAddress
	if boundIP == "0.0.0.0" || boundIP == "::" {
		boundIP = ""
		System.IPAddress = ""
	}

	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}

	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return err
		}

		for _, addr := range addrs {
			networkIP, ok := addr.(*net.IPNet)
			if !ok || networkIP.IP == nil {
				continue
			}
			System.IPAddressesList = append(System.IPAddressesList, networkIP.IP.String())

			ip := networkIP.IP.String()

			if networkIP.IP.To4() != nil {
				// Skip unwanted IPs
				if !strings.HasPrefix(ip, "169.254") {
					System.IPAddressesV4 = append(System.IPAddressesV4, ip)
					// Keep an explicitly bound IP (-bind); only
					// fall back to enumeration when none was given.
					if len(boundIP) == 0 {
						System.IPAddress = ip
					}
				}
			} else {
				System.IPAddressesV6 = append(System.IPAddressesV6, ip)
			}
		}
	}

	if len(System.IPAddress) == 0 {
		if len(System.IPAddressesV4) > 0 {
			System.IPAddress = System.IPAddressesV4[0]
		} else if len(System.IPAddressesV6) > 0 {
			System.IPAddress = System.IPAddressesV6[0]
		}
	}

	System.Hostname, err = os.Hostname()
	if err != nil {
		return err
	}

	return nil
}

// Sonstiges
func randomString(n int) string {

	const alphanum = "AB1CD2EF3GH4IJ5KL6MN7OP8QR9ST0UVWXYZ"

	var bytes = make([]byte, n)

	rand.Read(bytes)

	for i, b := range bytes {
		bytes[i] = alphanum[b%byte(len(alphanum))]
	}

	return string(bytes)
}

func parseTemplate(content string, tmpMap map[string]interface{}) (result string) {

	t := template.Must(template.New("template").Parse(content))

	var tpl bytes.Buffer

	if err := t.Execute(&tpl, tmpMap); err != nil {
		ShowError(err, 0)
	}
	result = tpl.String()

	return
}

func indexOfString(element string, data []string) int {

	for k, v := range data {
		if element == v {
			return k
		}
	}

	return -1
}

func indexOfFloat64(element float64, data []float64) int {

	for k, v := range data {
		if element == v {
			return (k)
		}
	}

	return -1
}

func indexOfInt(element int, data []int) int {

	for k, v := range data {
		if element == v {
			return (k)
		}
	}

	return -1
}

func getMD5(str string) string {

	md5Hasher := md5.New()
	md5Hasher.Write([]byte(str))

	return hex.EncodeToString(md5Hasher.Sum(nil))
}

func getBaseUrl(host string, port string) string {
	if strings.Contains(host, ":") {
		return host
	} else {
		return fmt.Sprintf("%s:%s", host, port)
	}
}

// readAllLimited reads at most limit bytes and errors beyond that, so a
// hostile or corrupt archive entry cannot exhaust memory.
func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	content, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > limit {
		return nil, fmt.Errorf("content exceeds %d bytes", limit)
	}
	return content, nil
}
