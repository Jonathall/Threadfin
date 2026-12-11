package src

/*
  Render tuner-limit image as video [ffmpeg]
  -loop 1 -i stream-limit.jpg -c:v libx264 -t 1 -pix_fmt yuv420p -vf scale=1920:1080  stream-limit.ts
*/

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/avfs/avfs/vfs/memfs"
)

type BackupStream struct {
	PlaylistID string
	URL        string
}

// streamGenerationCounter hands out a monotone generation per stream
// instance (M13). streamIDs are recycled (smallest free ID), so the ID
// alone cannot tell a live stream from a previous incarnation that a
// stale handler or a blocked ffmpeg still refers to. Every mutation
// path that acts on behalf of a specific incarnation checks the
// generation before touching shared state.
var streamGenerationCounter atomic.Uint64

func nextStreamGeneration() uint64 {
	return streamGenerationCounter.Add(1)
}

// generationMatches reports whether stream is the incarnation gen
// refers to. gen == 0 means "unspecified" (legacy callers) and matches
// anything; streams created by bufferingStream always carry gen != 0.
func generationMatches(stream ThisStream, gen uint64) bool {
	return gen == 0 || stream.Generation == gen
}

// nextBackupNumber returns the next backup channel (1-3) that actually
// exists after the attempt that just failed (0 = primary), or 0 when no
// backup remains (M10). The old logic incremented blindly and retried
// the primary URL when the numbered backup was nil.
func nextBackupNumber(stream ThisStream, failedAttempt int) int {
	backups := []*BackupStream{stream.BackupChannel1, stream.BackupChannel2, stream.BackupChannel3}
	for i, backup := range backups {
		if i+1 > failedAttempt && backup != nil {
			return i + 1
		}
	}
	return 0
}

// maxSegmentNumber returns the highest numeric segment in names
// ("12.ts" -> 12), or 0 when there is none. A backup ffmpeg continues
// numbering above this so handlers do not filter its segments out as
// already seen (M10).
func maxSegmentNumber(names []string) int {
	max := 0
	for _, name := range names {
		id := strings.Replace(name, ".ts", "", -1)
		if n, err := strconv.Atoi(id); err == nil && n > max {
			max = n
		}
	}
	return max
}

// pruneOldSegments drops remembered segment names whose file no longer
// exists, bounding OldSegments to the folder contents instead of the
// whole session (M15). Segment numbering is monotone within a stream
// incarnation (backup included, M10), so a deleted name never
// reappears and pruning cannot cause a re-send.
func pruneOldSegments(old []string, existing map[string]bool) []string {
	kept := old[:0]
	for _, name := range old {
		if existing[name] {
			kept = append(kept, name)
		}
	}
	return kept
}

// safeBufferFolder guards recursive deletes in the buffer memfs (M10):
// an empty or root-like folder would turn RemoveAll into RemoveAll("./")
// or RemoveAll("/") and wipe every stream's segments. Real stream
// folders are <temp>/<playlistID>/<md5>/ and always contain a separator.
func safeBufferFolder(folder string) bool {
	if len(folder) < 2 {
		return false
	}
	// Require at least two path components ("<playlist>/<md5>" at
	// minimum): "", "./", "/" and single-component paths like "/x/"
	// are never a stream segment folder, and recursively deleting
	// them would wipe siblings or the whole memfs.
	trimmed := strings.Trim(folder, "/\\")
	components := 0
	for _, part := range strings.FieldsFunc(trimmed, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part != "." && part != ".." {
			components++
		}
	}
	return components >= 2
}

// clampTuner keeps a missing or malformed tuner setting from disabling
// the tuner check entirely (tuner 0/negative, mineurs buffer).
func clampTuner(tuner int) int {
	if tuner < 1 {
		return 1
	}
	return tuner
}

// removeBufferFolder deletes a stream segment folder, refusing unsafe
// paths. Errors are ignored: the folder may already be gone.
func removeBufferFolder(folder string) {
	if !safeBufferFolder(folder) || bufferVFS == nil {
		return
	}
	// getPlatformPath drops the last element, which is correct only
	// for the trailing-separator form bufferingStream creates
	// ("<temp>/<playlist>/<md5>/"). Without the separator it would
	// delete the parent playlist folder and every sibling stream.
	path := folder
	if strings.HasSuffix(folder, "/") || strings.HasSuffix(folder, "\\") {
		path = getPlatformPath(folder)
	}
	_ = bufferVFS.RemoveAll(path)
}

func getActiveClientCount() (count int) {
	count = 0
	cleanUpStaleClients() // Ensure stale clients are removed first

	// Hold Lock so a concurrent kill cannot delete the playlist between
	// the Range snapshot and the Store below, which would resurrect a
	// dead playlist (M8).
	Lock.Lock()
	defer Lock.Unlock()

	BufferInformation.Range(func(key, value interface{}) bool {
		playlist, ok := value.(Playlist)
		if !ok {
			fmt.Printf("Invalid type assertion for playlist: %v\n", value)
			return true
		}

		for clientID, client := range playlist.Clients {
			if client.Connection < 0 {
				fmt.Printf("Client ID %d has negative connections: %d. Resetting to 0.\n", clientID, client.Connection)
				client.Connection = 0
				playlist.Clients[clientID] = client
				if _, ok := BufferInformation.Load(key); ok {
					BufferInformation.Store(key, playlist)
				}
			}
			count += client.Connection
		}

		fmt.Printf("Playlist %s has %d active clients\n", playlist.PlaylistID, len(playlist.Clients))
		return true
	})

	return count
}

func getActivePlaylistCount() (count int) {
	count = 0
	BufferInformation.Range(func(key, value interface{}) bool {
		count++
		return true
	})
	return count
}

func cleanUpStaleClients() {
	// Lock serializes against killClientConnection: without it the
	// unconditional Store at the end resurrects a playlist that was
	// deleted while the cleanup was iterating (M8).
	Lock.Lock()
	defer Lock.Unlock()

	BufferInformation.Range(func(key, value interface{}) bool {
		playlist, ok := value.(Playlist)
		if !ok {
			fmt.Printf("Invalid type assertion for playlist: %v\n", value)
			return true
		}

		for clientID, client := range playlist.Clients {
			if client.Connection > 0 {
				continue
			}
			stream, hasStream := playlist.Streams[clientID]
			if hasStream {
				// A stream whose BufferClients counter is still
				// positive is live; the counters disagree (M14) but
				// deleting only the Clients entry, as before, left
				// Streams/BufferClients behind forever. Leave live
				// streams alone; remove dead ones coherently.
				if c, ok := BufferClients.Load(playlist.PlaylistID + stream.MD5); ok && c.(ClientConnection).Connection > 0 {
					continue
				}
				fmt.Printf("Removing stale stream ID %d from playlist %s\n", clientID, playlist.PlaylistID)
				BufferClients.Delete(playlist.PlaylistID + stream.MD5)
				delete(playlist.Streams, clientID)
				removeBufferFolder(stream.Folder)
			}
			fmt.Printf("Removing stale client ID %d from playlist %s\n", clientID, playlist.PlaylistID)
			delete(playlist.Clients, clientID)
		}

		// Sweep ghost streams (M8): a Streams entry with no Clients
		// entry and no live BufferClients counter counts against the
		// tuner forever. A starting stream always has Clients >= 1,
		// so this cannot reap a stream that is still starting.
		for streamID, stream := range playlist.Streams {
			if _, ok := playlist.Clients[streamID]; ok {
				continue
			}
			if c, ok := BufferClients.Load(playlist.PlaylistID + stream.MD5); ok && c.(ClientConnection).Connection > 0 {
				continue
			}
			fmt.Printf("Removing ghost stream ID %d from playlist %s\n", streamID, playlist.PlaylistID)
			BufferClients.Delete(playlist.PlaylistID + stream.MD5)
			delete(playlist.Streams, streamID)
			removeBufferFolder(stream.Folder)
		}

		if len(playlist.Streams) == 0 && len(playlist.Clients) == 0 {
			BufferInformation.Delete(key)
		} else if _, ok := BufferInformation.Load(key); ok {
			// Only store back a playlist that still exists (M8).
			BufferInformation.Store(key, playlist)
		}
		return true
	})
}

