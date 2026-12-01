package main

import (
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// housekeeping runs forever: once per UTC day it snapshots the database into backupDir (keeping
// the newest keepBackups) and deletes request logs older than logDays. Checking hourly rather than
// sleeping until a fixed time means a restart never skips a day.
func housekeeping(db *sql.DB, backupDir string, keepBackups int, logDir, currentLog string, logDays int) {
	for {
		if backupDir != "" {
			if err := dailyBackup(db, backupDir, keepBackups); err != nil {
				log.Printf("backup: %v", err)
			}
		}
		if logDays > 0 {
			pruneLogs(logDir, currentLog, logDays)
		}
		time.Sleep(time.Hour)
	}
}

// dailyBackup writes academic-YYYY-MM-DD.db unless today's snapshot already exists. VACUUM INTO
// produces a consistent single-file copy (no -wal/-shm) while the server keeps running; it goes
// to a temporary name first so a half-written file never looks like a finished backup.
func dailyBackup(db *sql.DB, dir string, keep int) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	final := filepath.Join(dir, "academic-"+time.Now().UTC().Format("2006-01-02")+".db")
	if _, err := os.Stat(final); err == nil {
		return nil
	}
	tmp := final + ".tmp"
	os.Remove(tmp) // VACUUM INTO refuses to overwrite a leftover from an interrupted run
	if _, err := db.Exec("VACUUM INTO ?", tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		return err
	}
	log.Printf("backup: wrote %s", final)

	// Names sort by date, so everything before the newest `keep` is expired.
	old, _ := filepath.Glob(filepath.Join(dir, "academic-*.db"))
	sort.Strings(old)
	for len(old) > max(keep, 1) {
		if err := os.Remove(old[0]); err == nil {
			log.Printf("backup: removed %s", old[0])
		}
		old = old[1:]
	}
	return nil
}

// pruneLogs deletes request logs not modified in the last `days` days, never the one in use.
func pruneLogs(dir, current string, days int) {
	cutoff := time.Now().AddDate(0, 0, -days)
	paths, _ := filepath.Glob(filepath.Join(dir, "requests-*.jsonl"))
	for _, p := range paths {
		if strings.EqualFold(filepath.Clean(p), filepath.Clean(current)) {
			continue
		}
		if info, err := os.Stat(p); err == nil && info.ModTime().Before(cutoff) {
			if os.Remove(p) == nil {
				log.Printf("logs: removed %s", p)
			}
		}
	}
}
