package src

import "testing"

func TestNextBackupNumberSkipsMissingBackups(t *testing.T) {
	backup := &BackupStream{PlaylistID: "M1", URL: "http://example.invalid/"}

	// Only BackupChannel2 exists: primary failure must go straight to
	// backup 2, not retry the primary URL as "backup 1" (M10).
	stream := ThisStream{BackupChannel2: backup}
	if got := nextBackupNumber(stream, 0); got != 2 {
		t.Errorf("nextBackupNumber(only backup2, primary) = %d, want 2", got)
	}
	if got := nextBackupNumber(stream, 2); got != 0 {
		t.Errorf("nextBackupNumber(only backup2, after backup2) = %d, want 0", got)
	}

	stream = ThisStream{BackupChannel1: backup, BackupChannel3: backup}
	if got := nextBackupNumber(stream, 0); got != 1 {
		t.Errorf("nextBackupNumber(backup1+3, primary) = %d, want 1", got)
	}
	if got := nextBackupNumber(stream, 1); got != 3 {
		t.Errorf("nextBackupNumber(backup1+3, after backup1) = %d, want 3", got)
	}
	if got := nextBackupNumber(stream, 3); got != 0 {
		t.Errorf("nextBackupNumber(backup1+3, after backup3) = %d, want 0", got)
	}

	if got := nextBackupNumber(ThisStream{}, 0); got != 0 {
		t.Errorf("nextBackupNumber(no backup, primary) = %d, want 0", got)
	}
}

func TestMaxSegmentNumber(t *testing.T) {
	if got := maxSegmentNumber([]string{"1.ts", "2.ts", "10.ts", "notes.txt"}); got != 10 {
		t.Errorf("maxSegmentNumber = %d, want 10", got)
	}
	if got := maxSegmentNumber(nil); got != 0 {
		t.Errorf("maxSegmentNumber(nil) = %d, want 0", got)
	}
	if got := maxSegmentNumber([]string{"a.ts", ".ts"}); got != 0 {
		t.Errorf("maxSegmentNumber(non-numeric) = %d, want 0", got)
	}
}

func TestPruneOldSegments(t *testing.T) {
	existing := map[string]bool{"2.ts": true, "3.ts": true}
	got := pruneOldSegments([]string{"1.ts", "2.ts", "99.ts", "3.ts"}, existing)
	if len(got) != 2 || got[0] != "2.ts" || got[1] != "3.ts" {
		t.Errorf("pruneOldSegments = %v, want [2.ts 3.ts]", got)
	}
}

func TestSafeBufferFolder(t *testing.T) {
	unsafe := []string{"", "/", ".", "./", "x", "/x/"}
	for _, folder := range unsafe {
		if safeBufferFolder(folder) {
			t.Errorf("safeBufferFolder(%q) = true, want false", folder)
		}
	}
	safe := []string{"/tmp/playlist/md5/", "temp/playlist/md5/", "/tmp/playlist/md5"}
	for _, folder := range safe {
		if !safeBufferFolder(folder) {
			t.Errorf("safeBufferFolder(%q) = false, want true", folder)
		}
	}
}

func TestClampTuner(t *testing.T) {
	if got := clampTuner(0); got != 1 {
		t.Errorf("clampTuner(0) = %d, want 1", got)
	}
	if got := clampTuner(-3); got != 1 {
		t.Errorf("clampTuner(-3) = %d, want 1", got)
	}
	if got := clampTuner(2); got != 2 {
		t.Errorf("clampTuner(2) = %d, want 2", got)
	}
}

func TestStreamGenerationMonotone(t *testing.T) {
	a := nextStreamGeneration()
	b := nextStreamGeneration()
	if a == 0 || b <= a {
		t.Errorf("generations not monotone/non-zero: %d then %d", a, b)
	}
}

// setupBufferState installs one playlist/stream/client in the global
// buffer maps and returns a cleanup function.
func setupBufferState(t *testing.T, playlistID string, stream ThisStream, clientConnection int, bufferClients *ClientConnection) func() {
	t.Helper()
	initBufferVFS()
	playlist := Playlist{
		PlaylistID: playlistID,
		Tuner:      2,
		Streams:    map[int]ThisStream{0: stream},
		Clients:    map[int]ThisClient{0: {Connection: clientConnection}},
	}
	BufferInformation.Store(playlistID, playlist)
	if bufferClients != nil {
		BufferClients.Store(playlistID+stream.MD5, *bufferClients)
	}
	return func() {
		BufferInformation.Delete(playlistID)
		BufferClients.Delete(playlistID + stream.MD5)
	}
}

func TestKillClientConnectionGenIgnoresStaleGeneration(t *testing.T) {
	stream := ThisStream{MD5: "abc", Folder: "/tmp/M1/abc/", Generation: 222, Status: true}
	cleanup := setupBufferState(t, "M1", stream, 1, &ClientConnection{Connection: 1})
	defer cleanup()

	// Stale handler from generation 111 must not touch generation 222
	// reusing streamID 0 (M13).
	killClientConnectionGen(0, "M1", false, 111)
	if _, ok := BufferInformation.Load("M1"); !ok {
		t.Fatal("stale-generation kill deleted the playlist")
	}
	if c, ok := BufferClients.Load("M1abc"); !ok || c.(ClientConnection).Connection != 1 {
		t.Fatalf("stale-generation kill changed BufferClients: %v, %v", c, ok)
	}

	// The current generation releases normally and frees everything.
	killClientConnectionGen(0, "M1", false, 222)
	if _, ok := BufferInformation.Load("M1"); ok {
		t.Fatal("current-generation kill left the playlist behind")
	}
	if _, ok := BufferClients.Load("M1abc"); ok {
		t.Fatal("current-generation kill left BufferClients behind")
	}
}

