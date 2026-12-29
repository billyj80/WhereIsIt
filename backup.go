package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"

	sqlite "gosqlite.org"
)

// Largest database accepted after unpacking a compressed backup.
const maxUnpackedBackup = 8 << 30

// writeBackup writes a gzipped, plain-SQLite snapshot of the catalogue to dst.
// It uses SQLite's online backup API rather than VACUUM INTO: the online backup
// API reads through the live Vault VFS and writes ordinary SQLite pages to the
// destination database. This avoids confusing a Vault container with a SQLite
// database file and gives the export a transactionally consistent snapshot.
func writeBackup(db *sql.DB, dir string, dst io.Writer, report reportFunc) error {
	tmpDir, err := os.MkdirTemp(dir, "whereisit-export-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	snapshot := filepath.Join(tmpDir, "backup.db")
	report("Copying database", -1)
	if err := copyDatabaseToPlainSQLite(db, snapshot); err != nil {
		return fmt.Errorf("create plain SQLite snapshot: %w", err)
	}

	report("Preparing backup", -1)
	if err := stripIndexes(snapshot); err != nil {
		return err
	}
	f, err := os.Open(snapshot)
	if err != nil {
		return err
	}
	defer f.Close() // runs before RemoveAll, which Windows requires
	info, err := f.Stat()
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(dst)
	if _, err := io.Copy(zw, &progressReader{r: f, total: info.Size(), stage: "Compressing", report: report}); err != nil {
		_ = zw.Close()
		return err
	}
	return zw.Close()
}

// copyDatabaseToPlainSQLite uses the SQLite online backup API to copy the
// live database into a new ordinary SQLite file. The source may be backed by
// Vault's compressed VFS; the destination is deliberately opened without it.
func copyDatabaseToPlainSQLite(srcDB *sql.DB, dstPath string) error {
	ctx := context.Background()
	srcConn, err := srcDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get source connection: %w", err)
	}
	defer srcConn.Close()

	dstDB, err := sql.Open("sqlite", dstPath)
	if err != nil {
		return fmt.Errorf("open snapshot database: %w", err)
	}
	defer dstDB.Close()
	dstDB.SetMaxOpenConns(1)
	dstConn, err := dstDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get snapshot connection: %w", err)
	}
	defer dstConn.Close()

	// Keep both driver connections inside their Raw callbacks. database/sql
	// only guarantees the underlying driver connection's lifetime there.
	if err := srcConn.Raw(func(srcDriverConn any) error {
		src, ok := srcDriverConn.(*sqlite.Conn)
		if !ok {
			return fmt.Errorf("source connection is not a gosqlite connection: %T", srcDriverConn)
		}
		return dstConn.Raw(func(dstDriverConn any) error {
			dst, ok := dstDriverConn.(*sqlite.Conn)
			if !ok {
				return fmt.Errorf("snapshot connection is not a gosqlite connection: %T", dstDriverConn)
			}
			bk, err := dst.Backup("main", src, "main")
			if err != nil {
				return fmt.Errorf("start SQLite online backup: %w", err)
			}
			for {
				done, stepErr := bk.Step(256)
				if stepErr != nil {
					_ = bk.Finish()
					return fmt.Errorf("copy SQLite pages: %w", stepErr)
				}
				if !done {
					break
				}
			}
			if err := bk.Finish(); err != nil {
				return fmt.Errorf("finish SQLite online backup: %w", err)
			}
			return nil
		})
	}); err != nil {
		return fmt.Errorf("write plain SQLite snapshot: %w", err)
	}
	return nil
}

func stripIndexes(path string) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`DROP TRIGGER IF EXISTS files_ai;
DROP TRIGGER IF EXISTS files_ad;
DROP TRIGGER IF EXISTS files_au;
DROP TABLE IF EXISTS files_fts;
DROP INDEX IF EXISTS idx_files_name;
DROP INDEX IF EXISTS idx_files_volume;
DROP INDEX IF EXISTS idx_folders_volume_parent;
VACUUM`); err != nil {
		return err
	}
	return db.Close()
}

// unpackBackup copies a plain or gzipped database backup to dst.
func unpackBackup(dst io.Writer, src io.Reader, limit int64) error {
	br := bufio.NewReader(src)
	var r io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		defer zr.Close()
		r = zr
	}
	n, err := io.Copy(dst, io.LimitReader(r, limit+1))
	if err != nil {
		return fmt.Errorf("the backup file is damaged: %w", err)
	}
	if n > limit {
		return fmt.Errorf("the unpacked backup is too large")
	}
	return nil
}
