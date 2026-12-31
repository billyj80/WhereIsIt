package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Conversion between the two catalogue layouts: a full path on every file, or
// each directory prefix stored once in dirs.

// toOnceSQL moves to the "paths stored once" layout. dirs has no foreign key on
// purpose: the delete trigger needs the prefix while a volume's files cascade.
const toOnceSQL = `
DROP TRIGGER IF EXISTS files_ai;
DROP TRIGGER IF EXISTS files_ad;
DROP TRIGGER IF EXISTS files_au;
DROP TABLE IF EXISTS files_fts;
ALTER TABLE files RENAME TO files_old;
CREATE TABLE dirs (id INTEGER PRIMARY KEY, volume_id INTEGER NOT NULL, prefix TEXT NOT NULL, UNIQUE(volume_id,prefix));
INSERT INTO dirs(volume_id,prefix) SELECT DISTINCT volume_id, substr(path,1,length(path)-length(name)) FROM files_old;
CREATE TABLE files (
 id INTEGER PRIMARY KEY,
 volume_id INTEGER NOT NULL REFERENCES volumes(id) ON DELETE CASCADE,
 dir_id INTEGER NOT NULL,
 name TEXT NOT NULL,
 size INTEGER NOT NULL DEFAULT 0,
 modified INTEGER NOT NULL DEFAULT 0,
 extension TEXT NOT NULL DEFAULT ''
);
INSERT INTO files SELECT o.id,o.volume_id,d.id,o.name,o.size,o.modified,o.extension
 FROM files_old o JOIN dirs d ON d.volume_id=o.volume_id AND d.prefix=substr(o.path,1,length(o.path)-length(o.name));
`

// onceFinishSQL runs after the copy has been checked against files_old.
const onceFinishSQL = `
DROP TABLE files_old;
CREATE INDEX idx_files_volume ON files(volume_id);
CREATE INDEX idx_files_dir ON files(dir_id,name);
CREATE INDEX idx_files_volume_extension ON files(volume_id,extension);
CREATE INDEX idx_files_volume_size ON files(volume_id,size);
CREATE INDEX idx_files_volume_modified ON files(volume_id,modified);
`

const onceSearchSQL = `
CREATE INDEX IF NOT EXISTS idx_files_volume ON files(volume_id);
CREATE VIEW IF NOT EXISTS files_content AS SELECT f.id AS id, d.prefix||f.name AS path FROM files f JOIN dirs d ON d.id=f.dir_id;
CREATE VIRTUAL TABLE IF NOT EXISTS files_fts USING fts5(path, content='files_content', content_rowid='id', tokenize='unicode61', detail=column);
CREATE VIEW IF NOT EXISTS files_full AS SELECT f.id,f.volume_id,f.name,d.prefix||f.name AS path,f.size,f.modified,f.extension,f.dir_id FROM files f JOIN dirs d ON d.id=f.dir_id;
CREATE TRIGGER IF NOT EXISTS files_ai AFTER INSERT ON files BEGIN
 INSERT INTO files_fts(rowid,path) VALUES(new.id,(SELECT prefix FROM dirs WHERE id=new.dir_id)||new.name);
END;
CREATE TRIGGER IF NOT EXISTS files_ad AFTER DELETE ON files BEGIN
 INSERT INTO files_fts(files_fts,rowid,path) VALUES('delete',old.id,(SELECT prefix FROM dirs WHERE id=old.dir_id)||old.name);
END;
CREATE TRIGGER IF NOT EXISTS files_au AFTER UPDATE OF dir_id,name ON files BEGIN
 INSERT INTO files_fts(files_fts,rowid,path) VALUES('delete',old.id,(SELECT prefix FROM dirs WHERE id=old.dir_id)||old.name);
 INSERT INTO files_fts(rowid,path) VALUES(new.id,(SELECT prefix FROM dirs WHERE id=new.dir_id)||new.name);
END;
`

// Full layout again: move aside, recreate with filesTable, then copy.
const fromOncePrepareSQL = `
DROP TRIGGER IF EXISTS files_ai;
DROP TRIGGER IF EXISTS files_ad;
DROP TRIGGER IF EXISTS files_au;
DROP TABLE IF EXISTS files_fts;
DROP VIEW files_content;
DROP VIEW files_full;
ALTER TABLE files RENAME TO files_old;
`