func TestCleanUpStaleClientsCoherent(t *testing.T) {
	// Dead stream: client at 0, no BufferClients. Cleanup must remove
	// stream + client + playlist together (M8/M14), not just Clients.
	stream := ThisStream{MD5: "dead", Folder: "/tmp/M2/dead/", Generation: 1, Status: true}
	cleanup := setupBufferState(t, "M2", stream, 0, nil)
	defer cleanup()

	cleanUpStaleClients()
	if _, ok := BufferInformation.Load("M2"); ok {
		t.Fatal("cleanup left dead playlist behind")
	}

	// Live stream with a disagreeing Clients counter: BufferClients
	// says 1 client, so cleanup must not reap it.
	stream = ThisStream{MD5: "live", Folder: "/tmp/M3/live/", Generation: 1, Status: true}
	cleanupLive := setupBufferState(t, "M3", stream, 0, &ClientConnection{Connection: 1})
	defer cleanupLive()

	cleanUpStaleClients()
	p, ok := BufferInformation.Load("M3")
	if !ok {
		t.Fatal("cleanup deleted a live playlist")
	}
	if _, ok := p.(Playlist).Streams[0]; !ok {
		t.Fatal("cleanup deleted a live stream")
	}
}

func TestCleanUpStaleClientsSweepsGhostStream(t *testing.T) {
	// Ghost (M8): Streams entry with no Clients entry and no
	// BufferClients, counting against the tuner forever.
	initBufferVFS()
	playlist := Playlist{
		PlaylistID: "M4",
		Tuner:      2,
		Streams:    map[int]ThisStream{0: {MD5: "ghost", Folder: "/tmp/M4/ghost/", Generation: 1, Status: true}},
		Clients:    map[int]ThisClient{},
	}
	BufferInformation.Store("M4", playlist)
	defer BufferInformation.Delete("M4")

	cleanUpStaleClients()
	if _, ok := BufferInformation.Load("M4"); ok {
		t.Fatal("cleanup left ghost playlist behind")
	}
}

func TestGetBufTmpFilesPrunesOldSegments(t *testing.T) {
	initBufferVFS()
	folder := "/tmp/M5/abc/"
	if err := bufferVFS.MkdirAll(getPlatformPath(folder), 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for _, name := range []string{"1.ts", "2.ts", "3.ts", "notes.txt"} {
		f, err := bufferVFS.Create(folder + name)
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
		f.Close()
	}

	stream := ThisStream{Folder: folder, OldSegments: []string{"1.ts", "99.ts"}}
	tmpFiles := getBufTmpFiles(&stream)

	// 3.ts is the in-progress segment and is excluded; 1.ts was
	// already seen; only 2.ts is new.
	if len(tmpFiles) != 1 || tmpFiles[0] != "2.ts" {
		t.Fatalf("getBufTmpFiles = %v, want [2.ts]", tmpFiles)
	}
	// 99.ts no longer exists and must be forgotten (M15).
	for _, name := range stream.OldSegments {
		if name == "99.ts" {
			t.Fatalf("OldSegments still contains deleted 99.ts: %v", stream.OldSegments)
		}
	}
}

func TestGetBufTmpFilesNoNumericSegments(t *testing.T) {
	initBufferVFS()
	folder := "/tmp/M6/abc/"
	if err := bufferVFS.MkdirAll(getPlatformPath(folder), 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		f, err := bufferVFS.Create(folder + name)
		if err != nil {
			t.Fatalf("Create %s: %v", name, err)
		}
		f.Close()
	}

	// Used to panic on fileIDs[:len(fileIDs)-1] (mineurs buffer).
	stream := ThisStream{Folder: folder}
	if tmpFiles := getBufTmpFiles(&stream); len(tmpFiles) != 0 {
		t.Fatalf("getBufTmpFiles = %v, want empty", tmpFiles)
	}

	// Empty folder path must be refused, not resolved to "./" (M10).
	stream = ThisStream{Folder: ""}
	if tmpFiles := getBufTmpFiles(&stream); len(tmpFiles) != 0 {
		t.Fatalf("getBufTmpFiles(empty folder) = %v, want empty", tmpFiles)
	}
}

func TestClientConnectionGenerationMismatchDeletesNothing(t *testing.T) {
	folder := "/tmp/M7/abc/"
	current := ThisStream{MD5: "abc", Folder: folder, PlaylistID: "M7", Generation: 222, Status: true}
	// setupBufferState reinitializes the VFS, so create files after it.
	cleanup := setupBufferState(t, "M7", current, 1, &ClientConnection{Connection: 1})
	defer cleanup()

	if err := bufferVFS.MkdirAll(getPlatformPath(folder), 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	f, err := bufferVFS.Create(folder + "1.ts")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.Close()

	// Old ffmpeg (generation 111) sees the new incarnation: it must
	// stop (false) without removing the new stream's folder (M13).
	stale := current
	stale.Generation = 111
	if clientConnection(stale) {
		t.Fatal("clientConnection(stale generation) = true, want false")
	}
	if _, err := bufferVFS.Stat(folder + "1.ts"); err != nil {
		t.Fatalf("stale generation removed the new stream's segment folder: %v", err)
	}
	if _, ok := BufferInformation.Load("M7"); !ok {
		t.Fatal("stale generation removed the new stream's playlist")
	}
}
