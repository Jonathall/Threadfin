package src

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

// C6: XEPG rebuilds publish channel maps copy-on-write while
// lineup/M3U/UI readers iterate snapshots. Run with -race.
func TestConcurrentPublishAndSnapshotChannels(t *testing.T) {
	publishXEPGChannels(map[string]interface{}{})
	publishXMLTVMapping(map[string]interface{}{})
	t.Cleanup(func() {
		publishXEPGChannels(nil)
		publishXMLTVMapping(nil)
	})

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				channels := make(map[string]interface{}, 50)
				for k := 0; k < 50; k++ {
					channels[fmt.Sprintf("x-ID.%d", k)] = map[string]interface{}{"x-name": fmt.Sprintf("chan-%d-%d", i, j)}
				}
				publishXEPGChannels(channels)
				publishXMLTVMapping(map[string]interface{}{"file.xml": channels})
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if _, err := json.Marshal(snapshotXEPGChannels()); err != nil {
					t.Errorf("marshal channels snapshot: %v", err)
					return
				}
				if _, err := json.Marshal(snapshotXMLTVMapping()); err != nil {
					t.Errorf("marshal xmltv snapshot: %v", err)
					return
				}
				_, _ = streamCounts()
				_ = snapshotStreamsActive()
			}
		}()
	}
	wg.Wait()
}

// C6: exactly one XEPG build claim wins; the scan counter tracks it.
func TestClaimXEPGBuildExclusive(t *testing.T) {
	var wg sync.WaitGroup
	wins := make(chan bool, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wins <- claimXEPGBuild()
		}()
	}
	wg.Wait()
	close(wins)
	count := 0
	for win := range wins {
		if win {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("claim winners = %d, want 1", count)
	}
	if !scanInProgress() {
		t.Error("scan status not set while claim held")
	}
	releaseXEPGBuild()
	if scanInProgress() {
		t.Error("scan status still set after release")
	}
}