func getClientIP(r *http.Request) string {
	// Check the X-Forwarded-For header first
	forwarded := r.Header.Get("X-Forwarded-For")
	if forwarded != "" {
		// X-Forwarded-For may contain multiple IP addresses; return the first one
		ips := strings.Split(forwarded, ",")
		return strings.TrimSpace(ips[0])
	}

	// Check the X-Real-IP header next
	realIP := r.Header.Get("X-Real-IP")
	if realIP != "" {
		return realIP
	}

	// Fallback to RemoteAddr
	ip := r.RemoteAddr
	if strings.Contains(ip, ":") {
		// Remove port if present
		ip = strings.Split(ip, ":")[0]
	}

	return ip
}

func createStreamID(stream map[int]ThisStream, ip, userAgent string) (streamID int) {
	streamID = 0
	uniqueIdentifier := fmt.Sprintf("%s-%s", ip, userAgent)

	for i := 0; i <= len(stream); i++ {
		if _, ok := stream[i]; !ok {
			streamID = i
			break
		}
	}

	if _, ok := stream[streamID]; ok && stream[streamID].ClientID == uniqueIdentifier {
		// Return the same ID if the combination already exists
		return streamID
	}

	return
}

func bufferingStream(playlistID string, streamingURL string, backupStream1 *BackupStream, backupStream2 *BackupStream, backupStream3 *BackupStream, channelName string, w http.ResponseWriter, r *http.Request) {
	bufferingStreamAttempt(playlistID, streamingURL, backupStream1, backupStream2, backupStream3, channelName, w, r, 0)
}

