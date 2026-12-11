package src

import (
	"sync"
	"testing"
)

// C6: provider counter/compatibility updates publish clones while
// stream admission reads provider parameters. Run with -race.
func TestConcurrentProviderSettings(t *testing.T) {
	setSettingsFiles("m3u", map[string]interface{}{
		"Mtest": map[string]interface{}{"name": "test", "tuner": float64(2), "buffer": "ffmpeg"},
	})
	t.Cleanup(func() { setSettingsFiles("m3u", nil) })

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				clone := cloneProviderMap(getSettingsFiles("m3u"))
				if entry, ok := clone["Mtest"].(map[string]interface{}); ok {
					entry["counter.download"] = float64(j)
				}
				setSettingsFiles("m3u", clone)
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if got := getProviderParameter("Mtest", "m3u", "name"); got != "test" {
					t.Errorf("provider name = %q, want test", got)
					return
				}
				_ = getLocalProviderFiles("m3u")
			}
		}()
	}
	wg.Wait()
}

// C6: one provider download run per file type at a time.
func TestClaimProviderDownloadExclusive(t *testing.T) {
	release, ok := claimProviderDownload("m3u")
	if !ok {
		t.Fatal("first claim refused")
	}
	if _, ok := claimProviderDownload("m3u"); ok {
		t.Fatal("second concurrent claim accepted")
	}
	releaseOther, ok := claimProviderDownload("xmltv")
	if !ok {
		t.Fatal("claim for another type refused")
	}
	releaseOther()
	release()
	releaseAgain, ok := claimProviderDownload("m3u")
	if !ok {
		t.Fatal("claim after release refused")
	}
	releaseAgain()
}
