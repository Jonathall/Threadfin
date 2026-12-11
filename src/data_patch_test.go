package src

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// saveGlobals snapshots the package globals these tests mutate.
func saveGlobals(t *testing.T) {
	t.Helper()
	oldSystem, oldSettings := System, Settings
	oldPreserved := preservedSettingsKeys
	t.Cleanup(func() {
		System, Settings = oldSystem, oldSettings
		preservedSettingsKeys = oldPreserved
	})
}

func TestBackupsToDelete(t *testing.T) {
	names := []string{"a", "b", "c", "d"}
	if got := backupsToDelete(names, 2); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("keep=2: got %v", got)
	}
	if got := backupsToDelete(names, 10); got != nil {
		t.Fatalf("keep=10: got %v, want nil", got)
	}
	// Negative or zero keep must never mean delete-all (M35).
	if got := backupsToDelete(names, -5); got != nil {
		t.Fatalf("keep=-5: got %v, want nil", got)
	}
	if got := backupsToDelete(names, 0); got != nil {
		t.Fatalf("keep=0: got %v, want nil", got)
	}
}

func TestValidateXEpgMapping(t *testing.T) {
	if err := validateXEpgMapping(nil, 164000); err == nil {
		t.Fatal("empty mapping over existing accepted")
	}
	if err := validateXEpgMapping(map[string]interface{}{}, 3); err == nil {
		t.Fatal("empty mapping over existing accepted")
	}
	if err := validateXEpgMapping(nil, 0); err != nil {
		t.Fatalf("empty mapping over empty refused: %v", err)
	}
	if err := validateXEpgMapping(map[string]interface{}{"1": "nope"}, 0); err == nil {
		t.Fatal("non-object entry accepted")
	}
	if err := validateXEpgMapping(map[string]interface{}{"1": map[string]interface{}{"x-active": true}}, 5); err != nil {
		t.Fatalf("valid mapping refused: %v", err)
	}
}

func TestScheduleDueAndDedupe(t *testing.T) {
	loopStart := time.Date(2026, 12, 10, 0, 0, 30, 0, time.Local)
	// Exact minute.
	if !scheduleDue(time.Date(2026, 12, 10, 3, 0, 10, 0, time.Local), loopStart, "0300", "") {
		t.Fatal("0300 not due at 03:00")
	}
	// Missed by drift/scan: still due later the same day (catch-up).
	if !scheduleDue(time.Date(2026, 12, 10, 3, 47, 0, 0, time.Local), loopStart, "0300", "") {
		t.Fatal("0300 not caught up at 03:47")
	}
	// Already ran today.
	if scheduleDue(time.Date(2026, 12, 10, 3, 47, 0, 0, time.Local), loopStart, "0300", "2026-12-10") {
		t.Fatal("0300 due twice the same day")
	}
	// Not yet.
	if scheduleDue(time.Date(2026, 12, 10, 2, 59, 0, 0, time.Local), loopStart, "0300", "") {
		t.Fatal("0300 due early")
	}
	// Passed before process start: no catch-up at startup.
	lateStart := time.Date(2026, 12, 10, 10, 0, 0, 0, time.Local)
	if scheduleDue(lateStart, lateStart, "0300", "") {
		t.Fatal("0300 caught up at startup")
	}
	if got := dedupeSchedules([]string{"0300", "0300", "0400", "0300"}); len(got) != 2 {
		t.Fatalf("dedupe: got %v", got)
	}
}

func TestValidateTempPath(t *testing.T) {
	saveGlobals(t)
	dir := t.TempDir()
	System.Folder.Config = filepath.Join(dir, "config") + string(os.PathSeparator)
	System.Folder.Data = filepath.Join(dir, "config", "data") + string(os.PathSeparator)
	System.Folder.Backup = filepath.Join(dir, "config", "backup") + string(os.PathSeparator)
	Settings.BackupPath = ""

	if err := validateTempPath(filepath.Join(dir, "tmp")); err != nil {
		t.Fatalf("plain temp path refused: %v", err)
	}
	if err := validateTempPath(System.Folder.Config); err == nil {
		t.Fatal("temp.path == config accepted")
	}
	if err := validateTempPath(filepath.Join(dir, "config", "data", "tmp")); err == nil {
		t.Fatal("temp.path inside data accepted")
	}
	if err := validateTempPath(dir); err == nil {
		t.Fatal("temp.path containing config accepted")
	}
	if err := validateTempPath(string(os.PathSeparator)); err == nil {
		t.Fatal("temp.path root accepted")
	}
	if err := validateTempPath(""); err == nil {
		t.Fatal("empty temp.path accepted")
	}
}

