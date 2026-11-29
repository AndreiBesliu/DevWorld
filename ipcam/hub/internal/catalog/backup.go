package catalog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// backupsKept is how many daily copies Backup keeps (§4.6).
const backupsKept = 7

// backupName matches the copies that Backup writes, and only those;
// backupTmp their temporary files.
var (
	backupName = regexp.MustCompile(`^catalog-[0-9]{8}\.db$`)
	backupTmp  = regexp.MustCompile(`^catalog-[0-9]{8}\.db\.tmp$`)
)

// Backup writes a consistent copy of the catalog to dir/catalog-YYYYMMDD.db,
// the date being now's in UTC, with VACUUM INTO, and then deletes all but
// the newest seven copies in dir. A second backup on the same day replaces
// that day's copy. It writes the copy under a temporary name and renames it,
// so a crash never leaves a half-written copy under a backup's name. It
// returns the copy's path, also with an error from the pruning that follows
// a written copy. Calls must not overlap.
func (db *DB) Backup(ctx context.Context, dir string, now time.Time) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("catalog: backup: %w", err)
	}
	path := filepath.Join(dir, "catalog-"+now.UTC().Format("20060102")+".db")
	tmp := path + ".tmp"
	// VACUUM INTO refuses an existing file: a crash's leftover goes first.
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("catalog: backup: %w", err)
	}
	if _, err := db.sql.ExecContext(ctx, "VACUUM INTO ?", tmp); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("catalog: backup to %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("catalog: backup: %w", err)
	}
	if err := pruneBackups(dir); err != nil {
		return path, err
	}
	return path, nil
}

// NewestBackup returns the time of the newest copy in dir, by its file's
// modification time, and whether there is one.
func NewestBackup(dir string) (time.Time, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, false
	}
	var newest time.Time
	for _, e := range entries {
		if !e.Type().IsRegular() || !backupName.MatchString(e.Name()) {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
	}
	return newest, !newest.IsZero()
}

// pruneBackups deletes all but the newest backupsKept copies in dir, and
// the temporary files that a crash left. The names sort by date. A copy has
// been written when it runs, so its error says only that old files stay.
func pruneBackups(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("catalog: list the backups: %w", err)
	}
	var names []string
	for _, e := range entries {
		switch {
		case !e.Type().IsRegular():
		case backupName.MatchString(e.Name()):
			names = append(names, e.Name())
		case backupTmp.MatchString(e.Name()):
			_ = os.Remove(filepath.Join(dir, e.Name())) // Backup is not running: the caller is it
		}
	}
	slices.Sort(names)
	for len(names) > backupsKept {
		if err := os.Remove(filepath.Join(dir, names[0])); err != nil {
			return fmt.Errorf("catalog: delete an old backup: %w", err)
		}
		names = names[1:]
	}
	return nil
}
