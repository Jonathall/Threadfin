package src

import (
	"archive/zip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestZip(t *testing.T, entries map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "archive.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	for name, body := range entries {
		fw, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExtractZIPConfined(t *testing.T) {
	for _, evil := range []string{"../escape.txt", "data/../../escape.txt", "/abs.txt", `..\escape.txt`} {
		archive := writeTestZip(t, map[string]string{evil: "x"})
		target := filepath.Join(t.TempDir(), "target")
		if err := extractZIP(archive, target); err == nil {
			t.Errorf("extractZIP accepted escaping entry %q", evil)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(target), "escape.txt")); err == nil {
			t.Errorf("entry %q escaped the target folder", evil)
		}
	}
}

func TestExtractZIPSymlinkRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "link.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	hdr := &zip.FileHeader{Name: "link", Method: zip.Deflate}
	hdr.SetMode(os.ModeSymlink | 0777)
	fw, err := w.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	fw.Write([]byte("/etc/passwd"))
	w.Close()
	f.Close()

	if err := extractZIP(path, filepath.Join(t.TempDir(), "target")); err == nil {
		t.Fatal("extractZIP accepted a symlink entry")
	}
}

func TestExtractZIPNormal(t *testing.T) {
	archive := writeTestZip(t, map[string]string{
		"settings.json":      `{"version":"0.5.0","port":"34400"}`,
		"data/threadfin.m3u": "#EXTM3U",
	})
	target := filepath.Join(t.TempDir(), "target")
	if err := extractZIP(archive, target); err != nil {
		t.Fatalf("extractZIP refused a normal archive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "data", "threadfin.m3u")); err != nil {
		t.Fatalf("nested entry not extracted: %v", err)
	}
}

func TestValidateRestoreStaging(t *testing.T) {
	oldCompat, oldDB := System.Compatibility, System.DBVersion
	System.Compatibility, System.DBVersion = "0.1.0", "0.5.0"
	defer func() { System.Compatibility, System.DBVersion = oldCompat, oldDB }()

	good := t.TempDir()
	os.WriteFile(filepath.Join(good, "settings.json"), []byte(`{"version":"0.5.0","port":"34400"}`), 0644)
	if port, err := validateRestoreStaging(good); err != nil || port != "34400" {
		t.Fatalf("valid staging refused: port=%q err=%v", port, err)
	}

	cases := map[string]string{
		"missing settings": "",
		"port not string":  `{"version":"0.5.0","port":34400}`,
		"version missing":  `{"port":"34400"}`,
		"version too new":  `{"version":"9.9.9","port":"34400"}`,
		"version too old":  `{"version":"0.0.1","port":"34400"}`,
		"not json":         `{broken`,
	}
	for name, body := range cases {
		dir := t.TempDir()
		if body != "" {
			os.WriteFile(filepath.Join(dir, "settings.json"), []byte(body), 0644)
		}
		if _, err := validateRestoreStaging(dir); err == nil {
			t.Errorf("%s: staging accepted", name)
		}
	}

	// A present but corrupt system file must refuse the restore.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"version":"0.5.0","port":"34400"}`), 0644)
	os.WriteFile(filepath.Join(dir, "xepg.json"), []byte(`{broken`), 0644)
	if _, err := validateRestoreStaging(dir); err == nil {
		t.Error("corrupt xepg.json accepted")
	}
}

func TestValidateStreamURL(t *testing.T) {
	allowed := []string{
		"http://provider.example/live/user/pass/1.ts",
		"https://provider.example:8443/live/1.m3u8",
		"rtsp://192.168.1.10:554/stream",
		"rtmp://provider.example/live/key",
		"udp://239.0.0.1:1234",
	}
	for _, u := range allowed {
		if err := validateStreamURL(u); err != nil {
			t.Errorf("validateStreamURL(%q) refused: %v", u, err)
		}
	}

	refused := []string{
		"",
		"file:///etc/passwd",
		"concat:file1|file2",
		"tcp://10.10.7.8:34400",
		"--sout=#std{access=file,dst=/tmp/x}",
		"-i",
		"http:///no-host",
		"provider.example/no-scheme",
		"http://provider.example/\nmalformed",
	}
	for _, u := range refused {
		if err := validateStreamURL(u); err == nil {
			t.Errorf("validateStreamURL(%q) accepted", u)
		}
	}
}

func TestMakeInterfaceFromHDHRMalformed(t *testing.T) {
	content := []byte(`[
		{"GuideName":"Good","GuideNumber":"2.1","URL":"http://hdhr/auto/v2.1"},
		{"GuideName":"Numeric","GuideNumber":5,"URL":"http://hdhr/auto/v5"},
		{"GuideName":"NoURL","GuideNumber":"3"},
		{"GuideNumber":"4","URL":"http://hdhr/auto/v4"},
		"not-an-object",
		42,
		null
	]`)
	channels, err := makeInteraceFromHDHR(content, "hdhr", "1")
	if err != nil {
		t.Fatalf("parser errored on malformed entries: %v", err)
	}
	if len(channels) != 2 {
		t.Fatalf("expected 2 surviving channels, got %d: %v", len(channels), channels)
	}
	numeric := channels[1].(map[string]string)
	if numeric["ID-1"] != "5" {
		t.Errorf("numeric GuideNumber formatted as %q, want %q", numeric["ID-1"], "5")
	}

	if channels, err := makeInteraceFromHDHR([]byte(`{broken`), "hdhr", "1"); err == nil || channels == nil {
		t.Errorf("broken JSON: channels=%v err=%v, want empty slice + error", channels, err)
	}
}

func TestGetLineupEmptyIsJSONArray(t *testing.T) {
	oldSource, oldURLs := Settings.EpgSource, System.File.URLS
	Settings.EpgSource = ""
	System.File.URLS = filepath.Join(t.TempDir(), "urls.json")
	defer func() { Settings.EpgSource, System.File.URLS = oldSource, oldURLs }()

	content, err := getLineup()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(content)) != "[]" {
		t.Errorf("empty lineup marshals as %q, want []", content)
	}
}

