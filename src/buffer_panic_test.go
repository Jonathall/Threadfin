package src

import (
	"os"
	"sync"
	"testing"
)

// Field panic 2026-12-11: last client left, kill path removed the
// segment folder while the ffmpeg writer still had the segment file
// open; avfs memfs delete() nils the node data without the node lock
// and the next Write panicked with slice bounds [offset:0], killing
// the process. Removal must defer until the writer unregisters.
func TestRemoveBufferFolderDefersWhileWriterActive(t *testing.T) {
	initBufferVFS()
	folder := "/tmp/threadfin/playlist1/abc123-7/"
	if err := checkVFSFolder(folder, bufferVFS); err != nil {
		t.Fatal(err)
	}
	tmpFile := folder + "1.ts"
	created, err := bufferVFS.Create(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	created.Close()

	registerBufferWriter(folder)
	f, err := bufferVFS.OpenFile(tmpFile, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 4096)
	for i := 0; i < 680; i++ { // ~2.8 MB, field panic offset class
		if _, err := writeBufferSegment(f, chunk); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	// Last client leaves: kill path requests folder removal.
	removeBufferFolder(folder)

	// Writer must keep writing to intact data, not panic.
	for i := 0; i < 10; i++ {
		if _, err := writeBufferSegment(f, chunk); err != nil {
			t.Fatalf("write after removal request %d: %v", i, err)
		}
	}
	if _, err := bufferVFS.Stat(tmpFile); err != nil {
		t.Fatalf("segment removed under active writer: %v", err)
	}
	f.Close()

	// Writer exits: deferred removal now happens.
	unregisterBufferWriter(folder)
	if _, err := bufferVFS.Stat(bufferFolderPath(folder)); err == nil {
		t.Fatal("folder still present after writer exit, deferred removal lost")
	}
}

// Concurrent writer + repeated removal requests: no panic, no race,
// folder gone after the writer unregisters.
func TestBufferWriterRemovalRace(t *testing.T) {
	initBufferVFS()
	folder := "/tmp/threadfin/playlist1/def456-9/"
	if err := checkVFSFolder(folder, bufferVFS); err != nil {
		t.Fatal(err)
	}
	tmpFile := folder + "1.ts"
	created, err := bufferVFS.Create(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	created.Close()

	registerBufferWriter(folder)
	f, err := bufferVFS.OpenFile(tmpFile, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		chunk := make([]byte, 4096)
		for i := 0; i < 500; i++ {
			if _, err := writeBufferSegment(f, chunk); err != nil {
				t.Errorf("concurrent write %d: %v", i, err)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			removeBufferFolder(folder)
		}
	}()
	wg.Wait()
	f.Close()
	unregisterBufferWriter(folder)
	if _, err := bufferVFS.Stat(bufferFolderPath(folder)); err == nil {
		t.Fatal("folder still present after race + unregister")
	}
}

// Belt-and-braces: even a removal that bypasses the registry (direct
// RemoveAll, as a stale handler deleting old segments could) must
// surface as a write error, never a process-killing panic.
func TestWriteBufferSegmentRecoversMemfsPanic(t *testing.T) {
	initBufferVFS()
	folder := "/tmp/threadfin/playlist1/ghi789-3/"
	if err := checkVFSFolder(folder, bufferVFS); err != nil {
		t.Fatal(err)
	}
	tmpFile := folder + "1.ts"
	created, err := bufferVFS.Create(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	created.Close()
	f, err := bufferVFS.OpenFile(tmpFile, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	chunk := make([]byte, 4096)
	for i := 0; i < 100; i++ {
		if _, err := writeBufferSegment(f, chunk); err != nil {
			t.Fatal(err)
		}
	}
	_ = bufferVFS.RemoveAll(bufferFolderPath(folder))
	if _, err := writeBufferSegment(f, chunk); err == nil {
		t.Fatal("write after direct RemoveAll: want error, got nil")
	}
	f.Close()
}
