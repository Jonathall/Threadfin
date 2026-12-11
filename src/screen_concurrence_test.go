package src

import (
	"errors"
	"sync"
	"testing"
)

// C6: concurrent log writers (buffer goroutines, ffmpeg log scanner,
// handlers) racing UI snapshots and resets must not race or lose the
// log structure. Run with -race.
func TestConcurrentWebLogAndNotifications(t *testing.T) {
	oldRAM := Settings.LogEntriesRAM
	Settings.LogEntriesRAM = 100
	resetWebLog()
	logMutex.Lock()
	System.Notification = nil
	logMutex.Unlock()
	t.Cleanup(func() {
		Settings.LogEntriesRAM = oldRAM
		resetWebLog()
	})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				showInfo("Streaming Status: test")
				showDebug("Buffer Status: test", 0)
				showWarning(2005)
				ShowError(errors.New("test"), 0)
				showHighlight("START OF BACKUP: test")
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = webLogSnapshot()
				_ = notificationSnapshot()
				logCleanUp()
			}
		}()
	}
	wg.Wait()

	snapshot := webLogSnapshot()
	if len(snapshot.Log) > 100 {
		t.Errorf("web log not trimmed: %d entries", len(snapshot.Log))
	}
	if snapshot.Warnings == 0 || snapshot.Errors == 0 {
		t.Errorf("warning/error counters lost: warnings=%d errors=%d", snapshot.Warnings, snapshot.Errors)
	}
	if got := len(notificationSnapshot()); got > 10 {
		t.Errorf("notifications not bounded: %d", got)
	}
}
