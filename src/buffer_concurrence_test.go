package src

import (
	"fmt"
	"sync"
	"testing"
)

// resetBufferGlobals isolates the admission tests from other tests
// sharing the package globals.
func resetBufferGlobals(t *testing.T) {
	t.Helper()
	BufferInformation.Range(func(key, _ interface{}) bool {
		BufferInformation.Delete(key)
		return true
	})
	BufferClients.Range(func(key, _ interface{}) bool {
		BufferClients.Delete(key)
		return true
	})
	t.Cleanup(func() {
		BufferInformation.Range(func(key, _ interface{}) bool {
			BufferInformation.Delete(key)
			return true
		})
		BufferClients.Range(func(key, _ interface{}) bool {
			BufferClients.Delete(key)
			return true
		})
	})
}

func admissionTemplate() Playlist {
	return Playlist{
		Folder:       "/tmp/threadfin-test/Mtest/",
		PlaylistID:   "Mtest",
		PlaylistName: "test",
		Tuner:        2,
		Buffer:       "ffmpeg",
	}
}

// C7: simultaneous first admissions on distinct channels must admit
// exactly Tuner streams with distinct IDs; the rest are refused, none
// overwrites another.
func TestAdmitStreamConcurrentDistinctChannels(t *testing.T) {
	resetBufferGlobals(t)

	const clients = 50
	results := make(chan streamAdmission, clients)
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			url := fmt.Sprintf("http://provider.invalid/live/%d.ts", i)
			results <- admitStream(admissionTemplate(), url, nil, nil, nil, "chan", "10.0.0.1", "test")
		}(i)
	}
	wg.Wait()
	close(results)

	admitted := 0
	refused := 0
	ids := make(map[int]bool)
	for admission := range results {
		if admission.tunerFull {
			refused++
			continue
		}
		admitted++
		if ids[admission.streamID] {
			t.Errorf("streamID %d admitted twice", admission.streamID)
		}
		ids[admission.streamID] = true
	}
	if admitted != 2 || refused != clients-2 {
		t.Errorf("admitted %d refused %d, want 2/%d", admitted, refused, clients-2)
	}
	if got := countStreams("Mtest"); got != 2 {
		t.Errorf("countStreams = %d, want 2", got)
	}
}

// C7/C6: simultaneous admissions on the same channel stack onto one
// stream and every increment lands in both counters.
func TestAdmitStreamConcurrentSameChannelStacks(t *testing.T) {
	resetBufferGlobals(t)

	const clients = 50
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			admission := admitStream(admissionTemplate(), "http://provider.invalid/live/1.ts", nil, nil, nil, "chan", "10.0.0.1", "test")
			if admission.tunerFull {
				t.Error("same-channel admission refused as tuner full")
			}
		}()
	}
	wg.Wait()

	if got := countStreams("Mtest"); got != 1 {
		t.Fatalf("countStreams = %d, want 1", got)
	}
	playlist, stream, playlistOK, streamOK := lookupStream("Mtest", 0)
	if !playlistOK || !streamOK {
		t.Fatal("stacked stream not found")
	}
	Lock.Lock()
	clientsCount := playlist.Clients[0].Connection
	Lock.Unlock()
	if clientsCount != clients {
		t.Errorf("Clients counter = %d, want %d", clientsCount, clients)
	}
	if c, ok := BufferClients.Load("Mtest" + stream.MD5); !ok || c.(ClientConnection).Connection != clients {
		t.Errorf("BufferClients = %v (ok=%v), want %d", c, ok, clients)
	}
	if got := getActiveClientCount(); got != clients {
		t.Errorf("getActiveClientCount = %d, want %d", got, clients)
	}
}

// C6: kills racing admissions and UI polls must not corrupt the maps
// or counters; after every client leaves, nothing remains.
func TestConcurrentAdmitKillAndPoll(t *testing.T) {
	resetBufferGlobals(t)

	const clients = 40
	var wg sync.WaitGroup

	// UI poller racing everything (cleanUpStaleClients + counters).
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = getActiveClientCount()
				_ = getActivePlaylistCount()
			}
		}
	}()

	var clientsWG sync.WaitGroup
	for i := 0; i < clients; i++ {
		clientsWG.Add(1)
		go func() {
			defer clientsWG.Done()
			admission := admitStream(admissionTemplate(), "http://provider.invalid/live/1.ts", nil, nil, nil, "chan", "10.0.0.1", "test")
			if admission.tunerFull {
				t.Error("same-channel admission refused as tuner full")
				return
			}
			killClientConnectionGen(admission.streamID, "Mtest", false, admission.generation)
		}()
	}
	clientsWG.Wait()
	close(stop)
	wg.Wait()

	if got := countStreams("Mtest"); got != 0 {
		t.Errorf("countStreams after all kills = %d, want 0", got)
	}
	if got := getActiveClientCount(); got != 0 {
		t.Errorf("getActiveClientCount after all kills = %d, want 0", got)
	}
	if _, ok := BufferInformation.Load("Mtest"); ok {
		t.Error("playlist entry remains after all kills")
	}
}