// bufferingStreamAttempt is bufferingStream with a bounded retry when
// the playlist entry appears/disappears under it (M8 guards): retrying
// joins the existing playlist as a restream instead of refusing a
// client that merely raced another client's first request.
func bufferingStreamAttempt(playlistID string, streamingURL string, backupStream1 *BackupStream, backupStream2 *BackupStream, backupStream3 *BackupStream, channelName string, w http.ResponseWriter, r *http.Request, attempt int) {

	retry := func() bool {
		if attempt >= 3 {
			return false
		}
		bufferingStreamAttempt(playlistID, streamingURL, backupStream1, backupStream2, backupStream3, channelName, w, r, attempt+1)
		return true
	}

	// An empty playlistID panicked on playlist.PlaylistID[0:1] below
	// (mineurs buffer) and leaked whatever had been created.
	if playlistID == "" {
		httpStatusError(w, r, 404)
		return
	}

	time.Sleep(time.Duration(Settings.BufferTimeout) * time.Millisecond)

	var playlist Playlist
	var client ThisClient
	var stream ThisStream
	var streaming = false
	var streamID int
	var streamGeneration uint64
	var debug string
	var timeOut = 0
	var newStream = true

	//w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Connection", "close")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	// Check whether the playlist is already in use
	Lock.Lock()
	if p, ok := BufferInformation.Load(playlistID); !ok {
		Lock.Unlock() // Unlock early if not found
		var playlistType string

		// Playlist is not yet in use, create default values for the playlist
		playlist.Folder = System.Folder.Temp + playlistID + string(os.PathSeparator)
		playlist.PlaylistID = playlistID
		playlist.Streams = make(map[int]ThisStream)
		playlist.Clients = make(map[int]ThisClient)

		err := checkVFSFolder(playlist.Folder, bufferVFS)
		if err != nil {
			ShowError(err, 000)
			httpStatusError(w, r, 404)
			return
		}

		switch playlist.PlaylistID[0:1] {

		case "M":
			playlistType = "m3u"

		case "H":
			playlistType = "hdhr"

		}

		var playListBuffer string
		systemMutex.Lock()
		playListInterface := Settings.Files.M3U[playlistID]
		if playListInterface == nil {
			playListInterface = Settings.Files.HDHR[playlistID]
		}
		if playListMap, ok := playListInterface.(map[string]interface{}); ok {
			if buffer, ok := playListMap["buffer"].(string); ok {
				playListBuffer = buffer
			} else {
				playListBuffer = "-"
			}
		}
		systemMutex.Unlock()

		playlist.Buffer = playListBuffer

		playlist.Tuner = getTuner(playlistID, playlistType)

		playlist.PlaylistName = getProviderParameter(playlist.PlaylistID, playlistType, "name")

		playlist.HttpProxyIP = getProviderParameter(playlist.PlaylistID, playlistType, "http_proxy.ip")
		playlist.HttpProxyPort = getProviderParameter(playlist.PlaylistID, playlistType, "http_proxy.port")

		playlist.HttpUserOrigin = getProviderParameter(playlist.PlaylistID, playlistType, "http_headers.origin")
		playlist.HttpUserReferer = getProviderParameter(playlist.PlaylistID, playlistType, "http_headers.referer")

		// Create default values for the stream
		streamID = createStreamID(playlist.Streams, getClientIP(r), r.UserAgent())

		client.Connection += 1

		stream.URL = streamingURL
		stream.BackupChannel1 = backupStream1
		stream.BackupChannel2 = backupStream2
		stream.BackupChannel3 = backupStream3
		stream.ChannelName = channelName
		stream.Status = false
		// MD5/Folder/Generation are set before the entry becomes
		// visible: a restream matching in between used to see
		// MD5 == "" and desynchronize the client counters (M12/M14).
		stream.MD5 = getMD5(streamingURL)
		stream.Folder = playlist.Folder + stream.MD5 + string(os.PathSeparator)
		stream.PlaylistID = playlistID
		stream.PlaylistName = playlist.PlaylistName
		stream.Generation = nextStreamGeneration()
		streamGeneration = stream.Generation

		playlist.Streams[streamID] = stream
		playlist.Clients[streamID] = client

		Lock.Lock()
		if _, exists := BufferInformation.Load(playlistID); exists {
			// Another client created this playlist while we were
			// building ours. Overwriting it would orphan its streams
			// and let our kill delete theirs (M8; full admission
			// atomicity is C7, out of scope). Refuse and let the
			// client retry against the existing playlist.
			Lock.Unlock()
			if !retry() {
				httpStatusError(w, r, 503)
			}
			return
		}
		BufferInformation.Store(playlistID, playlist)
		Lock.Unlock()

	} else {
		playlist = p.(Playlist)
		Lock.Unlock()

		// Playlist is already used for streaming
		// Check if the URL is already streaming from another client.
		for id := range playlist.Streams {

			stream = playlist.Streams[id]
			client = playlist.Clients[id]

			stream.BackupChannel1 = backupStream1
			stream.BackupChannel2 = backupStream2
			stream.BackupChannel3 = backupStream3
			stream.ChannelName = channelName
			stream.Status = false

			if streamingURL == stream.URL {

				streamID = id
				streamGeneration = stream.Generation
				newStream = false
				client.Connection += 1

				playlist.Clients[streamID] = client

				Lock.Lock()
				if _, ok := BufferInformation.Load(playlistID); !ok {
					// Playlist was deleted under us: storing our
					// copy back would resurrect it (M8).
					Lock.Unlock()
					if !retry() {
						httpStatusError(w, r, 503)
					}
					return
				}
				BufferInformation.Store(playlistID, playlist)

				// Relative increment under Lock (M14). The old code
				// wrote back an absolute value read before a
				// concurrent departure, so the counter could end up
				// above the real client count and never reach 0.
				if c, ok := BufferClients.Load(playlistID + stream.MD5); ok {
					var clients = c.(ClientConnection)
					clients.Connection++
					showInfo(fmt.Sprintf("Streaming Status:Channel: %s (Clients: %d)", stream.ChannelName, clients.Connection))
					BufferClients.Store(playlistID+stream.MD5, clients)
				} else {
					// First handler has not stored BufferClients yet
					// (M12): seed it with the Clients count, which
					// already includes us. The first handler uses
					// LoadOrStore, so it will not overwrite this.
					BufferClients.LoadOrStore(playlistID+stream.MD5, ClientConnection{Connection: client.Connection})
				}
				Lock.Unlock()

				debug = fmt.Sprintf("Restream Status:Playlist: %s - Channel: %s - Connections: %d", playlist.PlaylistName, stream.ChannelName, client.Connection)

				showDebug(debug, 1)

				break
			}

		}

		// New stream for an already active playlist
		if newStream {

			// Check if the playlist allows another stream (Tuner)
			if len(playlist.Streams) >= playlist.Tuner {
				// If there are backup URLs, use them
				if backupStream1 != nil {
					bufferingStream(backupStream1.PlaylistID, backupStream1.URL, nil, backupStream2, backupStream3, channelName, w, r)
					// The backup recursion owned the response; falling
					// through used to append the stream-limit video
					// after it (mineurs buffer).
					return
				} else if backupStream2 != nil && backupStream1 == nil {
					bufferingStream(backupStream2.PlaylistID, backupStream2.URL, nil, nil, backupStream3, channelName, w, r)
					return
				} else if backupStream3 != nil && backupStream1 == nil && backupStream2 == nil {
					bufferingStream(backupStream3.PlaylistID, backupStream3.URL, nil, nil, nil, channelName, w, r)
					return
				}

				showInfo(fmt.Sprintf("Streaming Status:Playlist: %s - No new connections available. Tuner = %d", playlist.PlaylistName, playlist.Tuner))

				if value, ok := webUI["html/video/stream-limit.ts"]; ok {

					content := GetHTMLString(value.(string))

					// Headers must be set before WriteHeader; the old
					// code set them after (including a malformed
					// "Content-Length:" name), so they never applied.
					w.Header().Set("Content-Type", "video/mpeg")
					w.WriteHeader(200)

					for i := 1; i < 60; i++ {
						select {
						case <-r.Context().Done():
							return
						default:
						}
						_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(30 * time.Second))
						if _, err := w.Write([]byte(content)); err != nil {
							return
						}
						time.Sleep(time.Duration(500) * time.Millisecond)
					}

					return
				}

				return
			}

			// Playlist allows another stream (Tuner limit not yet reached)
			// Create default values for the stream
			stream = ThisStream{}
			client = ThisClient{}

			streamID = createStreamID(playlist.Streams, getClientIP(r), r.UserAgent())

			client.Connection = 1
			stream.URL = streamingURL
			stream.ChannelName = channelName
			stream.Status = false
			stream.BackupChannel1 = backupStream1
			stream.BackupChannel2 = backupStream2
			stream.BackupChannel3 = backupStream3
			// Same as first-playlist creation: identity fields before
			// the entry is visible (M12/M14), generation for M13.
			stream.MD5 = getMD5(streamingURL)
			stream.Folder = playlist.Folder + stream.MD5 + string(os.PathSeparator)
			stream.PlaylistID = playlistID
			stream.PlaylistName = playlist.PlaylistName
			stream.Generation = nextStreamGeneration()
			streamGeneration = stream.Generation

			playlist.Streams[streamID] = stream
			playlist.Clients[streamID] = client

			Lock.Lock()
			if _, ok := BufferInformation.Load(playlistID); !ok {
				Lock.Unlock()
				if !retry() {
					httpStatusError(w, r, 503)
				}
				return
			}
			BufferInformation.Store(playlistID, playlist)
			Lock.Unlock()

		}

	}

	// Check whether the stream is already being played by another client
	if !playlist.Streams[streamID].Status && newStream {

		switch playlist.Buffer {
		case "ffmpeg", "vlc":
		default:
			// Unknown buffer mode: no process will ever set Status,
			// so waiting in Loop 1 only leaks the tuner slot
			// (mineurs buffer). Release it and refuse.
			killClientConnectionGen(streamID, playlistID, false, streamGeneration)
			httpStatusError(w, r, 503)
			return
		}

		// Verify under Lock that our incarnation is still the stored
		// entry before mutating or spawning anything: if it was
		// deleted under us, re-inserting it would resurrect a ghost
		// with generation 0 that no handler owns (M8/M13).
		Lock.Lock()
		stored, ok := BufferInformation.Load(playlistID)
		if !ok {
			Lock.Unlock()
			if !retry() {
				httpStatusError(w, r, 503)
			}
			return
		}
		playlist = stored.(Playlist)
		current, ok := playlist.Streams[streamID]
		if !ok || !generationMatches(current, streamGeneration) {
			Lock.Unlock()
			if !retry() {
				httpStatusError(w, r, 503)
			}
			return
		}

		stream = current
		stream.MD5 = getMD5(streamingURL)
		stream.Folder = playlist.Folder + stream.MD5 + string(os.PathSeparator)
		stream.PlaylistID = playlistID
		stream.PlaylistName = playlist.PlaylistName
		stream.BackupChannel1 = backupStream1
		stream.BackupChannel2 = backupStream2
		stream.BackupChannel3 = backupStream3
		playlist.Streams[streamID] = stream
		BufferInformation.Store(playlistID, playlist)

		// BufferClients must exist before thirdPartyBuffer runs
		// (M12): a fast ffmpeg failure used to see it absent, delete
		// the stream, and leave this handler spinning on an orphaned
		// counter. LoadOrStore preserves a count a restream already
		// seeded.
		BufferClients.LoadOrStore(playlistID+stream.MD5, ClientConnection{Connection: 1})
		go thirdPartyBuffer(streamID, playlistID, false, 0)
		Lock.Unlock()

		showInfo(fmt.Sprintf("Streaming Status 1:Playlist: %s - Tuner: %d / %d", playlist.PlaylistName, len(playlist.Streams), playlist.Tuner))

	}

	w.WriteHeader(200)

	for { //Loop 1: Wait until the first segment has been downloaded through the buffer

		if p, ok := BufferInformation.Load(playlistID); ok {

			var playlist = p.(Playlist)

			if stream, ok := playlist.Streams[streamID]; ok {

				if !generationMatches(stream, streamGeneration) {
					// Our incarnation is gone and the ID was reused;
					// leave the new stream alone (M13).
					return
				}

				if !stream.Status {

					// Loop 1 never checked the client context: a
					// client leaving during startup held the slot
					// until timeout (M9).
					select {
					case <-r.Context().Done():
						killClientConnectionGen(streamID, playlistID, false, streamGeneration)
						return
					default:
					}

					timeOut++

					time.Sleep(time.Duration(100) * time.Millisecond)

					if c, ok := BufferClients.Load(playlistID + stream.MD5); ok {

						var clients = c.(ClientConnection)

						// 20 s without a first segment when no backup
						// can take over, plus an absolute 120 s cap:
						// with backups the old condition disabled the
						// timeout entirely and Loop 1 could wait
						// forever (M9). Four attempts at the 20 s
						// ffmpeg startup timeout fit under the cap.
						noBackup := playlist.Streams[streamID].BackupChannel1 == nil && playlist.Streams[streamID].BackupChannel2 == nil && playlist.Streams[streamID].BackupChannel3 == nil
						if clients.Error != nil || (timeOut > 200 && noBackup) || timeOut > 1200 {
							killClientConnectionGen(streamID, playlistID, false, streamGeneration)
							return
						}

					} else {

						// BufferClients entry is gone while this handler is still
						// waiting for the first segment: the stream state is
						// desynchronized. Release the tuner slot instead of
						// spinning here forever.
						killClientConnectionGen(streamID, playlistID, false, streamGeneration)
						return

					}

					continue
				}

				var oldSegments []string

				for { // Loop 2: Temporary files are present, data can be sent to the client

					// If our incarnation was replaced (same streamID,
					// new generation), stop touching the shared
					// segment folder: sending or deleting its files
					// would corrupt the new stream (M13).
					if p, ok := BufferInformation.Load(playlistID); ok {
						if current, ok := p.(Playlist).Streams[streamID]; ok && !generationMatches(current, streamGeneration) {
							return
						}
					}

					// Monitor HTTP client connection

					ctx := r.Context()
					if ok {

						select {

						case <-ctx.Done():
							killClientConnectionGen(streamID, playlistID, false, streamGeneration)
							return

						default:
							if c, ok := BufferClients.Load(playlistID + stream.MD5); ok {

								var clients = c.(ClientConnection)
								if clients.Error != nil {
									ShowError(clients.Error, 0)
									killClientConnectionGen(streamID, playlistID, false, streamGeneration)
									return
								}

							} else {

								// BufferClients entry disappeared under a live
								// handler: release this client and its tuner
								// slot instead of leaking the stream entry.
								killClientConnectionGen(streamID, playlistID, false, streamGeneration)
								return

							}

						}

					}

					if _, err := bufferVFS.Stat(stream.Folder); fsIsNotExistErr(err) {
						killClientConnectionGen(streamID, playlistID, false, streamGeneration)
						return
					}

					var tmpFiles = getBufTmpFiles(&stream)
					//fmt.Println("Buffer Loop:", stream.Connection)

					for _, f := range tmpFiles {

						if _, err := bufferVFS.Stat(stream.Folder); fsIsNotExistErr(err) {
							killClientConnectionGen(streamID, playlistID, false, streamGeneration)
							return
						}

						oldSegments = append(oldSegments, f)
						if len(oldSegments) > 64 {
							// Bound the slice even when segments are
							// skipped (M15/M16); file deletion below
							// normally keeps it near 21.
							oldSegments = append(oldSegments[:0], oldSegments[len(oldSegments)-64:]...)
						}

						var fileName = stream.Folder + f

						file, err := bufferVFS.Open(fileName)
						if err != nil {
							// Segment already deleted by a faster client
							// sharing this folder (M16): skip to the next
							// segment instead of disconnecting this
							// client. The folder-gone case is handled by
							// the Stat check above.
							debug = fmt.Sprintf("Buffer Open skipped (%s)", fileName)
							showDebug(debug, 2)
							continue
						}

						// No defer in this loop (M15): defers accumulated
						// until the handler returned, one per segment for
						// the whole session. The segment is read fully
						// into memory, then closed before the write.
						buffer, err := io.ReadAll(file)
						file.Close()
						if err != nil {
							continue
						}

						debug = fmt.Sprintf("Buffer Status:Send to client (%s)", fileName)
						showDebug(debug, 2)

						if !streaming {
							w.Header().Set("Content-type", http.DetectContentType(buffer))
							w.Header().Set("Content-Length", "0")
							w.Header().Set("Connection", "close")
						}

						// Bound every write: a client that vanished without
						// closing the connection (TV off, half-open TCP)
						// must not block this handler forever, which would
						// leak the stream entry and its tuner slot.
						_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(30 * time.Second))

						if _, err := w.Write(buffer); err != nil {
							killClientConnectionGen(streamID, playlistID, false, streamGeneration)
							return
						}
						streaming = true

						var n = indexOfString(f, oldSegments)

						if n > 20 {

							var fileToRemove = stream.Folder + oldSegments[0]
							if err = bufferVFS.RemoveAll(getPlatformFile(fileToRemove)); err != nil {
								ShowError(err, 4007)
							}
							oldSegments = append(oldSegments[:0], oldSegments[0+1:]...)

						}

					}

					if len(tmpFiles) == 0 {
						time.Sleep(time.Duration(100) * time.Millisecond)
					}

				} // End Loop 2

			} else {

				// Stream not found
				showDebug("Streaming Status:Stream not found. Killing Connection", 3)
				killClientConnectionGen(streamID, playlistID, false, streamGeneration)
				showInfo(fmt.Sprintf("Streaming Status:Playlist: %s - Tuner: %d / %d", playlist.PlaylistName, len(playlist.Streams), playlist.Tuner))
				return

			}

		} else {

			// Playlist entry is gone while we wait for the first
			// segment. The old code had no branch here and spun at
			// 100% CPU without sleep or context check (M12).
			killClientConnectionGen(streamID, playlistID, false, streamGeneration)
			return

		} // End BufferInformation

	} // End Loop 1

}

