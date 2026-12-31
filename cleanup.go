package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gosqlite.org/vfs/vault"
)

func checkCatalogue(db *sql.DB) error {
	var result string
	if err := db.QueryRow(`PRAGMA quick_check(1)`).Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return errors.New("database check failed: " + result)
	}
	if _, err := db.Exec(`INSERT INTO files_fts(files_fts) VALUES('integrity-check')`); err != nil {
		return fmt.Errorf("search index check failed: %w", err)
	}
	return nil
}

// removeExcluded applies the scan rules to records already catalogued.
func removeExcluded(db *sql.DB) (int64, error) {
	once, err := pathsStoredOnce(db)
	if err != nil {
		return 0, err
	}
	names := map[string]bool{}
	rows, err := db.Query(`SELECT pattern FROM scan_exclusions WHERE enabled=1`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var p string
		if rows.Scan(&p) == nil {
			names[strings.ToLower(p)] = true
		}
	}
	rows.Close()
	skip := map[int64]map[string]bool{}
	rows, err = db.Query(`SELECT e.volume_id,v.path,e.rel_path FROM volume_exclusions e JOIN volumes v ON v.id=e.volume_id`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id int64
		var root, rel string
		if rows.Scan(&id, &root, &rel) == nil {
			if skip[id] == nil {
				skip[id] = map[string]bool{}
			}
			skip[id][pathKey(filepath.Join(root, filepath.FromSlash(rel)))] = true
		}
	}
	rows.Close()
	type folder struct {
		id   int64
		path string
	}
	var gone []folder
	rows, err = db.Query(`SELECT f.volume_id,f.name,f.path,v.path FROM folders f JOIN volumes v ON v.id=f.volume_id`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id int64
		var name, p, root string
		if rows.Scan(&id, &name, &p, &root) == nil && filepath.Clean(p) != filepath.Clean(root) &&
			(names[strings.ToLower(name)] || skip[id][pathKey(p)]) {
			gone = append(gone, folder{id, p})
		}
	}
	rows.Close()
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var removed int64
	del := func(query string, args ...any) error {
		res, err := tx.Exec(query, args...)
		if err == nil {
			n, _ := res.RowsAffected()
			removed += n
		}
		return err
	}
	under := `path>=? AND path<?`
	if once {
		under = `dir_id IN (SELECT id FROM dirs WHERE prefix>=? AND prefix<?)`
	}
	for _, f := range gone {
		prefix := childPrefix(f.path)
		if err := del(`DELETE FROM files WHERE volume_id=? AND `+under, f.id, prefix, rangeUpper(prefix)); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM folders WHERE volume_id=? AND (path=? OR (path>=? AND path<?))`, f.id, f.path, prefix, rangeUpper(prefix)); err != nil {
			return 0, err
		}
	}
	// As when scanning, only rules containing a dot also apply to files.
	for name := range names {
		if strings.Contains(name, ".") {
			if err := del(`DELETE FROM files WHERE name=? COLLATE NOCASE`, name); err != nil {
				return 0, err
			}
		}
	}
	if once {
		if _, err := tx.Exec(`DELETE FROM dirs WHERE NOT EXISTS(SELECT 1 FROM files WHERE dir_id=dirs.id)`); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(`UPDATE volumes SET file_count=(SELECT count(*) FROM files WHERE volume_id=volumes.id), total_size=(SELECT COALESCE(SUM(size),0) FROM files WHERE volume_id=volumes.id)`); err != nil {
		return 0, err
	}
	return removed, tx.Commit()
}

func saveBackup(db *sql.DB, name string, report reportFunc) error {
	out, err := os.Create(name)
	if err != nil {
		return err
	}
	err = writeBackup(db, filepath.Dir(name), out, report)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(name)
	}
	return err
}

func (a *App) handleCleanup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	if !layoutLock.TryLock() {
		http.Error(w, "Wait for the running scan or import to finish, then try again.", 409)
		return
	}
	defer layoutLock.Unlock()
	report, done := trackJob(r)
	defer done()
	var removed int64
	err := checkCatalogue(a.db)
	if err == nil {
		err = saveBackup(a.db, filepath.Join(filepath.Dir(a.dbPath), "before-cleanup-"+time.Now().Format("20060102-150405")+".db.gz"), report)
	}
	if err == nil {
		removed, err = removeExcluded(a.db)
		a.clearCountCache()
	}
	if err == nil {
		err = checkCatalogue(a.db)
	}
	var reclaimed int64
	if err == nil {
		reclaimed, err = shrinkOpenCatalogue(a.db, a.dbPath)
	}
	if err == nil {
		err = checkCatalogue(a.db)
	}
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	jsonOut(w, map[string]int64{"removed": removed, "reclaimed": reclaimed})
}

// shrinkOpenCatalogue returns unused space to the disk using the container's
// own reclaim. Holding the only connection keeps other queries out meanwhile.
func shrinkOpenCatalogue(db *sql.DB, dbPath string) (int64, error) {
	conn, err := db.Conn(context.Background())
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	// Fold the -wal into the catalogue first, then empty it.
	var busy, frames, moved int
	if err := conn.QueryRowContext(context.Background(), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &moved); err != nil {
		return 0, err
	}
	if busy != 0 {
		return 0, errors.New("the catalogue is busy; try again")
	}
	return vault.CompactLogicalOnline(dbPath)
}
