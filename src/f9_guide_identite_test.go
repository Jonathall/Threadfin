package src

import (
	"os"
	"strings"
	"testing"
)

// F9 guide remap: an active channel whose stored guide mapping no longer
// resolves is remapped by normalized tvg-id only when unique on both
// sides; ambiguity, absence and manual unmapping leave it untouched.
func TestGuideRemapInMapping(t *testing.T) {
	oldSystem, oldSettings, oldData := System, Settings, Data
	defer func() { System, Settings, Data = oldSystem, oldSettings, oldData }()
	dir := t.TempDir() + "/"
	System.Folder.Data = dir
	System.File.XEPG = dir + "xepg.json"
	Settings.Filter = nil
	Data.Cache.Streams.Active = []string{"hash"}

	guide := map[string]interface{}{
		"guide.xml": map[string]interface{}{
			"CanalVie.ca":  map[string]interface{}{"id": "CanalVie.ca"},
			"RDS.ca":       map[string]interface{}{"id": "RDS.ca"},
			"rds.CA":       map[string]interface{}{"id": "rds.CA"},
			"TVA.ca":       map[string]interface{}{"id": "TVA.ca"},
			"Ambiguous.ca": map[string]interface{}{"id": "Ambiguous.ca"},
		},
	}
	Data.XMLTV.Mapping = guide

	mk := func(id, name, tvgID, file, mapping string) XEPGChannelStruct {
		return XEPGChannelStruct{
			XEPG: id, XName: name, TvgName: name, TvgID: tvgID,
			XActive: true, XChannelID: "101", XmltvFile: file, XMapping: mapping,
			URL: "http://provider/" + id, FileM3UID: "P1",
		}
	}
	Data.XEPG.Channels = map[string]interface{}{
		// Broken mapping, unique normalized tvg-id match: remapped.
		"x-ID.1": mk("x-ID.1", "Canal Vie", "canalvie.CA", "guide.xml", "OldCanalVie"),
		// Broken mapping, guide side ambiguous (RDS.ca vs rds.CA): kept.
		"x-ID.2": mk("x-ID.2", "RDS", "RDS.CA", "guide.xml", "OldRDS"),
		// Broken mapping, channel side ambiguous (two channels, one
		// tvg-id): neither remapped.
		"x-ID.3": mk("x-ID.3", "Ambiguous A", "Ambiguous.ca", "guide.xml", "OldAmb"),
		"x-ID.4": mk("x-ID.4", "Ambiguous B", "ambiguous.ca", "guide.xml", "OldAmb"),
		// Broken mapping, no guide match at all: kept.
		"x-ID.5": mk("x-ID.5", "Absent", "Absent.ca", "guide.xml", "OldAbsent"),
		// Active but manually unmapped: never forced.
		"x-ID.6": mk("x-ID.6", "Manual", "TVA.ca", "-", "-"),
		// Mapping still resolves: untouched.
		"x-ID.7": mk("x-ID.7", "TVA", "TVA.ca", "guide.xml", "TVA.ca"),
	}

	if err := mapping(); err != nil {
		t.Fatalf("mapping: %v", err)
	}
	got := func(id string) XEPGChannelStruct {
		ch, ok := Data.XEPG.Channels[id].(XEPGChannelStruct)
		if !ok {
			t.Fatalf("%s: unexpected stored type %T", id, Data.XEPG.Channels[id])
		}
		return ch
	}
	if ch := got("x-ID.1"); ch.XMapping != "CanalVie.ca" || ch.XmltvFile != "guide.xml" {
		t.Errorf("unique remap: got %s/%s, want guide.xml/CanalVie.ca", ch.XmltvFile, ch.XMapping)
	}
	if ch := got("x-ID.2"); ch.XMapping != "OldRDS" {
		t.Errorf("guide-ambiguous remap must not happen, got %s", ch.XMapping)
	}
	if ch := got("x-ID.3"); ch.XMapping != "OldAmb" {
		t.Errorf("channel-ambiguous remap must not happen, got %s", ch.XMapping)
	}
	if ch := got("x-ID.4"); ch.XMapping != "OldAmb" {
		t.Errorf("channel-ambiguous remap must not happen, got %s", ch.XMapping)
	}
	if ch := got("x-ID.5"); ch.XMapping != "OldAbsent" {
		t.Errorf("absent remap must not happen, got %s", ch.XMapping)
	}
	if ch := got("x-ID.6"); ch.XMapping != "-" || ch.XmltvFile != "-" {
		t.Errorf("manual unmapping must be respected, got %s/%s", ch.XmltvFile, ch.XMapping)
	}
	if ch := got("x-ID.7"); ch.XMapping != "TVA.ca" {
		t.Errorf("resolved mapping touched: %s", ch.XMapping)
	}
}