func getBufTmpFiles(stream *ThisStream) (tmpFiles []string) {

	var tmpFolder = stream.Folder
	var fileIDs []float64

	if !safeBufferFolder(tmpFolder) {
		return
	}

	if _, err := bufferVFS.Stat(tmpFolder); !fsIsNotExistErr(err) {

		files, err := bufferVFS.ReadDir(getPlatformPath(tmpFolder))
		if err != nil {
			ShowError(err, 000)
			return
		}

		if len(files) > 2 {

			existing := make(map[string]bool, len(files))
			for _, file := range files {
				existing[file.Name()] = true

				var fileID = strings.Replace(file.Name(), ".ts", "", -1)
				var f, err = strconv.ParseFloat(fileID, 64)

				if err == nil {
					fileIDs = append(fileIDs, f)
				}

			}

			// Forget segments whose files are gone (M15): without
			// this, OldSegments grew for the whole session and was
			// scanned linearly for every file on every iteration.
			stream.OldSegments = pruneOldSegments(stream.OldSegments, existing)

			if len(fileIDs) == 0 {
				// Folder without any numeric segment: slicing
				// fileIDs[:len-1] panicked here (mineurs buffer).
				return
			}

			sort.Float64s(fileIDs)
			// Exclude the highest segment: it is still being written.
			fileIDs = fileIDs[:len(fileIDs)-1]

			for _, file := range fileIDs {

				var fileName = fmt.Sprintf("%d.ts", int64(file))

				if indexOfString(fileName, stream.OldSegments) == -1 {
					tmpFiles = append(tmpFiles, fileName)
					stream.OldSegments = append(stream.OldSegments, fileName)
				}

			}

		}

	}

	return
}

func killClientConnection(streamID int, playlistID string, force bool) {
	killClientConnectionGen(streamID, playlistID, force, 0)
}

