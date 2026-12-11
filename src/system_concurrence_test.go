package src

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

// C6: lineup/M3U generation inserts into the streaming URL cache
// while stream requests look entries up and refresh paths reset the
// map. Run with -race.
func TestConcurrentStreamingURLCache(t *testing.T) {
	resetStreamingURLS()
	t.Cleanup(func() { resetStreamingURLS() })

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				url := fmt.Sprintf("http://provider.invalid/live/%d-%d.ts", i, j)
				if _, err := createStreamingURL("M3U", "Mtest", "1", "chan", url, nil, nil, nil); err != nil {
					t.Errorf("createStreamingURL: %v", err)
					return
				}
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				// Lookup may miss after a reset; the point is no race.
				_, _ = getStreamInfo(getMD5("Mtest-http://provider.invalid/live/0-0.ts"))
				if _, err := json.Marshal(snapshotStreamingURLS()); err != nil {
					t.Errorf("marshal snapshot: %v", err)
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			_ = resetStreamingURLS()
		}
	}()
	wg.Wait()
}
