package src

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// F7 circuit breaker: mass absence with plenty of active streams is an
// identity mismatch and aborts; a legitimate provider removal drops the
// active count too and passes; small databases are left alone.
func TestMassQuarantineBlocked(t *testing.T) {
	cases := []struct {
		name                        string
		stored, newlyAbsent, active int
		want                        bool
	}{
		{"identity mismatch, all absent, streams collected", 100, 100, 100, true},
		{"identity mismatch, 60 percent absent", 100, 60, 90, true},
		{"exactly half absent passes", 100, 50, 100, false},
		{"normal churn under threshold", 100, 10, 95, false},
		{"legit removal, active count collapsed", 100, 80, 20, false},
		{"legit removal, active just under half", 100, 60, 49, false},
		{"small database left alone", 10, 10, 10, false},
		{"minimum sample, mismatch", 20, 11, 20, true},
		{"empty database", 0, 0, 0, false},
	}
	for _, tc := range cases {
		if got := massQuarantineBlocked(tc.stored, tc.newlyAbsent, tc.active); got != tc.want {
			t.Errorf("%s: massQuarantineBlocked(%d,%d,%d)=%v, want %v",
				tc.name, tc.stored, tc.newlyAbsent, tc.active, got, tc.want)
		}
	}
}

func f7SetupChannels(t *testing.T, n int) (restore func()) {
	t.Helper()
	oldSystem, oldSettings, oldData := System, Settings, Data
	dir := t.TempDir() + "/"
	System.Folder.Data = dir
	System.File.XEPG = dir + "xepg.json"
	Settings.Files.M3U = map[string]interface{}{"P1": map[string]interface{}{}}
	Settings.Files.HDHR = map[string]interface{}{}
	channels := make(map[string]interface{}, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("ch%d", i)
		channels[id] = map[string]interface{}{
			"_file.m3u.id": "P1",
			"url":          fmt.Sprintf("http://provider/%d", i),
			"tvg-id":       fmt.Sprintf("id%d", i),
			"x-name":       id,
			"x-active":     true,
		}
	}
	Data.XEPG.Channels = channels
	return func() { System, Settings, Data = oldSystem, oldSettings, oldData }
}

func f7QuarantinedCount() int {
	count := 0
	for _, dxc := range Data.XEPG.Channels {
		if m, ok := dxc.(map[string]interface{}); ok {
			if _, stamped := m["x-quarantine-since"]; stamped {
				count++
			}
		}
	}
	return count
}

// Mass absence with active streams collected: cleanup aborts, nothing
// is stamped, nothing is saved.
func TestCleanupMassQuarantineAborted(t *testing.T) {
	defer f7SetupChannels(t, 100)()
	active := make([]string, 100)
	for i := range active {
		active[i] = fmt.Sprintf("unmatched-hash-%d", i)
	}
	Data.Cache.Streams.Active = active

	cleanupXEPG()

	if got := f7QuarantinedCount(); got != 0 {
		t.Errorf("mass quarantine stamped %d channels despite breaker", got)
	}
	if _, err := os.Stat(System.File.XEPG); !os.IsNotExist(err) {
		t.Errorf("aborted cleanup saved the database (stat err=%v)", err)
	}
	if len(Data.XEPG.Channels) != 100 {
		t.Errorf("aborted cleanup changed channel count to %d", len(Data.XEPG.Channels))
	}
}

// Normal churn under the threshold quarantines exactly as before.
func TestCleanupNormalQuarantineUnchanged(t *testing.T) {
	defer f7SetupChannels(t, 100)()
	active := make([]string, 0, 90)
	for i := 0; i < 90; i++ {
		active = append(active, channelIdentityHash(
			fmt.Sprintf("http://provider/%d", i), fmt.Sprintf("id%d", i), "P1"))
	}
	Data.Cache.Streams.Active = active

	cleanupXEPG()

	if got := f7QuarantinedCount(); got != 10 {
		t.Errorf("normal cleanup quarantined %d channels, want 10", got)
	}
}

// A zero-channel build must not overwrite a playlist holding channels;
// the old content is kept and returned.
func TestBuildM3UEmptyRefusedOverNonEmpty(t *testing.T) {
	oldSystem, oldSettings, oldData := System, Settings, Data
	defer func() { System, Settings, Data = oldSystem, oldSettings, oldData }()
	dir := t.TempDir() + "/"
	System.Folder.Data = dir
	System.Domain = "threadfin.example:34400"
	System.ServerProtocol.XML = "http"
	Settings.ForceHttps = false
	Data.XEPG.Channels = map[string]interface{}{}
	Data.Playlist.M3U.Groups.Text = nil
	Data.Cache.StreamingURLS = nil

	old := "#EXTM3U\n#EXTINF:0,Alpha\nhttp://threadfin.example:34400/stream/a\n"
	if err := os.WriteFile(dir+"threadfin.m3u", []byte(old), 0644); err != nil {
		t.Fatal(err)
	}
	content, err := buildM3U([]string{})
	if err != nil {
		t.Fatal(err)
	}
	if content != old {
		t.Errorf("empty build returned %q, want existing playlist", content)
	}
	onDisk, _ := os.ReadFile(dir + "threadfin.m3u")
	if string(onDisk) != old {
		t.Errorf("empty build overwrote threadfin.m3u: %q", onDisk)
	}
}

// First boot: no existing playlist, an empty build writes the header
// playlist as before.
func TestBuildM3UEmptyFirstBootAllowed(t *testing.T) {
	oldSystem, oldSettings, oldData := System, Settings, Data
	defer func() { System, Settings, Data = oldSystem, oldSettings, oldData }()
	dir := t.TempDir() + "/"
	System.Folder.Data = dir
	System.Domain = "threadfin.example:34400"
	System.ServerProtocol.XML = "http"
	Settings.ForceHttps = false
	Data.XEPG.Channels = map[string]interface{}{}
	Data.Playlist.M3U.Groups.Text = nil
	Data.Cache.StreamingURLS = nil

	content, err := buildM3U([]string{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(content, "#EXTM3U") || strings.Contains(content, "#EXTINF") {
		t.Errorf("first-boot empty playlist wrong: %q", content)
	}
	if _, err := os.Stat(dir + "threadfin.m3u"); err != nil {
		t.Errorf("first-boot playlist not written: %v", err)
	}
}