// killClientConnectionGen releases one client of a stream. When gen is
// non-zero it must match the current incarnation: a stale handler whose
// stream was already removed (and whose ID may have been reused by a
// new stream) must not decrement or delete the new stream (M13).
func killClientConnectionGen(streamID int, playlistID string, force bool, gen uint64) {
	Lock.Lock()
	defer Lock.Unlock()

	p, ok := BufferInformation.Load(playlistID)
	if !ok {
		return
	}
	var playlist = p.(Playlist)

	stream, ok := playlist.Streams[streamID]
	if !ok || !generationMatches(stream, gen) {
		return
	}

	if force {
		BufferClients.Delete(playlistID + stream.MD5)
		delete(playlist.Streams, streamID)
		delete(playlist.Clients, streamID)
		removeBufferFolder(stream.Folder)
		if len(playlist.Streams) == 0 {
			BufferInformation.Delete(playlistID)
		} else {
			BufferInformation.Store(playlistID, playlist)
		}
		showInfo(fmt.Sprintf("Streaming Status: Playlist: %s - Tuner: %d / %d", playlist.PlaylistName, len(playlist.Streams), playlist.Tuner))
		return
	}

	client := playlist.Clients[streamID]

	c, hasClients := BufferClients.Load(playlistID + stream.MD5)
	if !hasClients {
		// The BufferClients entry is already gone, so nothing is
		// consuming this stream anymore. Remove the stream and
		// client entries and the segment folder so the tuner slot
		// and the memfs space are freed (M15) instead of leaking
		// until a restart.
		delete(playlist.Streams, streamID)
		delete(playlist.Clients, streamID)
		removeBufferFolder(stream.Folder)

		if len(playlist.Streams) == 0 {
			BufferInformation.Delete(playlistID)
		} else {
			BufferInformation.Store(playlistID, playlist)
		}

		showInfo(fmt.Sprintf("Streaming Status: Playlist: %s - Tuner: %d / %d", playlist.PlaylistName, len(playlist.Streams), playlist.Tuner))
		return
	}

	var clients = c.(ClientConnection)
	clients.Connection--
	client.Connection--

	// Ensure client connections cannot go below zero
	if client.Connection < 0 {
		client.Connection = 0
	}
	if clients.Connection < 0 {
		clients.Connection = 0
	}

	playlist.Clients[streamID] = client
	BufferClients.Store(playlistID+stream.MD5, clients)

	showInfo(fmt.Sprintf("Streaming Status: Channel: %s (Clients: %d)", stream.ChannelName, clients.Connection))

	if clients.Connection <= 0 {
		BufferClients.Delete(playlistID + stream.MD5)
		delete(playlist.Streams, streamID)
		delete(playlist.Clients, streamID)
		// Last client gone: free the segment folder in memfs (M15).
		// Previously only clientConnection removed it, and only on
		// paths where ffmpeg noticed first.
		removeBufferFolder(stream.Folder)

		if len(playlist.Streams) == 0 {
			BufferInformation.Delete(playlistID)
		} else {
			BufferInformation.Store(playlistID, playlist)
		}
	} else {
		BufferInformation.Store(playlistID, playlist)
	}

	if len(playlist.Streams) > 0 {
		showInfo(fmt.Sprintf("Streaming Status: Playlist: %s - Tuner: %d / %d", playlist.PlaylistName, len(playlist.Streams), playlist.Tuner))
	}
}

// clientConnection reports whether the stream incarnation described by
// stream still has clients. When it does not, it removes the stream
// entry and segment folder coherently. A generation mismatch means a
// newer incarnation owns the ID/folder: report false (stop the old
// ffmpeg) but delete nothing (M13).
func clientConnection(stream ThisStream) (status bool) {

	Lock.Lock()
	defer Lock.Unlock()

	// Find the current entry for this stream, if any.
	var currentPlaylist Playlist
	var currentStream ThisStream
	var havePlaylist, haveStream bool
	if p, ok := BufferInformation.Load(stream.PlaylistID); ok {
		currentPlaylist = p.(Playlist)
		havePlaylist = true
		for _, candidate := range currentPlaylist.Streams {
			if candidate.MD5 == stream.MD5 {
				currentStream = candidate
				haveStream = true
				break
			}
		}
	}

	if haveStream && !generationMatches(currentStream, stream.Generation) {
		return false
	}

	if c, ok := BufferClients.Load(stream.PlaylistID + stream.MD5); ok && c.(ClientConnection).Connection > 0 {
		return true
	}

	// No clients left for this incarnation (entry absent, or counter
	// already at zero with nobody left to delete it).
	BufferClients.Delete(stream.PlaylistID + stream.MD5)
	showDebug(fmt.Sprintf("Streaming Status:Remove temporary files (%s)", stream.Folder), 1)
	removeBufferFolder(stream.Folder)

	if havePlaylist && haveStream {
		for id, candidate := range currentPlaylist.Streams {
			if candidate.MD5 == stream.MD5 && generationMatches(candidate, stream.Generation) {
				delete(currentPlaylist.Streams, id)
				delete(currentPlaylist.Clients, id)
			}
		}
		if len(currentPlaylist.Streams) == 0 && len(currentPlaylist.Clients) == 0 {
			BufferInformation.Delete(stream.PlaylistID)
		} else if _, ok := BufferInformation.Load(stream.PlaylistID); ok {
			BufferInformation.Store(stream.PlaylistID, currentPlaylist)
		}
	}

	showInfo(fmt.Sprintf("Streaming Status:Channel: %s - No client is using this channel anymore. Streaming Server connection has ended", stream.ChannelName))

	return false
}

