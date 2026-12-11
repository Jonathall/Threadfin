package src

import (
	"time"
)

// InitMaintenance : Wartungsprozess initialisieren
func InitMaintenance() (err error) {

	go maintenance()

	return
}

// dedupeSchedules removes duplicate HHMM entries, keeping order, so a
// duplicated schedule in the settings does not run the job twice (M40).
func dedupeSchedules(schedules []string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(schedules))
	for _, schedule := range schedules {
		if seen[schedule] {
			continue
		}
		seen[schedule] = true
		out = append(out, schedule)
	}
	return out
}

// scheduleDue reports whether the HHMM schedule is due at now: its time
// today has been reached, it has not run today yet, and it did not pass
// before the maintenance loop started. Unlike exact-minute sampling,
// a minute skipped by drift or by a running scan stays due and is
// caught up instead of being lost for 24h (M40).
func scheduleDue(now, loopStart time.Time, schedule, lastRunDate string) bool {
	t, err := time.Parse("1504", schedule)
	if err != nil {
		return false
	}
	dueAt := time.Date(now.Year(), now.Month(), now.Day(), t.Hour(), t.Minute(), 0, 0, now.Location())
	if now.Before(dueAt) {
		return false
	}
	if lastRunDate == now.Format("2006-01-02") {
		return false
	}
	// Schedules that passed before this process started are not caught
	// up: startup already refreshes provider data when configured.
	if dueAt.Before(loopStart.Add(-time.Minute)) {
		return false
	}
	return true
}

func maintenance() {

	loopStart := time.Now()
	lastRun := make(map[string]string)

	for {

		var t = time.Now()
		today := t.Format("2006-01-02")

		// Aktualisierung der Playlist und XMLTV Dateien
		for _, schedule := range dedupeSchedules(Settings.Update) {

			if !scheduleDue(t, loopStart, schedule, lastRun[schedule]) {
				continue
			}

			// A running scan defers the job to the next poll instead of
			// dropping it: lastRun is only set once the job starts (M40).
			systemMutex.Lock()
			scanInProgress := System.ScanInProgress != 0
			systemMutex.Unlock()
			if scanInProgress {
				continue
			}

			lastRun[schedule] = today
			showInfo("Update:" + schedule)

			// Backup erstellen
			err := ThreadfinAutoBackup()
			if err != nil {
				ShowError(err, 000)
			}

			// Playlist und XMLTV Dateien aktualisieren
			getProviderData("m3u", "")
			getProviderData("hdhr", "")

			if Settings.EpgSource == "XEPG" {
				getProviderData("xmltv", "")
			}

			// Datenbank für DVR erstellen
			err = buildDatabaseDVR()
			if err != nil {
				ShowError(err, 000)
			}

			// Purge the image cache only under the same claim the
			// caching goroutines take, so deletion and caching writes
			// can never overlap (M40).
			if !Settings.CacheImages && claimImageCaching() {
				removeChildItems(System.Folder.ImagesCache)
				releaseImageCaching()
			}

			// XEPG Dateien erstellen
			buildXEPG(true)
		}

		// Poll well inside a minute: exact-minute sampling after a
		// 60s sleep plus work drifted and could skip a minute (M40).
		time.Sleep(20 * time.Second)

	}
}