func TestLogCleanUpKeepsRecent(t *testing.T) {
	oldRAM, oldLog := Settings.LogEntriesRAM, WebScreenLog.Log
	defer func() { Settings.LogEntriesRAM, WebScreenLog.Log = oldRAM, oldLog }()

	Settings.LogEntriesRAM = 3
	WebScreenLog.Log = []string{"1", "2", "3", "4", "5"}
	logCleanUp()
	if got := strings.Join(WebScreenLog.Log, ","); got != "3,4,5" {
		t.Errorf("logCleanUp kept %q, want 3,4,5", got)
	}

	// RAM limit of 0 must not wipe the log.
	Settings.LogEntriesRAM = 0
	WebScreenLog.Log = []string{"1", "2"}
	logCleanUp()
	if len(WebScreenLog.Log) != 2 {
		t.Errorf("logEntriesRAM=0 wiped the log: %v", WebScreenLog.Log)
	}
}

func TestThreadfinRestoreEndToEnd(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "config") + string(os.PathSeparator)
	os.MkdirAll(filepath.Join(config, "data"), 0755)
	os.WriteFile(filepath.Join(config, "settings.json"), []byte(`{"version":"0.5.0","port":"34400","marker":"old"}`), 0644)

	oldFolder, oldPort, oldURL := System.Folder, Settings.Port, System.URLBase
	oldCompat, oldDB := System.Compatibility, System.DBVersion
	System.Folder.Config = config
	System.Folder.Data = filepath.Join(config, "data") + string(os.PathSeparator)
	System.Folder.Backup = filepath.Join(config, "backup") + string(os.PathSeparator)
	System.Folder.Temp = filepath.Join(root, "tmp") + string(os.PathSeparator)
	Settings.Port = "34400"
	System.URLBase = "http://10.10.7.8:34400"
	System.Compatibility, System.DBVersion = "0.1.0", "0.5.0"
	defer func() {
		System.Folder, Settings.Port, System.URLBase = oldFolder, oldPort, oldURL
		System.Compatibility, System.DBVersion = oldCompat, oldDB
	}()

	// Hostile archive: refused, live config untouched.
	evil := writeTestZip(t, map[string]string{
		"settings.json": `{"version":"0.5.0","port":"34400"}`,
		"../escape.txt": "x",
	})
	if _, err := ThreadfinRestore(evil); err == nil {
		t.Fatal("hostile archive restored")
	}
	live, _ := os.ReadFile(filepath.Join(config, "settings.json"))
	if !strings.Contains(string(live), `"old"`) {
		t.Fatalf("live settings modified by refused restore: %s", live)
	}

	// Valid archive: installed, pre-restore backup taken, restart URL returned.
	good := writeTestZip(t, map[string]string{
		"settings.json":      `{"version":"0.5.0","port":"34401","marker":"new"}`,
		"data/threadfin.m3u": "#EXTM3U",
	})
	url, err := ThreadfinRestore(good)
	if err != nil {
		t.Fatalf("valid restore failed: %v", err)
	}
	if url != "http://10.10.7.8:34401/web/" {
		t.Errorf("restart URL = %q", url)
	}
	live, _ = os.ReadFile(filepath.Join(config, "settings.json"))
	if !strings.Contains(string(live), `"new"`) {
		t.Fatalf("restored settings not installed: %s", live)
	}
	backups, _ := filepath.Glob(filepath.Join(config, "backup", "threadfin_pre_restore_*.zip"))
	if len(backups) != 1 {
		t.Fatalf("expected exactly 1 pre-restore backup, got %v", backups)
	}
}