func TestWipeTempFolderSentinel(t *testing.T) {
	dir := t.TempDir()
	precious := filepath.Join(dir, "precious.txt")
	if err := os.WriteFile(precious, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	// No sentinel: contents must survive.
	if err := wipeTempFolder(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(precious); err != nil {
		t.Fatal("folder without sentinel was wiped")
	}
	// Sentinel now exists: next wipe empties the folder.
	if err := wipeTempFolder(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(precious); !os.IsNotExist(err) {
		t.Fatal("folder with sentinel was not wiped")
	}
}

func TestCheckFolderCreatesMissing(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "a", "b") + string(os.PathSeparator)
	if err := checkFolder(nested); err != nil {
		t.Fatalf("checkFolder nested: %v", err)
	}
	if info, err := os.Stat(nested); err != nil || !info.IsDir() {
		t.Fatalf("nested folder not created: %v", err)
	}
	// A file where the folder should be is an error, not success.
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkFolder(file + string(os.PathSeparator)); err == nil {
		t.Fatal("checkFolder on a file accepted")
	}
}

func TestLoadJSONFileToMapNullAndMissing(t *testing.T) {
	dir := t.TempDir()
	nullFile := filepath.Join(dir, "null.json")
	if err := os.WriteFile(nullFile, []byte("null"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err := loadJSONFileToMap(nullFile)
	if err != nil {
		t.Fatal(err)
	}
	if m == nil {
		t.Fatal("null JSON returned nil map")
	}
	m["x"] = 1 // must not panic

	if _, err := loadJSONFileToMap(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestUnknownSettingsKeys(t *testing.T) {
	var settings SettingsStruct
	settings.Port = "34400"
	unknown := unknownSettingsKeys(map[string]interface{}{
		"port":       "34400",
		"future.key": "keep-me",
		"another":    float64(3),
	}, settings)
	if unknown["future.key"] != "keep-me" || unknown["another"] != float64(3) {
		t.Fatalf("unknown keys lost: %v", unknown)
	}
	if _, ok := unknown["port"]; ok {
		t.Fatal("known key reported as unknown")
	}
}

func TestZipFilesMissingSourceAndPerms(t *testing.T) {
	saveGlobals(t)
	dir := t.TempDir()
	System.Folder.Config = dir + string(os.PathSeparator)
	System.Folder.Data = filepath.Join(dir, "data") + string(os.PathSeparator)

	target := filepath.Join(dir, "out.zip")
	if err := zipFiles([]string{filepath.Join(dir, "missing.json")}, target); err == nil {
		t.Fatal("missing source silently accepted")
	}

	src := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(src, []byte(`{"port":"34400"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := zipFiles([]string{src}, target); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("zip perm = %o, want 600", info.Mode().Perm())
	}
	if err := verifyBackupArchive(target); err != nil {
		t.Fatalf("verifyBackupArchive: %v", err)
	}
}

func TestThreadfinAutoBackupRotationAfterCreate(t *testing.T) {
	saveGlobals(t)
	dir := t.TempDir()
	config := filepath.Join(dir, "config") + string(os.PathSeparator)
	backup := filepath.Join(dir, "backup") + string(os.PathSeparator)
	images := filepath.Join(config, "data", "images") + string(os.PathSeparator)
	for _, d := range []string{config, backup, images} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range SystemFiles {
		if err := os.WriteFile(config+f, []byte(`{"port":"34400"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Three old backups plus an unrelated zip that must never rotate.
	for _, name := range []string{
		"threadfin_auto_backup_20260101_000000_AAAAAA.zip",
		"threadfin_auto_backup_20260102_000000_AAAAAA.zip",
		"threadfin_auto_backup_20260103_000000_AAAAAA.zip",
		"my_threadfin_auto_backup_notes.zip",
	} {
		if err := os.WriteFile(backup+name, []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	System.Folder.Config = config
	System.Folder.Data = filepath.Join(config, "data") + string(os.PathSeparator)
	System.Folder.Backup = backup
	System.Folder.ImagesUpload = images
	Settings.BackupPath = backup
	Settings.BackupKeep = 2

	if err := ThreadfinAutoBackup(); err != nil {
		t.Fatal(err)
	}

	entries, err := os.ReadDir(backup)
	if err != nil {
		t.Fatal(err)
	}
	auto, other := 0, 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "threadfin_auto_backup_") {
			auto++
			info, _ := e.Info()
			if info.Mode().Perm() != 0600 {
				t.Fatalf("backup %s perm = %o, want 600", e.Name(), info.Mode().Perm())
			}
		} else {
			other++
		}
	}
	if auto != 2 {
		t.Fatalf("auto backups after rotation = %d, want 2", auto)
	}
	if other != 1 {
		t.Fatalf("unrelated zip was rotated away, entries: %v", entries)
	}
}

func TestRecoverSettingsFromBackup(t *testing.T) {
	saveGlobals(t)
	dir := t.TempDir()
	config := filepath.Join(dir, "config") + string(os.PathSeparator)
	backup := filepath.Join(dir, "backup") + string(os.PathSeparator)
	for _, d := range []string{config, backup} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	System.Folder.Config = config
	System.Folder.Data = filepath.Join(config, "data") + string(os.PathSeparator)
	System.Folder.Backup = backup
	System.File.Settings = config + "settings.json"

	good := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(good, []byte(`{"port":"34400","uuid":"abc"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := zipFiles([]string{good}, backup+"threadfin_auto_backup_20260101_000000_AAAAAA.zip"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(System.File.Settings, []byte("{corrupt"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := recoverSettingsFromBackup(); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(System.File.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), `"uuid":"abc"`) {
		t.Fatalf("settings not restored: %s", content)
	}
	if info, _ := os.Stat(System.File.Settings); info.Mode().Perm() != 0600 {
		t.Fatalf("restored settings perm = %o, want 600", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(config)
	quarantined := false
	for _, e := range entries {
		if strings.Contains(e.Name(), ".corrupt-") {
			quarantined = true
		}
	}
	if !quarantined {
		t.Fatal("corrupt settings not quarantined")
	}
}

func TestCreateSystemFilesChmodAndStatError(t *testing.T) {
	saveGlobals(t)
	dir := t.TempDir()
	config := dir + string(os.PathSeparator)
	System.Folder.Config = config

	// Existing file with loose perms gets tightened (M41).
	if err := os.WriteFile(config+"authentication.json", []byte("{}"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := createSystemFiles(); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(config + "authentication.json"); info.Mode().Perm() != 0600 {
		t.Fatalf("authentication.json perm = %o, want 600", info.Mode().Perm())
	}

	// A directory where settings.json should be: stat error that is not
	// IsNotExist must abort, not truncate/recreate (M33).
	if err := os.Remove(config + "settings.json"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(config+"settings.json", 0700); err != nil {
		t.Fatal(err)
	}
	if err := createSystemFiles(); err == nil {
		t.Fatal("createSystemFiles accepted settings.json as directory")
	}
	if info, err := os.Stat(config + "settings.json"); err != nil || !info.IsDir() {
		t.Fatal("settings.json directory was replaced")
	}
}

func TestSaveSettingsClampPreserveAndTempFallback(t *testing.T) {
	saveGlobals(t)
	dir := t.TempDir()
	config := filepath.Join(dir, "config") + string(os.PathSeparator)
	if err := os.MkdirAll(config, 0700); err != nil {
		t.Fatal(err)
	}
	System.AppName = "threadfin"
	System.Folder.Config = config
	System.Folder.Data = filepath.Join(config, "data") + string(os.PathSeparator)
	System.Folder.Backup = filepath.Join(config, "backup") + string(os.PathSeparator)
	System.File.Settings = config + "settings.json"
	preservedSettingsKeys = map[string]interface{}{"future.key": "keep-me"}

	var settings SettingsStruct
	settings.UUID = "test-uuid"
	settings.BackupKeep = -3
	settings.TempPath = config // overlaps config: must fall back (M34)

	if err := saveSettings(settings); err != nil {
		t.Fatal(err)
	}
	if Settings.BackupKeep != 10 {
		t.Fatalf("BackupKeep = %d, want clamped to 10", Settings.BackupKeep)
	}
	if strings.HasPrefix(System.Folder.Temp, config) {
		t.Fatalf("temp folder stayed inside config: %s", System.Folder.Temp)
	}
	content, err := os.ReadFile(System.File.Settings)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "future.key") {
		t.Fatalf("unknown key not preserved: %s", content)
	}
	if info, _ := os.Stat(System.File.Settings); info.Mode().Perm() != 0600 {
		t.Fatalf("settings perm = %o, want 600", info.Mode().Perm())
	}
}
