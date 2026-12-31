package main

import (
	"database/sql"
	"log"
	"strconv"
	"strings"
	"time"
)

// schemaVersion 2 stores modification times as Unix seconds, drops the
// file-name index, and builds the search index without token positions.
// schemaVersion 3 identifies volumes by filesystem instead of drive path.
const (
	compactSchemaVersion = 2
	schemaVersion        = 3
)

// copyChunk is the number of row ids copied per statement during an upgrade,
// so progress can be reported while a large catalogue is rewritten.
const copyChunk = 50000

// modifiedAsUnix converts a modified value from any catalogue version: older
// catalogues stored RFC 3339 text, newer ones store Unix seconds.
const modifiedAsUnix = `CASE WHEN typeof(modified)='integer' THEN modified ELSE COALESCE(unixepoch(modified), 0) END`

const filesTable = `CREATE TABLE IF NOT EXISTS files (
 id INTEGER PRIMARY KEY,
 volume_id INTEGER NOT NULL REFERENCES volumes(id) ON DELETE CASCADE,
 name TEXT NOT NULL,
 path TEXT NOT NULL,
 size INTEGER NOT NULL DEFAULT 0,
 modified INTEGER NOT NULL DEFAULT 0,
 extension TEXT NOT NULL DEFAULT ''
);
`

// compactSchema upgrades older catalogues in place and reports whether it did,
// so the caller can repack the container to return the freed space.
func compactSchema(db *sql.DB, report reportFunc) (bool, error) {
	if once, err := pathsStoredOnce(db); err != nil || once {
		return false, err
	}
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_folders_path;
CREATE INDEX IF NOT EXISTS idx_files_volume ON files(volume_id);
CREATE INDEX IF NOT EXISTS idx_files_volume_path ON files(volume_id,path);
CREATE INDEX IF NOT EXISTS idx_files_volume_extension ON files(volume_id,extension)`); err != nil {
		return false, err
	}
	if once, err := pathsStoredOnce(db); err != nil || once {
		return false, err
	}
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return false, err
	}
	if version >= compactSchemaVersion {
		reclaim(db)
		return false, nil
	}
	log.Print("Compacting the catalogue (one time only)...")
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DROP TRIGGER IF EXISTS files_ai;
DROP TRIGGER IF EXISTS files_ad;
DROP TRIGGER IF EXISTS files_au;
DROP TABLE IF EXISTS files_fts;
DROP INDEX IF EXISTS idx_files_name;
DROP INDEX IF EXISTS idx_files_volume;
ALTER TABLE files RENAME TO files_old;
` + filesTable); err != nil {
		return false, err
	}
	var lo, hi sql.NullInt64
	if err = tx.QueryRow(`SELECT MIN(id),MAX(id) FROM files_old`).Scan(&lo, &hi); err != nil {
		return false, err
	}
	if err = copyInChunks(tx, lo, hi, "Rewriting file records", report, 0, 60,
		`INSERT INTO files(id,volume_id,name,path,size,modified,extension)
 SELECT id,volume_id,name,path,size,`+modifiedAsUnix+`,extension FROM files_old WHERE id>=? AND id<?`); err != nil {
		return false, err
	}
	report("Rebuilding indexes", 60)
	if _, err = tx.Exec(`DROP TABLE files_old;
CREATE INDEX idx_files_volume ON files(volume_id);
CREATE INDEX IF NOT EXISTS idx_files_volume_path ON files(volume_id,path);
CREATE INDEX IF NOT EXISTS idx_files_volume_extension ON files(volume_id,extension);
` + ftsSchema); err != nil {
		return false, err
	}
	// Filling the external-content index row range by row range is equivalent
	// to its 'rebuild' command, but reports progress.
	if err = copyInChunks(tx, lo, hi, "Rebuilding search index", report, 70, 98,
		`INSERT INTO files_fts(rowid,path) SELECT id,path FROM files WHERE id>=? AND id<?`); err != nil {
		return false, err
	}
	if _, err = tx.Exec(`PRAGMA user_version=` + strconv.Itoa(compactSchemaVersion)); err != nil {
		return false, err
	}
	report("Saving", 99)
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// upgradeSearchTrigger replaces the search-index update trigger from earlier
// versions, which fired on every update. Rescans update size and date in
// place, and only a path change affects the search index.
func upgradeSearchTrigger(db *sql.DB) error {
	var sqlText string
	err := db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='trigger' AND name='files_au'`).Scan(&sqlText)
	if err == sql.ErrNoRows || (err == nil && (strings.Contains(sqlText, "UPDATE OF path") || strings.Contains(sqlText, "UPDATE OF dir_id"))) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = db.Exec(`DROP TRIGGER IF EXISTS files_au;` + ftsSchema)
	return err
}

// sortIndexes let a whole volume be listed by size or date one page at a
// time without sorting every file first. Name sorting is left out: folder
// listings are small, and an index on names would add the most size.
var sortIndexes = []struct{ name, columns string }{
	{"idx_files_volume_size", "volume_id,size"},
	{"idx_files_volume_modified", "volume_id,modified"},
}

func ensureSortIndexes(db *sql.DB, report reportFunc) error {
	for i, ix := range sortIndexes {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, ix.name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		log.Printf("Building sort index %s (one time only)...", ix.name)
		report("Building sort indexes", i*100/len(sortIndexes))
		if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS ` + ix.name + ` ON files(` + ix.columns + `)`); err != nil {
			return err
		}
	}
	return nil
}

