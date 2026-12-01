package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Daily logs for an unattended bridge.
//
// When WHATSAPP_LOG_DIR is set (the launch agent sets it), everything the
// bridge prints goes to <dir>/bridge-YYYY-MM-DD.log, a new file each local
// day, and files older than WHATSAPP_LOG_DAYS days are deleted. Unset, output
// stays on the terminal exactly as before.
//
// The logs contain message text (handleMessage prints every body), which is
// why they are created 0600 inside the store and why retention is built in:
// an always-on bridge would otherwise accumulate months of message history in
// a plain-text file next to the database.

const defaultLogDays = 30

var logFilePattern = regexp.MustCompile(`^bridge-(\d{4}-\d{2}-\d{2})\.log$`)

func logFileName(day time.Time) string {
	return "bridge-" + day.Format("2006-01-02") + ".log"
}

// pruneLogs deletes daily logs dated more than keep days before now. It goes
// by the date in the name, not the modification time, so a file touched late
// is still removed on schedule. Anything not named like a daily log is left
// alone.
func pruneLogs(dir string, now time.Time, keep int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	cutoff := today.AddDate(0, 0, -keep)
	for _, e := range entries {
		m := logFilePattern.FindStringSubmatch(e.Name())
		if m == nil || e.IsDir() {
			continue
		}
		day, err := time.ParseInLocation("2006-01-02", m[1], now.Location())
		if err != nil {
			continue
		}
		if day.Before(cutoff) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

type dailyLog struct {
	dir  string
	keep int
	day  string
	file *os.File
	// redirect is redirectOutput; tests substitute it so they don't
	// capture the test runner's own output.
	redirect func(*os.File) error
}

// rotate points the process's output at today's file if the day has changed
// since the last call. Cheap enough to call every minute, which is how
// midnight is caught: a timer set for midnight would fire late on a laptop
// that slept through it.
func (d *dailyLog) rotate(now time.Time) error {
	day := now.Format("2006-01-02")
	if day == d.day {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(d.dir, logFileName(now)), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := d.redirect(f); err != nil {
		f.Close()
		return err
	}
	if d.file != nil {
		d.file.Close()
	}
	d.file, d.day = f, day
	if err := pruneLogs(d.dir, now, d.keep); err != nil {
		fmt.Printf("Could not delete old logs in %s: %v\n", d.dir, err)
	}
	return nil
}

// startDailyLog redirects output if WHATSAPP_LOG_DIR is set, and keeps
// switching files as days pass. Returns without doing anything otherwise.
func startDailyLog() error {
	dir := os.Getenv("WHATSAPP_LOG_DIR")
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	d := &dailyLog{dir: dir, keep: envIntOr("WHATSAPP_LOG_DAYS", defaultLogDays), redirect: redirectOutput}
	if d.keep < 1 {
		d.keep = defaultLogDays
	}
	if err := d.rotate(time.Now()); err != nil {
		return err
	}
	go func() {
		for range time.Tick(time.Minute) {
			if err := d.rotate(time.Now()); err != nil {
				fmt.Printf("Could not start a new daily log: %v\n", err)
			}
		}
	}()
	return nil
}
