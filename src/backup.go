package src

import (
	"archive/zip"
	b64 "encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// backupsToDelete returns the oldest auto-backup names beyond the keep
// count. Names are timestamp-prefixed, so lexical order is chronological.
// A keep below 1 is treated as the default of 10, never as delete-all (M35).
func backupsToDelete(sortedNames []string, keep int) []string {
	if keep < 1 {
		keep = 10
	}
	if len(sortedNames) <= keep {
		return nil
	}
	return sortedNames[:len(sortedNames)-keep]
}

// verifyBackupArchive checks the archive opens and contains settings.json,
// so a truncated or incomplete zip is never rotated in as a good backup (M35).
func verifyBackupArchive(path string) error {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer reader.Close()

	for _, file := range reader.File {
		if file.Name == "settings.json" && file.UncompressedSize64 > 2 {
			return nil
		}
	}
	return fmt.Errorf("backup archive %s has no usable settings.json", path)
}

func ThreadfinAutoBackup() (err error) {

	var sourceFiles = make([]string, 0)
	var debug string

	// Local variable: mutating System.Folder.Backup permanently from the
	// setting made later default-path logic use the custom folder.
	backupFolder := System.Folder.Backup
	if len(Settings.BackupPath) > 0 {
		backupFolder = Settings.BackupPath
	}

	showInfo("Backup Path:" + backupFolder)

	err = checkFolder(backupFolder)
	if err != nil {
		ShowError(err, 1070)
		return
	}

	for _, i := range SystemFiles {
		sourceFiles = append(sourceFiles, System.Folder.Config+i)
	}

	sourceFiles = append(sourceFiles, System.Folder.ImagesUpload)

	// Unique name (seconds + random suffix): two backups in the same
	// minute no longer truncate each other. Zip to a temp name in the
	// same folder, verify, rename into place, and only then rotate, so
	// a failed backup never pushes good archives out (M35).
	archiv := "threadfin_auto_backup_" + time.Now().Format("20060102_150405") + "_" + randomString(6) + ".zip"
	target := backupFolder + archiv
	tmpTarget := backupFolder + ".tmp-" + archiv

	err = zipFiles(sourceFiles, tmpTarget)
	if err != nil {
		os.Remove(tmpTarget)
		return err
	}

	err = verifyBackupArchive(tmpTarget)
	if err != nil {
		os.Remove(tmpTarget)
		return err
	}

	err = os.Rename(tmpTarget, target)
	if err != nil {
		os.Remove(tmpTarget)
		return err
	}

	debug = fmt.Sprintf("Create backup file:%s", target)
	showDebug(debug, 1)
	showInfo("Backup file:" + target)

	// Rotation after the new archive is safely in place. Only regular
	// files with the exact auto-backup prefix/suffix are candidates.
	files, err := os.ReadDir(backupFolder)
	if err != nil {
		return err
	}

	var oldBackupFiles = make([]string, 0)
	for _, file := range files {
		if file.Type().IsRegular() && strings.HasPrefix(file.Name(), "threadfin_auto_backup_") && strings.HasSuffix(file.Name(), ".zip") {
			oldBackupFiles = append(oldBackupFiles, file.Name())
		}
	}
	sort.Strings(oldBackupFiles)

	for _, name := range backupsToDelete(oldBackupFiles, Settings.BackupKeep) {
		if err := os.Remove(backupFolder + name); err != nil {
			ShowError(err, 0)
			continue
		}
		debug = fmt.Sprintf("Delete backup file:%s", name)
		showDebug(debug, 1)
	}

	return nil
}

func ThreadfinBackup() (archiv string, err error) {

	err = checkFolder(System.Folder.Temp)
	if err != nil {
		return
	}

	archiv = "threadfin_backup_" + time.Now().Format("20060102_150405") + "_" + randomString(6) + ".zip"

	var target = System.Folder.Temp + archiv
	var sourceFiles = make([]string, 0)

	for _, i := range SystemFiles {
		sourceFiles = append(sourceFiles, System.Folder.Config+i)
	}

	sourceFiles = append(sourceFiles, System.Folder.Data)

	err = zipFiles(sourceFiles, target)
	if err != nil {
		os.Remove(target)
		ShowError(err, 0)
		return
	}

	err = verifyBackupArchive(target)
	if err != nil {
		os.Remove(target)
		ShowError(err, 0)
		return
	}

	return
}

// validateRestoreStaging checks a freshly extracted restore archive before
// anything live is touched: settings.json must exist and parse, its version
// must be inside the supported window, its port must be a string, and every
// other system file present must at least parse as a JSON object. Files
// absent from the archive keep their live version (merge semantics, as
// before), so an older backup without e.g. urls.json still restores.
func validateRestoreStaging(staging string) (newPort string, err error) {

	newConfig, err := loadJSONFileToMap(filepath.Join(staging, "settings.json"))
	if err != nil {
		return "", fmt.Errorf("restore archive has no readable settings.json: %w", err)
	}

	backupVersion, ok := newConfig["version"].(string)
	if !ok || len(backupVersion) == 0 {
		return "", errors.New(getErrMsg(1013))
	}
	if backupVersion < System.Compatibility {
		return "", errors.New(getErrMsg(1013))
	}
	if len(System.DBVersion) > 0 && backupVersion > System.DBVersion {
		return "", errors.New(getErrMsg(1031))
	}

	newPort, ok = newConfig["port"].(string)
	if !ok || len(newPort) == 0 {
		return "", errors.New("restore archive settings.json has no valid port")
	}

	for _, file := range SystemFiles {
		if file == "settings.json" {
			continue
		}
		path := filepath.Join(staging, file)
		if _, err := os.Stat(path); err == nil {
			if _, err := loadJSONFileToMap(path); err != nil {
				return "", fmt.Errorf("restore archive contains unreadable %s: %w", file, err)
			}
		}
	}

	return newPort, nil
}

// preRestoreBackup snapshots the live config (system files + data folder)
// into the backup folder. A restore must never proceed without this
// rollback point, so any failure here aborts the restore.
func preRestoreBackup() (string, error) {

	if err := os.MkdirAll(System.Folder.Backup, 0755); err != nil {
		return "", err
	}

	target := System.Folder.Backup + "threadfin_pre_restore_" + time.Now().Format("20060102_150405") + ".zip"

	var sourceFiles = make([]string, 0, len(SystemFiles)+1)
	for _, i := range SystemFiles {
		sourceFiles = append(sourceFiles, System.Folder.Config+i)
	}
	sourceFiles = append(sourceFiles, System.Folder.Data)

	if err := zipFiles(sourceFiles, target); err != nil {
		return "", err
	}

	showInfo("Restore:Pre-restore backup created: " + target)
	return target, nil
}

// installRestoredFile copies one staged file over its live counterpart via
// a temp file in the destination folder + rename, so a crash or full disk
// mid-copy never leaves a half-written live file. Staging may live on a
// different filesystem than the config volume, hence copy, not rename.
func installRestoredFile(src, dst string) error {

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".restore-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmpName, dst)
}

// ThreadfinRestore restores a backup archive. The archive is extracted into
// a fresh, empty staging folder and fully validated first; only then is a
// pre-restore backup taken and the staged files installed over the live
// config, system JSON files last and settings.json very last. The running
// process keeps its old in-memory state, so a restart is required in all
// cases: the returned URL is always non-empty, which is what makes the
// web UI tell the user to restart (same message as a port change before).
func ThreadfinRestore(archive string) (newWebURL string, err error) {

	if err := os.MkdirAll(System.Folder.Temp, 0755); err != nil {
		return "", err
	}

	// Fresh staging every time: a leftover settings.json from a previous
	// restore must never validate an archive that does not contain one.
	staging, err := os.MkdirTemp(System.Folder.Temp, "restore-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)

	if err := extractZIP(archive, staging); err != nil {
		return "", err
	}

	newPort, err := validateRestoreStaging(staging)
	if err != nil {
		return "", err
	}

	if _, err := preRestoreBackup(); err != nil {
		return "", fmt.Errorf("pre-restore backup failed, restore aborted: %w", err)
	}

	// Collect staged files; install data files first, system JSON files
	// after, settings.json last.
	var dataFiles, systemFiles []string
	err = filepath.Walk(staging, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(staging, path)
		if err != nil {
			return err
		}
		if filepath.Dir(rel) == "." && rel != "settings.json" {
			for _, f := range SystemFiles {
				if rel == f {
					systemFiles = append(systemFiles, rel)
					return nil
				}
			}
		}
		if rel == "settings.json" {
			return nil // installed last, below
		}
		dataFiles = append(dataFiles, rel)
		return nil
	})
	if err != nil {
		return "", err
	}

	sort.Strings(dataFiles)
	sort.Strings(systemFiles)

	for _, rel := range append(dataFiles, systemFiles...) {
		if err := installRestoredFile(filepath.Join(staging, rel), filepath.Join(System.Folder.Config, rel)); err != nil {
			return "", fmt.Errorf("restore failed while installing %s (pre-restore backup is in %s): %w", rel, System.Folder.Backup, err)
		}
	}
	if err := installRestoredFile(filepath.Join(staging, "settings.json"), filepath.Join(System.Folder.Config, "settings.json")); err != nil {
		return "", fmt.Errorf("restore failed while installing settings.json (pre-restore backup is in %s): %w", System.Folder.Backup, err)
	}

	showHighlight("Restore:Backup restored. Restart Threadfin to apply it; the running process still holds the previous configuration in memory.")

	var url = System.URLBase + "/web/"
	newWebURL = strings.Replace(url, ":"+Settings.Port, ":"+newPort, 1)

	return newWebURL, nil
}

func ThreadfinRestoreFromWeb(input string) (newWebURL string, err error) {

	// Bound the upload before decoding it into memory (base64 of the
	// largest archive extractZIP would accept, plus slack).
	if len(input) > 1<<29 {
		return "", errors.New("restore archive too large")
	}

	// Base64 Json String in base64 umwandeln
	b64data := input[strings.IndexByte(input, ',')+1:]

	// Base64 in bytes umwandeln und speichern
	sDec, err := b64.StdEncoding.DecodeString(b64data)

	if err != nil {
		return
	}

	var archive = System.Folder.Temp + "restore_" + randomString(6) + ".zip"

	err = writeByteToFile(archive, sDec)
	if err != nil {
		return
	}

	newWebURL, err = ThreadfinRestore(archive)

	return
}

// ThreadfinRestoreFromCLI : Wiederherstellung über die Kommandozeile
func ThreadfinRestoreFromCLI(archive string) (err error) {

	var confirm string

	println()
	showInfo(fmt.Sprintf("Version:%s Build: %s", System.Version, System.Build))
	showInfo(fmt.Sprintf("Backup File:%s", archive))
	showInfo(fmt.Sprintf("System Folder:%s", getPlatformPath(System.Folder.Config)))
	println()

	fmt.Print("All data will be replaced with those from the backup. Should the files be restored? [yes|no]:")

	fmt.Scanln(&confirm)

	switch strings.ToLower(confirm) {

	case "yes":
		break

	case "no":
		return

	default:
		fmt.Println("Invalid input")
		return

	}

	if len(System.Folder.Config) > 0 {

		err = checkFilePermission(System.Folder.Config)
		if err != nil {
			return
		}

		_, err = ThreadfinRestore(archive)
		if err != nil {
			return
		}

		showHighlight(fmt.Sprintf("Restor:Backup was successfully restored. %s can now be started normally", System.Name))

	}
	return
}

// recoverSettingsFromBackup quarantines a corrupt settings.json and
// restores the settings.json from the newest usable auto-backup (M33).
// Only the default backup folder is searched: a custom backup.path lives
// in the very settings file that is corrupt. The corrupt file is copied
// aside, never deleted, and nothing is overwritten unless a valid
// replacement was found first.
func recoverSettingsFromBackup() error {

	backupFolder := System.Folder.Backup

	files, err := os.ReadDir(backupFolder)
	if err != nil {
		return err
	}

	var candidates = make([]string, 0)
	for _, file := range files {
		if file.Type().IsRegular() && strings.HasPrefix(file.Name(), "threadfin_auto_backup_") && strings.HasSuffix(file.Name(), ".zip") {
			candidates = append(candidates, file.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(candidates)))

	for _, name := range candidates {

		reader, err := zip.OpenReader(backupFolder + name)
		if err != nil {
			continue
		}

		var content []byte
		for _, file := range reader.File {
			if file.Name != "settings.json" {
				continue
			}
			rc, err := file.Open()
			if err != nil {
				break
			}
			content, err = readAllLimited(rc, 64<<20)
			rc.Close()
			if err != nil {
				content = nil
			}
			break
		}
		reader.Close()

		if len(content) == 0 {
			continue
		}

		var probe map[string]interface{}
		if err := json.Unmarshal(content, &probe); err != nil || len(probe) == 0 {
			continue
		}

		// Valid replacement in hand: quarantine the corrupt file, then swap.
		if current, err := os.ReadFile(System.File.Settings); err == nil && len(current) > 0 {
			quarantine := System.File.Settings + ".corrupt-" + time.Now().Format("20060102_150405")
			if err := writeFileAtomic(quarantine, current, 0600); err != nil {
				return err
			}
			showInfo("Settings:corrupt settings.json quarantined to " + quarantine)
		}

		if err := writeFileAtomic(System.File.Settings, content, 0600); err != nil {
			return err
		}

		showInfo("Settings:restored settings.json from auto-backup " + name)
		return nil
	}

	return fmt.Errorf("no usable auto-backup found in %s", backupFolder)
}