// copyInChunks runs query for consecutive id ranges [start,end) covering
// lo..hi, reporting progress between percent from and to.
func copyInChunks(tx *sql.Tx, lo, hi sql.NullInt64, stage string, report reportFunc, from, to int, query string) error {
	if !lo.Valid {
		return nil
	}
	span := hi.Int64 - lo.Int64 + 1
	for start := lo.Int64; start <= hi.Int64; start += copyChunk {
		report(stage, from+int(int64(to-from)*(start-lo.Int64)/span))
		if _, err := tx.Exec(query, start, start+copyChunk); err != nil {
			return err
		}
	}
	return nil
}

// reclaim checkpoints the compressed container. Its allocator reuses freed blocks;
// a SQLite VACUUM would copy-on-write the entire container and can temporarily
// double its size, so it is intentionally not used here.
func reclaim(db *sql.DB) {
	var free, total int
	if db.QueryRow(`PRAGMA freelist_count`).Scan(&free) != nil || db.QueryRow(`PRAGMA page_count`).Scan(&total) != nil || free*10 <= total {
		return
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		log.Printf("Could not compact the database: %v", err)
	}
}

// tidyAfterScan merges the search index segments a scan leaves behind and
// refreshes planner statistics. The catalogue has a single connection, so the
// index is merged in small steps with pauses between them: browsing requests
// run in those gaps instead of waiting for one long 'optimize'.
func tidyAfterScan(db *sql.DB) {
	for step := 0; step < 2000; step++ {
		var before, after int64
		if db.QueryRow(`SELECT total_changes()`).Scan(&before) != nil {
			break
		}
		if _, err := db.Exec(`INSERT INTO files_fts(files_fts,rank) VALUES('merge',200)`); err != nil {
			log.Printf("Could not tidy the search index: %v", err)
			break
		}
		// FTS5 reports a merge that found nothing to do as fewer than two changes.
		if db.QueryRow(`SELECT total_changes()`).Scan(&after) != nil || after-before < 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := db.Exec(`PRAGMA optimize`); err != nil {
		log.Printf("Could not refresh query statistics: %v", err)
	}
}

// detail=column omits token positions, which makes the index much smaller.
// Search queries therefore never use multi-token phrases (see ftsQuery).
const ftsSchema = `
CREATE VIRTUAL TABLE IF NOT EXISTS files_fts USING fts5(path, content='files', content_rowid='id', tokenize='unicode61', detail=column);
CREATE TRIGGER IF NOT EXISTS files_ai AFTER INSERT ON files BEGIN
 INSERT INTO files_fts(rowid,path) VALUES(new.id,new.path);
END;
CREATE TRIGGER IF NOT EXISTS files_ad AFTER DELETE ON files BEGIN
 INSERT INTO files_fts(files_fts,rowid,path) VALUES('delete',old.id,old.path);
END;
CREATE TRIGGER IF NOT EXISTS files_au AFTER UPDATE OF path ON files BEGIN
 INSERT INTO files_fts(files_fts,rowid,path) VALUES('delete',old.id,old.path);
 INSERT INTO files_fts(rowid,path) VALUES(new.id,new.path);
END;
`