func TestGuideNoProgramReason(t *testing.T) {
	guide := map[string]interface{}{
		"guide.xml": map[string]interface{}{
			"TVA.ca": map[string]interface{}{"id": "TVA.ca"},
		},
	}
	cases := []struct {
		name    string
		channel XEPGChannelStruct
		want    string
	}{
		{"unmapped", XEPGChannelStruct{XmltvFile: "-", XMapping: "-"}, "no guide mapping"},
		{"unresolved", XEPGChannelStruct{XmltvFile: "guide.xml", XMapping: "Gone.ca"}, "no longer resolves"},
		{"resolved empty", XEPGChannelStruct{XmltvFile: "guide.xml", XMapping: "TVA.ca"}, "no programmes"},
	}
	for _, tc := range cases {
		if got := guideNoProgramReason(guide, tc.channel); !strings.Contains(got, tc.want) {
			t.Errorf("%s: reason %q does not contain %q", tc.name, got, tc.want)
		}
	}
}

// F9: an x-ID freed by deletion is never reissued, across refreshes,
// thanks to the persisted high-water mark; without the sidecar the
// fallback is max(existing)+1 (pre-F9 databases).
func TestXEPGNextIDNeverReused(t *testing.T) {
	oldSystem := System
	defer func() { System = oldSystem }()
	dir := t.TempDir() + "/"
	System.File.XEPG = dir + "xepg.json"

	channels := map[string]interface{}{"x-ID.0": nil, "x-ID.41": nil, "other": nil}
	if got := loadXEPGNextID(channels); got != 42 {
		t.Fatalf("fallback max+1: got %d, want 42", got)
	}
	if err := saveXEPGNextID(100); err != nil {
		t.Fatal(err)
	}
	// Highest channel deleted since: counter still wins.
	delete(channels, "x-ID.41")
	if got := loadXEPGNextID(channels); got != 100 {
		t.Fatalf("persisted high-water: got %d, want 100", got)
	}
	// Corrupt sidecar falls back instead of breaking allocation.
	if err := os.WriteFile(xepgNextIDFile(), []byte("junk"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := loadXEPGNextID(channels); got != 1 {
		t.Fatalf("corrupt sidecar fallback: got %d, want 1", got)
	}
}

// F9 dedup: hash twins with a different name or number are distinct
// lineup entries and survive; exact name+number twins still dedupe.
func TestRemoveDuplicateChannelsKeepsDifferingTwins(t *testing.T) {
	oldSystem, oldData := System, Data
	defer func() { System, Data = oldSystem, oldData }()
	dir := t.TempDir() + "/"
	System.Folder.Data = dir
	System.File.XEPG = dir + "xepg.json"

	mk := func(id, name, number string) map[string]interface{} {
		return map[string]interface{}{
			"_file.m3u.id": "P1",
			"url":          "http://provider/same",
			"tvg-id":       "ICI.ca",
			"x-name":       name,
			"tvg-name":     name,
			"x-channelID":  number,
			"x-active":     true,
			"x-epg":        id,
		}
	}
	channels := map[string]interface{}{
		"x-ID.41": mk("x-ID.41", "CA : ICI Radio Canada Québec", "104"),
		"x-ID.38": mk("x-ID.38", "CA : ICI Quebec Telus", "105"),        // different name+number: keep
		"x-ID.39": mk("x-ID.39", "CA : ICI Radio Canada Québec", "106"), // different number: keep
		"x-ID.40": mk("x-ID.40", "CA : ICI Radio Canada Québec", "104"), // exact twin of .41: dedupe
	}
	removeDuplicateChannels(channels)
	for _, id := range []string{"x-ID.41", "x-ID.38", "x-ID.39"} {
		if _, ok := channels[id]; !ok {
			t.Errorf("%s was deleted, want kept", id)
		}
	}
	if _, ok := channels["x-ID.40"]; ok {
		if _, ok41 := channels["x-ID.41"]; ok41 {
			t.Errorf("exact twin x-ID.40 kept alongside x-ID.41, want one removed")
		}
	}
	if len(channels) != 3 {
		t.Errorf("got %d channels, want 3", len(channels))
	}
}

// F9: ambiguous URL-refresh channels whose stored URL left the playlist
// are named; ambiguous-but-current and unique channels are not.
func TestStaleAmbiguousURLChannels(t *testing.T) {
	streams := []M3UChannelStructXEPG{
		{TvgID: "RDS.ca", TvgName: "RDS", URL: "http://provider/rds-new"},
		{TvgID: "RDS.ca", TvgName: "RDS Telus", URL: "http://provider/rds-telus"},
		{TvgID: "TVA.ca", TvgName: "TVA", URL: "http://provider/tva"},
	}
	db := map[string]XEPGChannelStruct{
		"x-ID.1": {XName: "RDS", TvgID: "RDS.ca", URL: "http://provider/rds-old"},         // stale, ambiguous
		"x-ID.2": {XName: "RDS Telus", TvgID: "RDS.ca", URL: "http://provider/rds-telus"}, // current
		"x-ID.3": {XName: "TVA", TvgID: "TVA.ca", URL: "http://provider/tva-old"},         // unique: refreshed elsewhere
	}
	stale := staleAmbiguousURLChannels(streams, db)
	if len(stale) != 1 || !strings.Contains(stale[0], "x-ID.1") {
		t.Fatalf("stale = %v, want only x-ID.1", stale)
	}
}
