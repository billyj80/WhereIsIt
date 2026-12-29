package main

import (
	"database/sql"
	"log"
)

// schemaVersion 2 stores modification times as Unix seconds, drops the
// file-name index, and builds the search index without token positions.
const schemaVersion = 2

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
func compactSchema(db *sql.DB) (bool, error) {
	if _, err := db.Exec(`DROP INDEX IF EXISTS idx_folders_path;
CREATE INDEX IF NOT EXISTS idx_files_volume ON files(volume_id);
CREATE INDEX IF NOT EXISTS idx_files_volume_path ON files(volume_id,path);
CREATE INDEX IF NOT EXISTS idx_files_volume_extension ON files(volume_id,extension)`); err != nil {
		return false, err
	}
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return false, err
	}
	if version >= schemaVersion {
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
` + filesTable + `
INSERT INTO files(id,volume_id,name,path,size,modified,extension)
 SELECT id,volume_id,name,path,size,` + modifiedAsUnix + `,extension FROM files_old;
DROP TABLE files_old;
CREATE INDEX idx_files_volume ON files(volume_id);
CREATE INDEX IF NOT EXISTS idx_files_volume_path ON files(volume_id,path);
CREATE INDEX IF NOT EXISTS idx_files_volume_extension ON files(volume_id,extension);
` + ftsSchema + `
INSERT INTO files_fts(files_fts) VALUES('rebuild');
PRAGMA user_version=2;`); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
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
CREATE TRIGGER IF NOT EXISTS files_au AFTER UPDATE ON files BEGIN
 INSERT INTO files_fts(files_fts,rowid,path) VALUES('delete',old.id,old.path);
 INSERT INTO files_fts(rowid,path) VALUES(new.id,new.path);
END;
`