func parseM3U8(stream *ThisStream) (err error) {

	var debug string
	var noNewSegment = false
	var lastSegmentDuration float64
	var segment Segment
	var m3u8Segments []Segment
	var sequence int64

	stream.DynamicBandwidth = false

	debug = fmt.Sprintf(`M3U8 Playlist:`+"\n"+`%s`, stream.Body)
	showDebug(debug, 3)

	var getBandwidth = func(line string) int {

		var infos = strings.Split(line, ",")

		for _, info := range infos {

			if strings.Contains(info, "BANDWIDTH=") {

				var bandwidth = strings.Replace(info, "BANDWIDTH=", "", -1)
				n, err := strconv.Atoi(bandwidth)
				if err == nil {
					return n
				}

			}

		}

		return 0
	}

	var parseParameter = func(line string, segment *Segment) (err error) {

		line = strings.Trim(line, "\r\n")

		var parameters = []string{"#EXT-X-VERSION:", "#EXT-X-PLAYLIST-TYPE:", "#EXT-X-MEDIA-SEQUENCE:", "#EXT-X-STREAM-INF:", "#EXTINF:"}

		for _, parameter := range parameters {

			if strings.Contains(line, parameter) {

				var value = strings.Replace(line, parameter, "", -1)

				switch parameter {

				case "#EXT-X-VERSION:":
					version, err := strconv.Atoi(value)
					if err == nil {
						segment.Version = version
					}

				case "#EXT-X-PLAYLIST-TYPE:":
					segment.PlaylistType = value

				case "#EXT-X-MEDIA-SEQUENCE:":
					n, err := strconv.ParseInt(value, 10, 64)
					if err == nil {
						stream.Sequence = n
						sequence = n
					}

				case "#EXT-X-STREAM-INF:":
					segment.Info = true
					segment.StreamInf.Bandwidth = getBandwidth(value)

				case "#EXTINF:":
					var d = strings.Split(value, ",")
					if len(d) > 0 {

						value = strings.Replace(d[0], ",", "", -1)
						duration, err := strconv.ParseFloat(value, 64)
						if err == nil {
							segment.Duration = duration
						} else {
							ShowError(err, 1050)
							return err
						}

					}

				}

			}

		}

		return
	}

	var parseURL = func(line string, segment *Segment) {

		// Check if the address is a valid URL (http://... or /path/to/stream)
		_, err := url.ParseRequestURI(line)
		if err == nil {

			// Check if the domain is included in the address
			u, _ := url.Parse(line)

			if len(u.Host) == 0 {
				// Address does not contain the domain, redirect is added to the address
				segment.URL = stream.URLStreamingServer + line
			} else {
				// Domain included in the address
				segment.URL = line
			}

		} else {

			// Not a URL, but a file path (media/file-01.ts)
			var serverURLPath = strings.Replace(stream.M3U8URL, path.Base(stream.M3U8URL), line, -1)
			segment.URL = serverURLPath

		}
	}

	if strings.Contains(stream.Body, "#EXTM3U") {

		var lines = strings.Split(strings.Replace(stream.Body, "\r\n", "\n", -1), "\n")

		if !stream.DynamicBandwidth {
			stream.DynamicStream = make(map[int]DynamicStream)
		}

		// Parse parameters
		for i, line := range lines {

			_ = i

			if len(line) > 0 {

				if line[0:1] == "#" {

					err := parseParameter(line, &segment)
					if err != nil {
						return err
					}

					lastSegmentDuration = segment.Duration

				}

				// M3U8 contains multiple links to other M3U8 playlists (bandwidth options)
				if segment.Info && len(line) > 0 && line[0:1] != "#" {

					var dynamicStream DynamicStream

					segment.Duration = 0
					noNewSegment = false

					stream.DynamicBandwidth = true
					parseURL(line, &segment)

					dynamicStream.Bandwidth = segment.StreamInf.Bandwidth
					dynamicStream.URL = segment.URL

					stream.DynamicStream[dynamicStream.Bandwidth] = dynamicStream

				}

				// Segment with TS stream
				if segment.Duration > 0 && line[0:1] != "#" {

					parseURL(line, &segment)

					if len(segment.URL) > 0 {
						segment.Sequence = sequence
						m3u8Segments = append(m3u8Segments, segment)
						sequence++
					}

				}

			}

		}

	} else {

		err = errors.New(getErrMsg(4051))
		return
	}

	if len(m3u8Segments) > 0 {

		noNewSegment = true

		if !stream.Status {

			if len(m3u8Segments) >= 2 {
				m3u8Segments = m3u8Segments[0 : len(m3u8Segments)-1]
			}

		}

		for _, s := range m3u8Segments {

			segment = s

			if !stream.Status {

				noNewSegment = false
				stream.LastSequence = segment.Sequence

				// Stream is of type VOD. The first segment of the M3U8 playlist must be used.
				if strings.ToUpper(segment.PlaylistType) == "VOD" {
					break
				}

			} else {

				if segment.Sequence > stream.LastSequence {

					stream.LastSequence = segment.Sequence
					noNewSegment = false
					break

				}

			}

		}

	}

	if !noNewSegment {

		if stream.DynamicBandwidth {
			switchBandwidth(stream)
		} else {
			stream.Segment = append(stream.Segment, segment)
		}

	}

	if noNewSegment {

		var sleep = lastSegmentDuration * 0.5

		for i := 0.0; i < sleep*1000; i = i + 100 {

			_ = i
			time.Sleep(time.Duration(100) * time.Millisecond)

			if _, err := bufferVFS.Stat(stream.Folder); fsIsNotExistErr(err) {
				break
			}

		}

	}

	return
}

func switchBandwidth(stream *ThisStream) (err error) {

	var bandwidth []int
	var dynamicStream DynamicStream
	var segment Segment

	for key := range stream.DynamicStream {
		bandwidth = append(bandwidth, key)
	}

	sort.Ints(bandwidth)

	if len(bandwidth) > 0 {

		for i := range bandwidth {

			segment.StreamInf.Bandwidth = stream.DynamicStream[bandwidth[i]].Bandwidth

			dynamicStream = stream.DynamicStream[bandwidth[0]]

			if stream.NetworkBandwidth == 0 {

				dynamicStream = stream.DynamicStream[bandwidth[0]]
				break

			} else {

				if bandwidth[i] > stream.NetworkBandwidth {
					break
				}

				dynamicStream = stream.DynamicStream[bandwidth[i]]

			}

		}

	} else {

		err = errors.New("M3U8 does not contain streaming URLs")
		return

	}

	segment.URL = dynamicStream.URL
	segment.Duration = 0
	stream.Segment = append(stream.Segment, segment)

	return
}

// validateStreamURL is the allowlist gate for provider URLs handed to
// ffmpeg/vlc/ffprobe. Without it a playlist entry could use file://,
// concat:, tcp:// to internal hosts, or (VLC positional argument) a
// leading "--sout=..." parsed as an option. Only real streaming
// schemes with a host pass.
func validateStreamURL(raw string) error {

	raw = strings.Trim(raw, " \r\n\t")
	if len(raw) == 0 {
		return errors.New("empty stream URL")
	}
	if strings.HasPrefix(raw, "-") {
		return errors.New("stream URL must not start with '-'")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return errors.New("stream URL contains control characters")
		}
	}

	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid stream URL: %w", err)
	}

	switch strings.ToLower(u.Scheme) {
	case "http", "https", "rtsp", "rtmp", "rtmps", "udp", "rtp":
	default:
		return fmt.Errorf("stream URL scheme not allowed: %q", u.Scheme)
	}

	if len(u.Host) == 0 {
		return errors.New("stream URL has no host")
	}

	return nil
}

