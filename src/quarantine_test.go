package src

import (
	"encoding/json"
	"testing"
	"time"
)

// M26 quarantine: a vanished channel is kept 30 days, restored intact on
// reappearance, deleted only after 30 continuous days absent.
func TestQuarantineAction(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	day := int64(24 * time.Hour / time.Second)

	cases := []struct {
		name      string
		since     int64
		present   bool
		wantKeep  bool
		wantStamp int64
	}{
		{"present, never quarantined", 0, true, true, 0},
		{"present again, restored", now.Unix() - 10*day, true, true, 0},
		{"first absence stamps now", 0, false, true, now.Unix()},
		{"continued absence keeps original stamp", now.Unix() - 10*day, false, true, now.Unix() - 10*day},
		{"29 days absent, still kept", now.Unix() - 29*day, false, true, now.Unix() - 29*day},
		{"30 days absent, deleted", now.Unix() - 30*day, false, false, 0},
		{"31 days absent, deleted", now.Unix() - 31*day, false, false, 0},
	}
	for _, tc := range cases {
		keep, stamp := quarantineAction(tc.since, tc.present, now)
		if keep != tc.wantKeep || stamp != tc.wantStamp {
			t.Errorf("%s: got keep=%v stamp=%d, want keep=%v stamp=%d", tc.name, keep, stamp, tc.wantKeep, tc.wantStamp)
		}
	}
}

// A database written before the quarantine field existed loads with a
// zero stamp (not quarantined), and a stamped channel round-trips.
func TestQuarantineLegacyDatabase(t *testing.T) {
	legacy := []byte(`{"x-ID.1":{"x-active":true,"x-channelID":"101","x-name":"Canal Vie","x-mapping":"canalvie.fr"}}`)
	var channels map[string]XEPGChannelStruct
	if err := json.Unmarshal(legacy, &channels); err != nil {
		t.Fatal(err)
	}
	ch := channels["x-ID.1"]
	if channelInQuarantine(ch) {
		t.Fatal("legacy channel without stamp reported quarantined")
	}
	if ch.XChannelID != "101" || ch.XMapping != "canalvie.fr" {
		t.Fatalf("legacy channel fields lost: %+v", ch)
	}

	stamped := ch
	stamped.QuarantineSince = 1_800_000_000
	body, err := json.Marshal(map[string]XEPGChannelStruct{"x-ID.1": stamped})
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip map[string]XEPGChannelStruct
	if err := json.Unmarshal(body, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if !channelInQuarantine(roundTrip["x-ID.1"]) || roundTrip["x-ID.1"].QuarantineSince != 1_800_000_000 {
		t.Fatalf("stamp did not round-trip: %+v", roundTrip["x-ID.1"])
	}
}

// Stamping a channel stored as a generic map (loaded from disk) must not
// drop fields the struct does not know about.
func TestSetQuarantineStampPreservesUnknownFields(t *testing.T) {
	channels := map[string]interface{}{
		"x-ID.1": map[string]interface{}{"x-name": "Canal Vie", "future-field": "keep-me"},
	}

	setQuarantineStamp(channels, "x-ID.1", XEPGChannelStruct{XName: "Canal Vie"}, 1_800_000_000)
	stored := channels["x-ID.1"].(map[string]interface{})
	if stored["future-field"] != "keep-me" {
		t.Fatalf("unknown field dropped: %v", stored)
	}
	if stored["x-quarantine-since"] != int64(1_800_000_000) {
		t.Fatalf("stamp not set: %v", stored)
	}

	setQuarantineStamp(channels, "x-ID.1", XEPGChannelStruct{XName: "Canal Vie"}, 0)
	stored = channels["x-ID.1"].(map[string]interface{})
	if _, ok := stored["x-quarantine-since"]; ok {
		t.Fatalf("stamp not cleared: %v", stored)
	}
}

// Quarantined channels are excluded from the guide even when active.
func TestQuarantinedChannelNotEmittedInGuide(t *testing.T) {
	ch := XEPGChannelStruct{XActive: true, XName: "Canal Vie", XChannelID: "101"}
	if !channelEmittedInGuide(ch) {
		t.Fatal("active present channel not emitted")
	}
	ch.QuarantineSince = 1_800_000_000
	if channelEmittedInGuide(ch) {
		t.Fatal("quarantined channel emitted in guide")
	}
}

// The quarantined channel's number stays reserved for the whole
// quarantine, so restoration keeps it and no new channel can take it.
func TestQuarantinedNumberStaysReserved(t *testing.T) {
	allocator := newChannelNumberAllocator()
	quarantined := XEPGChannelStruct{XActive: true, XChannelID: "101", QuarantineSince: 1_800_000_000}
	if allocator.reserve(quarantined.XChannelID) {
		t.Fatal("first reserve reported a collision")
	}
	if id, collision := allocator.claimProviderNumber("101", 1000); !collision || id != "1000" {
		t.Fatalf("new channel took quarantined number: got %q collision=%v, want 1000/true", id, collision)
	}
}