const fromOnceCopySQL = `
INSERT INTO files(id,volume_id,name,path,size,modified,extension)
 SELECT o.id,o.volume_id,o.name,d.prefix||o.name,o.size,o.modified,o.extension
 FROM files_old o JOIN dirs d ON d.id=o.dir_id;
`

const fromOnceFinishSQL = `
DROP TABLE files_old;
DROP TABLE dirs;
CREATE INDEX idx_files_volume ON files(volume_id);
CREATE INDEX idx_files_volume_path ON files(volume_id,path);
CREATE INDEX idx_files_volume_extension ON files(volume_id,extension);
CREATE INDEX idx_files_volume_size ON files(volume_id,size);
CREATE INDEX idx_files_volume_modified ON files(volume_id,modified);
`

// A path that does not end in its file name cannot be split without loss.
const unsplittableSQL = `SELECT count(*) FROM files WHERE name='' OR substr(path,-length(name))<>name`

const onceMismatchSQL = `SELECT (SELECT count(*) FROM files_old) - (SELECT count(*) FROM files o
 JOIN files_old x ON x.id=o.id JOIN dirs d ON d.id=o.dir_id WHERE d.prefix||o.name=x.path)`

const fullMismatchSQL = `SELECT (SELECT count(*) FROM files_old) - (SELECT count(*) FROM files)`

func pathsStoredOnce(db *sql.DB) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('files') WHERE name='dir_id'`).Scan(&n)
	return n > 0, err
}

// convertPaths switches layout in one transaction, so any failure or mismatch
// leaves the catalogue as it was.
func convertPaths(db *sql.DB, once bool, report reportFunc) error {
	current, err := pathsStoredOnce(db)
	if err != nil || current == once {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	zero := func(query, msg string) error {
		var n int64
		if err := tx.QueryRow(query).Scan(&n); err != nil {
			return err
		}
		if n != 0 {
			return errors.New(msg)
		}
		return nil
	}
	run := func(pct int, query string) error {
		report("Converting file paths", pct)
		_, err := tx.Exec(query)
		return err
	}
	const mismatch = "conversion check failed; catalogue left unchanged"
	if once {
		if err = zero(unsplittableSQL, "some paths do not end in their file name; catalogue left unchanged"); err != nil {
			return err
		}
		if err = run(10, toOnceSQL); err != nil {
			return err
		}
		if err = zero(onceMismatchSQL, mismatch); err != nil {
			return err
		}
		err = run(60, onceFinishSQL+onceSearchSQL+`INSERT INTO files_fts(files_fts) VALUES('rebuild');`)
	} else {
		if err = run(10, fromOncePrepareSQL+filesTable); err != nil {
			return err
		}
		if err = run(30, fromOnceCopySQL); err != nil {
			return err
		}
		if err = zero(fullMismatchSQL, mismatch); err != nil {
			return err
		}
		err = run(60, fromOnceFinishSQL+ftsSchema+`INSERT INTO files_fts(files_fts) VALUES('rebuild');`)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// layoutLock is read-held by every scan and write-held while the layout may
// change. A scan started during a conversion waits for it to finish.
var layoutLock sync.RWMutex

func (a *App) handlePathMode(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		var q struct {
			Once *bool `json:"once"`
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil || q.Once == nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if !layoutLock.TryLock() {
			http.Error(w, "Wait for the running scan or import to finish, then try again.", 409)
			return
		}
		defer layoutLock.Unlock()
		if err := a.changeLayout(r, *q.Once); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	default:
		http.Error(w, "method not allowed", 405)
		return
	}
	once, err := pathsStoredOnce(a.db)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	jsonOut(w, map[string]bool{"once": once})
}

// changeLayout saves a backup beside the catalogue, then converts.
func (a *App) changeLayout(r *http.Request, once bool) error {
	current, err := pathsStoredOnce(a.db)
	if err != nil || current == once {
		return err
	}
	report, done := trackJob(r)
	defer done()
	dir := filepath.Dir(a.dbPath)
	out, err := os.Create(filepath.Join(dir, "before-path-change-"+time.Now().Format("20060102-150405")+".db.gz"))
	if err != nil {
		return err
	}
	err = writeBackup(a.db, dir, out, report)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(out.Name())
		return fmt.Errorf("backup failed, nothing was changed: %w", err)
	}
	defer a.clearCountCache()
	return convertPaths(a.db, once, report)
}

// filesSource names what to read file rows, including path, from.
func filesSource(db *sql.DB) string {
	if once, _ := pathsStoredOnce(db); once {
		return "files_full"
	}
	return "files"
}
