package main

import (
	"database/sql"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// Folders ticked in the folder picker are saved per volume, relative to the
// scanned location and with forward slashes, so a rescan still skips them
// after the drive letter or mount point changes.

// pathKey makes paths comparable: Windows ignores case in file names.
func pathKey(p string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(p)
	}
	return p
}

// cleanRel normalises a relative folder path and rejects anything that is
// empty or points outside the scanned location.
func cleanRel(rel string) (string, bool) {
	rel = path.Clean(filepath.ToSlash(rel))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
		return "", false
	}
	return rel, true
}

func saveExclusions(db *sql.DB, id int64, rels []string, replace bool) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if replace {
		if _, err := tx.Exec(`DELETE FROM volume_exclusions WHERE volume_id=?`, id); err != nil {
			return err
		}
	}
	for _, rel := range rels {
		if c, ok := cleanRel(rel); ok {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO volume_exclusions(volume_id,rel_path) VALUES(?,?)`, id, c); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func loadExclusions(db *sql.DB, id int64) ([]string, error) {
	rows, err := db.Query(`SELECT rel_path FROM volume_exclusions WHERE volume_id=? ORDER BY rel_path`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, err
		}
		out = append(out, rel)
	}
	return out, rows.Err()
}