// Buffer with FFMPEG
func thirdPartyBuffer(streamID int, playlistID string, useBackup bool, backupNumber int) {

	p, ok := BufferInformation.Load(playlistID)
	if !ok {
		return
	}

	var playlist = p.(Playlist)
	var debug, path, options, bufferType string
	var tmpSegment = 1
	var bufferSize = Settings.BufferSize * 1024
	if bufferSize <= 0 {
		bufferSize = 1024 * 1024
	}
	stream, ok := playlist.Streams[streamID]
	if !ok || stream.MD5 == "" || !safeBufferFolder(stream.Folder) {
		// The stream entry is gone (or was never fully created).
		// The old code continued with a zero stream: tmpFolder == ""
		// turned the RemoveAll below into RemoveAll("./"), wiping
		// every stream's segments in the memfs (M10). Never touch
		// the filesystem for an entry we cannot identify.
		return
	}
	var fileSize = 0
	var streamStatus = make(chan bool)

	var tmpFolder = stream.Folder
	var url = stream.URL
	if useBackup {
		var backup *BackupStream
		switch backupNumber {
		case 1:
			backup = stream.BackupChannel1
		case 2:
			backup = stream.BackupChannel2
		case 3:
			backup = stream.BackupChannel3
		}
		if backup == nil {
			// No such backup: do not silently retry the primary URL
			// (M10). addErrorToStream only recurses to backups that
			// exist, so this is a defensive stop.
			return
		}
		url = backup.URL
		showHighlight(fmt.Sprintf("START OF BACKUP %d STREAM", backupNumber))
		showInfo(fmt.Sprintf("Backup Channel %d URL: %s", backupNumber, url))
	}

	stream.Status = false

	bufferType = strings.ToUpper(playlist.Buffer)

	switch playlist.Buffer {

	case "ffmpeg":

		if Settings.FFmpegForceHttp {
			url = strings.Replace(url, "https://", "http://", -1)
			showInfo("Forcing URL to HTTP for FFMPEG: " + url)
		}

		path = Settings.FFmpegPath
		options = Settings.FFmpegOptions

	case "vlc":
		path = Settings.VLCPath
		options = Settings.VLCOptions

	default:
		return
	}

	// addErrorToStream either starts the next existing backup or
	// publishes the error to the waiting handlers. It must be called
	// WITHOUT killing the client connection first (M10): the old code
	// killed first, which deleted the stream entry the backup
	// recursion then reloaded as a zero value, so backups never
	// started on early errors and the error was swallowed when no
	// backup existed, blocking handlers forever (M9).
	var addErrorToStream = func(err error) {
		if next := nextBackupNumber(stream, backupNumber); next > 0 {
			// Only start a backup if clients are still waiting and
			// this incarnation is still current.
			if clientConnection(stream) {
				thirdPartyBuffer(streamID, playlistID, true, next)
				return
			}
			return
		}

		// No backup will start: publish the error so Loop 1/Loop 2
		// release the client and the tuner slot (M9). Guard on the
		// generation so a stale ffmpeg cannot error-out a newer
		// incarnation reusing the ID/MD5 (M13).
		if p, ok := BufferInformation.Load(playlistID); ok {
			if current, ok := p.(Playlist).Streams[streamID]; ok && !generationMatches(current, stream.Generation) {
				return
			}
		}
		if c, ok := BufferClients.Load(playlistID + stream.MD5); ok {
			var clients = c.(ClientConnection)
			clients.Error = err
			BufferClients.Store(playlistID+stream.MD5, clients)
		} else {
			// Nobody is waiting anymore: clean up entry and folder
			// instead of leaking them (M9/M15).
			clientConnection(stream)
		}
	}

	// Allowlist gate before the URL reaches ffmpeg/vlc (M42). On
	// refusal, go through addErrorToStream like any start error:
	// next backup if one exists, otherwise publish the error.
	// No kill first (M10 semantics).
	if err := validateStreamURL(url); err != nil {
		ShowError(err, 0)
		addErrorToStream(err)
		return
	}

	if !useBackup {
		// Primary start: clear leftovers from a previous session in
		// this folder. A backup start must preserve the folder and
		// continue segment numbering above the existing maximum,
		// otherwise handlers filter the renumbered segments out as
		// already seen and the picture freezes (M10).
		removeBufferFolder(tmpFolder)
	}

	err := checkVFSFolder(tmpFolder, bufferVFS)
	if err != nil {
		ShowError(err, 0)
		addErrorToStream(err)
		return
	}

	if useBackup {
		if files, err := bufferVFS.ReadDir(getPlatformPath(tmpFolder)); err == nil {
			names := make([]string, 0, len(files))
			for _, file := range files {
				names = append(names, file.Name())
			}
			tmpSegment = maxSegmentNumber(names) + 1
		}
	}

	err = checkFile(path)
	if err != nil {
		ShowError(err, 0)
		addErrorToStream(err)
		return
	}

	showInfo(fmt.Sprintf("%s path:%s", bufferType, path))
	showInfo("Streaming URL:" + url)

	var tmpFile = fmt.Sprintf("%s%d.ts", tmpFolder, tmpSegment)

	f, err := bufferVFS.Create(tmpFile)
	if err != nil {
		// Check the error before touching f: on failure f can be nil
		// and f.Close() panicked in this goroutine, crashing the
		// process (mineurs buffer).
		ShowError(err, 0)
		addErrorToStream(err)
		return
	}
	f.Close()

	// Set User-Agent
	var args []string

	for i, a := range strings.Split(options, " ") {

		switch bufferType {
		case "FFMPEG":
			a = strings.Replace(a, "[URL]", url, -1)
			if i == 0 {
				if len(Settings.UserAgent) != 0 {
					args = []string{"-user_agent", Settings.UserAgent}
				}

				if playlist.HttpProxyIP != "" && playlist.HttpProxyPort != "" {
					args = append(args, "-http_proxy", fmt.Sprintf("http://%s:%s", playlist.HttpProxyIP, playlist.HttpProxyPort))
				}

				var headers string
				if len(playlist.HttpUserReferer) != 0 {
					headers += fmt.Sprintf("Referer: %s\r\n", playlist.HttpUserReferer)
				}
				if len(playlist.HttpUserOrigin) != 0 {
					headers += fmt.Sprintf("Origin: %s\r\n", playlist.HttpUserOrigin)
				}
				if headers != "" {
					args = append(args, "-headers", headers)
				}
			}

			args = append(args, a)

		case "VLC":
			if a == "[URL]" {
				a = strings.Replace(a, "[URL]", url, -1)
				args = append(args, a)

				if len(Settings.UserAgent) != 0 {
					args = append(args, fmt.Sprintf(":http-user-agent=%s", Settings.UserAgent))
				}

				if len(playlist.HttpUserReferer) != 0 {
					args = append(args, fmt.Sprintf(":http-referrer=%s", playlist.HttpUserReferer))
				}

				if playlist.HttpProxyIP != "" && playlist.HttpProxyPort != "" {
					args = append(args, fmt.Sprintf(":http-proxy=%s:%s", playlist.HttpProxyIP, playlist.HttpProxyPort))
				}

			} else {
				args = append(args, a)
			}

		}

	}

	var cmd = exec.Command(path, args...)
	// Set this explicitly to avoid issues with VLC
	cmd.Env = append(os.Environ(), "DISPLAY=:0")

	debug = fmt.Sprintf("BUFFER DEBUG: %s:%s %s", bufferType, path, args)
	showDebug(debug, 1)

	// Byte data from the process
	stdOut, err := cmd.StdoutPipe()
	if err != nil {
		ShowError(err, 0)
		addErrorToStream(err)
		return
	}

	// Log data from the process
	logOut, err := cmd.StderrPipe()
	if err != nil {
		ShowError(err, 0)
		addErrorToStream(err)
		return
	}

	showInfo(bufferType + ":Processing data")

	if err := cmd.Start(); err != nil {
		// The return value was ignored: a failed Start left
		// cmd.Process nil and the first Kill panicked (mineurs).
		ShowError(err, 0)
		addErrorToStream(err)
		return
	}

	killCmd := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}

	go func() {

		// Display log data from the process in debug mode 1.
		scanner := bufio.NewScanner(logOut)
		scanner.Split(bufio.ScanLines)
		// Default scanner limit is 64 KiB per line: a longer ffmpeg
		// log line killed the scanner, stderr filled up, ffmpeg
		// blocked writing it and stdout stalled (M11).
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)

		for scanner.Scan() {

			debug = fmt.Sprintf("%s log:%s", bufferType, strings.TrimSpace(scanner.Text()))

			select {
			case <-streamStatus:
				showDebug(debug, 1)
			default:
				showInfo(debug)
			}

			time.Sleep(time.Duration(10) * time.Millisecond)

		}

	}()

	f, err = bufferVFS.OpenFile(tmpFile, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		// Was panic(err): a panic in this goroutine crashes the
		// whole process (mineurs buffer).
		killCmd()
		_ = cmd.Wait()
		ShowError(err, 0)
		addErrorToStream(err)
		return
	}

	// Read ffmpeg stdout in a goroutine so the main loop can enforce
	// deadlines with select (M11). The old loop checked its timeout
	// and client presence before a blocking Read with no deadline: a
	// provider stall blocked it forever, holding a provider post
	// even after every client had left.
	type readResult struct {
		data []byte
		err  error
	}
	results := make(chan readResult, 1)
	done := make(chan struct{})
	doneClosed := false
	closeDone := func() {
		if !doneClosed {
			doneClosed = true
			close(done)
		}
	}
	defer closeDone()

	go func() {
		reader := bufio.NewReader(stdOut)
		buffer := make([]byte, 1024*4)
		for {
			n, err := reader.Read(buffer)
			var chunk []byte
			if n > 0 {
				chunk = make([]byte, n)
				copy(chunk, buffer[:n])
			}
			select {
			case results <- readResult{data: chunk, err: err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	started := time.Now()
	lastData := started
	rotated := false
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()

	for {

		select {

		case <-ticker.C:
			// No first segment within 20 s: same startup timeout as
			// before, now actually reachable while Read blocks.
			if !rotated && time.Since(started) >= 20*time.Second {
				killCmd()
				closeDone()
				_ = cmd.Wait()
				f.Close()
				err = errors.New("Timeout")
				ShowError(err, 4006)
				addErrorToStream(err)
				return
			}
			// Mid-stream stall: no bytes at all for 30 s means the
			// provider connection is dead weight holding a post
			// (M11). Fail over to backup / publish the error.
			if rotated && time.Since(lastData) >= 30*time.Second {
				killCmd()
				closeDone()
				_ = cmd.Wait()
				f.Close()
				err = errors.New(bufferType + " stall: no data for 30s")
				ShowError(err, 4006)
				addErrorToStream(err)
				return
			}
			if !clientConnection(stream) {
				killCmd()
				closeDone()
				f.Close()
				_ = cmd.Wait()
				return
			}

		case result := <-results:

			if len(result.data) > 0 {
				lastData = time.Now()

				if fileSize == 0 && !stream.Status {
					showInfo("Streaming Status:Receive data from " + bufferType)
				}

				fileSize = fileSize + len(result.data)

				if _, err := f.Write(result.data); err != nil {
					killCmd()
					closeDone()
					_ = cmd.Wait()
					f.Close()
					ShowError(err, 0)
					addErrorToStream(err)
					return
				}

				if fileSize >= bufferSize/2 {

					if !rotated {
						rotated = true
						close(streamStatus)
						showInfo(fmt.Sprintf("Streaming Status:Buffering data from %s", bufferType))
					}

					f.Close()
					tmpSegment++

					if !stream.Status {
						// Publish Status on the current entry only
						// if it is still this incarnation: storing
						// the captured playlist unconditionally
						// resurrected deleted streams/playlists as
						// tuner-consuming ghosts (M8/M13).
						Lock.Lock()
						current, ok := BufferInformation.Load(playlistID)
						if !ok {
							Lock.Unlock()
							killCmd()
							closeDone()
							_ = cmd.Wait()
							return
						}
						currentPlaylist := current.(Playlist)
						currentStream, ok := currentPlaylist.Streams[streamID]
						if !ok || !generationMatches(currentStream, stream.Generation) {
							Lock.Unlock()
							killCmd()
							closeDone()
							_ = cmd.Wait()
							return
						}
						stream.Status = true
						currentStream.Status = true
						currentPlaylist.Streams[streamID] = currentStream
						BufferInformation.Store(playlistID, currentPlaylist)
						Lock.Unlock()
					}

					tmpFile = fmt.Sprintf("%s%d.ts", tmpFolder, tmpSegment)

					fileSize = 0

					created, errCreate := bufferVFS.Create(tmpFile)
					if errCreate == nil && created != nil {
						created.Close()
					}
					var errOpen error
					f, errOpen = bufferVFS.OpenFile(tmpFile, os.O_APPEND|os.O_WRONLY, 0600)
					if errCreate != nil || errOpen != nil {
						killCmd()
						closeDone()
						_ = cmd.Wait()
						if f != nil {
							f.Close()
						}
						rotationErr := errCreate
						if rotationErr == nil {
							rotationErr = errOpen
						}
						ShowError(rotationErr, 0)
						addErrorToStream(rotationErr)
						return
					}

				}
			}

			if result.err != nil {
				// EOF or read error: ffmpeg ended. Fail over to a
				// backup or publish the error (M9/M10); previously
				// the error was swallowed when no backup started
				// and handlers blocked in Loop 2 forever.
				killCmd()
				closeDone()
				_ = cmd.Wait()
				f.Close()

				err = errors.New(bufferType + " error")
				addErrorToStream(err)
				ShowError(err, 1204)

				time.Sleep(time.Duration(500) * time.Millisecond)
				clientConnection(stream)

				return
			}

		}

	}

}

func getTuner(id, playlistType string) (tuner int) {

	var playListBuffer string
	systemMutex.Lock()
	playListInterface := Settings.Files.M3U[id]
	if playListInterface == nil {
		playListInterface = Settings.Files.HDHR[id]
	}
	if playListMap, ok := playListInterface.(map[string]interface{}); ok {
		if buffer, ok := playListMap["buffer"].(string); ok {
			playListBuffer = buffer
		} else {
			playListBuffer = "-"
		}
	}
	systemMutex.Unlock()

	switch playListBuffer {

	case "-":
		tuner = Settings.Tuner

	case "threadfin", "ffmpeg", "vlc":

		i, err := strconv.Atoi(getProviderParameter(id, playlistType, "tuner"))
		if err == nil {
			tuner = i
		} else {
			ShowError(err, 0)
			tuner = 1
		}

	default:
		// Playlist absent from Settings or unexpected buffer value:
		// tuner stayed 0, which the first stream bypassed and every
		// later check compared against nonsense (mineurs buffer).
		tuner = Settings.Tuner

	}

	return clampTuner(tuner)
}

func initBufferVFS() {
	bufferVFS = memfs.New()
}

func debugRequest(req *http.Request) {

	var debugLevel = 3

	if System.Flag.Debug < debugLevel {
		return
	}

	var debug string

	fmt.Println()
	debug = "Request:* * * * * * BEGIN HTTP(S) REQUEST * * * * * * "
	showDebug(debug, debugLevel)

	debug = fmt.Sprintf("Method:%s", req.Method)
	showDebug(debug, debugLevel)

	debug = fmt.Sprintf("Proto:%s", req.Proto)
	showDebug(debug, debugLevel)

	debug = fmt.Sprintf("URL:%s", req.URL)
	showDebug(debug, debugLevel)

	for name, headers := range req.Header {

		name = strings.ToLower(name)

		for _, h := range headers {
			debug = fmt.Sprintf("Header:%v: %v", name, h)
			showDebug(debug, debugLevel)
		}

	}

	debug = "Request:* * * * * * END HTTP(S) REQUEST * * * * * *"
	showDebug(debug, debugLevel)

	return
}

func debugResponse(resp *http.Response) {

	var debugLevel = 3

	if System.Flag.Debug < debugLevel {
		return
	}

	var debug string

	fmt.Println()

	debug = "Response:* * * * * * BEGIN RESPONSE * * * * * * "
	showDebug(debug, debugLevel)

	debug = fmt.Sprintf("Proto:%s", resp.Proto)
	showDebug(debug, debugLevel)

	debug = fmt.Sprintf("Status Code:%d", resp.StatusCode)
	showDebug(debug, debugLevel)

	debug = fmt.Sprintf("Status Text:%s", http.StatusText(resp.StatusCode))
	showDebug(debug, debugLevel)

	for key, value := range resp.Header {

		switch fmt.Sprintf("%T", value) {

		case "[]string":
			debug = fmt.Sprintf("Header:%v: %s", key, strings.Join(value, " "))

		default:
			debug = fmt.Sprintf("Header:%v: %v", key, value)
		}

		showDebug(debug, debugLevel)

	}

	debug = "Pesponse:* * * * * * END RESPONSE * * * * * * "
	showDebug(debug, debugLevel)

	return
}

func terminateProcessGracefully(cmd *exec.Cmd) {
	if cmd.Process != nil {
		// Send a SIGTERM to the process
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			// If an error occurred while trying to send the SIGTERM, you might resort to a SIGKILL.
			ShowError(err, 0)
			cmd.Process.Kill()
		}

		// Optionally, you can wait for the process to finish too
		cmd.Wait()
	}
}
