package main

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// A rescan compares the drive with the catalogue instead of rebuilding it.
// Unchanged files are left alone, so neither the file table nor the search
// index is rewritten. Changed files get their size and date updated in place
// (the search index only covers the path, so it is not touched). Only new,
// renamed and removed files reach the search index.
//
// Disk reads happen outside any transaction. Results are written in short
// batches, so browsing stays responsive while a large drive is checked.

const (
	flushFiles = 2000
	flushDirs  = 256
)

var pathSep = string(os.PathSeparator)

type scannedFile struct {
	path       string
	name       string
	size, mod  int64
	unreadable bool // listed but could not be read: keep the existing record
}

type scannedDir struct {
	path  string
	files []scannedFile
	ok    bool // false when the folder could not be listed: keep its records
}

type pendingFolder struct{ name, path, parent string }

type storedFile struct{ id, size, mod int64 }

type scanRun struct {
	a           *App
	s           *ScanState
	root        string
	isDriveRoot bool
	exclusions  map[string]bool
	hadFiles    bool
	folders     map[string]bool // existing folder path -> seen in this scan
	failed      []string        // folders that could not be listed
	dirs        []scannedDir
	newFolders  []pendingFolder
	pendingN    int
	total       int64
	added       int64
	updated     int64
	removed     int64
}

// rangeUpper returns the smallest string greater than every string that
// starts with prefix, for indexed range queries.
func rangeUpper(prefix string) string {
	return prefix[:len(prefix)-1] + string(prefix[len(prefix)-1]+1)
}

func childPrefix(dir string) string {
	return strings.TrimRight(dir, `/\`) + pathSep
}

func (a *App) scanDirectory(s *ScanState) {
	run := &scanRun{a: a, s: s, root: s.Path, folders: map[string]bool{}}
	fail := func(err error) { a.updateScan(s, func() { s.Done = true; s.Message = err.Error() }) }
	if err := run.prepare(); err != nil {
		fail(err)
		return
	}
	rootErr := run.walk(s.Path)
	var dbErr error
	if rootErr == nil {
		dbErr = run.flush()
	}
	if rootErr == nil && dbErr == nil {
		// Records are only removed after the whole drive was read, so a drive
		// that disconnects mid-scan never loses its catalogue.
		dbErr = run.sweep()
	}
	var fileCount, totalSize int64
	_ = a.db.QueryRow(`SELECT COUNT(*),COALESCE(SUM(size),0) FROM files WHERE volume_id=?`, s.VolumeID).Scan(&fileCount, &totalSize)
	if rootErr == nil && dbErr == nil {
		_, _ = a.db.Exec(`UPDATE volumes SET total_size=?,file_count=?,scanned_at=? WHERE id=?`, totalSize, fileCount, time.Now().Format(time.RFC3339), s.VolumeID)
	}
	a.clearCountCache()
	changed := run.added+run.updated+run.removed > 0
	if changed {
		reclaim(a.db)
	}
	a.updateScan(s, func() {
		s.Done = true
		s.Added, s.Updated, s.Removed = run.added, run.updated, run.removed
		switch {
		case rootErr != nil:
			s.Errors++
			s.Message = fmt.Sprintf("Scan stopped: %v. The catalogue was not changed beyond the files already checked.", rootErr)
		case dbErr != nil:
			s.Errors++
			s.Message = "Scan stopped: " + dbErr.Error()
		case !changed:
			s.Message = "Scan complete: no changes"
		default:
			s.Message = fmt.Sprintf("Scan complete: %d added, %d changed, %d removed", run.added, run.updated, run.removed)
		}
	})
	if changed {
		tidyAfterScan(a.db)
	}
}

func (r *scanRun) prepare() error {
	db, id := r.a.db, r.s.VolumeID
	rows, err := db.Query(`SELECT pattern FROM scan_exclusions WHERE enabled=1`)
	if err != nil {
		return err
	}
	r.exclusions = map[string]bool{}
	for rows.Next() {
		var p string
		if rows.Scan(&p) == nil {
			r.exclusions[strings.ToLower(p)] = true
		}
	}
	rows.Close()
	frows, err := db.Query(`SELECT path FROM folders WHERE volume_id=?`, id)
	if err != nil {
		return err
	}
	for frows.Next() {
		var p string
		if frows.Scan(&p) == nil {
			r.folders[p] = false
		}
	}
	frows.Close()
	var one int
	r.hadFiles = db.QueryRow(`SELECT 1 FROM files WHERE volume_id=? LIMIT 1`, id).Scan(&one) == nil

	// A drive root (for example F:\) is the volume itself, not a folder inside
	// it: its immediate directories are stored at the top level.
	vn := filepath.VolumeName(r.root)
	r.isDriveRoot = runtime.GOOS == "windows" && vn != "" &&
		filepath.Clean(r.root) == filepath.Clean(vn+pathSep)
	if !r.isDriveRoot {
		name := filepath.Base(filepath.Clean(r.root))
		if name == "." || name == pathSep || name == "" {
			name = r.root
		}
		r.markFolder(name, r.root, "")
	}
	return nil
}

func (r *scanRun) markFolder(name, path, parent string) {
	if _, ok := r.folders[path]; !ok {
		r.newFolders = append(r.newFolders, pendingFolder{name, path, parent})
	}
	r.folders[path] = true
}

// walk lists dir and its subfolders. It returns an error only when the scan
// root itself cannot be read, which means the drive is not really there.
func (r *scanRun) walk(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if dir == r.root {
			return err
		}
		r.a.updateScan(r.s, func() { r.s.Errors++ })
		r.failed = append(r.failed, dir)
		r.dirs = append(r.dirs, scannedDir{path: dir})
		return r.maybeFlush()
	}
	sd := scannedDir{path: dir, ok: true}
	var subdirs []string
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if e.IsDir() {
			if r.exclusions[strings.ToLower(e.Name())] {
				continue
			}
			parent := dir
			if r.isDriveRoot && filepath.Clean(dir) == filepath.Clean(r.root) {
				parent = ""
			}
			r.markFolder(e.Name(), p, parent)
			subdirs = append(subdirs, p)
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			r.a.updateScan(r.s, func() { r.s.Errors++ })
			sd.files = append(sd.files, scannedFile{path: p, unreadable: true})
			continue
		}
		sd.files = append(sd.files, scannedFile{path: p, name: e.Name(), size: info.Size(), mod: info.ModTime().Unix()})
		r.total += info.Size()
	}
	n := int64(len(sd.files))
	r.a.updateScan(r.s, func() { r.s.Visited += n; r.s.Message = "Checking " + dir })
	r.dirs = append(r.dirs, sd)
	r.pendingN += len(sd.files)
	if err := r.maybeFlush(); err != nil {
		return err
	}
	for _, sub := range subdirs {
		if err := r.walk(sub); err != nil {
			return err
		}
	}
	return nil
}

func (r *scanRun) maybeFlush() error {
	if r.pendingN >= flushFiles || len(r.dirs) >= flushDirs {
		return r.flush()
	}
	return nil
}

// storedChildren returns the catalogued files directly inside dir. The path
// index is read in order and each subfolder's range is skipped in one step,
// so a folder's deep contents are never read just to list its own files.
func storedChildren(tx *sql.Tx, volumeID int64, dir string) (map[string]storedFile, error) {
	prefix := childPrefix(dir)
	upper := rangeUpper(prefix)
	out := map[string]storedFile{}
	from := prefix
	const page = 1000
	for {
		rows, err := tx.Query(`SELECT id,path,size,modified FROM files WHERE volume_id=? AND path>=? AND path<? ORDER BY path LIMIT ?`, volumeID, from, upper, page)
		if err != nil {
			return nil, err
		}
		n, next, jumped := 0, "", false
		for rows.Next() {
			var f storedFile
			var p string
			if err := rows.Scan(&f.id, &p, &f.size, &f.mod); err != nil {
				rows.Close()
				return nil, err
			}
			n++
			rest := p[len(prefix):]
			if i := strings.Index(rest, pathSep); i >= 0 {
				next, jumped = rangeUpper(prefix+rest[:i+1]), true
				break
			}
			out[p] = f
			next = p + "\x00"
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if n == 0 || (!jumped && n < page) {
			return out, nil
		}
		from = next
	}
}

func (r *scanRun) flush() error {
	if len(r.dirs) == 0 && len(r.newFolders) == 0 {
		return nil
	}
	id := r.s.VolumeID
	tx, err := r.a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, f := range r.newFolders {
		if _, err := tx.Exec(`INSERT INTO folders(volume_id,name,path,parent_path) VALUES(?,?,?,?)`, id, f.name, f.path, f.parent); err != nil {
			return err
		}
	}
	ins, err := tx.Prepare(`INSERT INTO files(volume_id,name,path,size,modified,extension) VALUES(?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	upd, err := tx.Prepare(`UPDATE files SET size=?,modified=? WHERE id=?`)
	if err != nil {
		return err
	}
	defer upd.Close()
	del, err := tx.Prepare(`DELETE FROM files WHERE id=?`)
	if err != nil {
		return err
	}
	defer del.Close()
	var added, updated, removed int64
	for _, d := range r.dirs {
		if !d.ok {
			continue
		}
		stored := map[string]storedFile{}
		if r.hadFiles {
			if stored, err = storedChildren(tx, id, d.path); err != nil {
				return err
			}
		}
		for _, f := range d.files {
			old, exists := stored[f.path]
			delete(stored, f.path)
			switch {
			case f.unreadable:
			case !exists:
				if _, err := ins.Exec(id, f.name, f.path, f.size, f.mod, strings.ToLower(filepath.Ext(f.name))); err != nil {
					return err
				}
				added++
			case old.size != f.size || old.mod != f.mod:
				if _, err := upd.Exec(f.size, f.mod, old.id); err != nil {
					return err
				}
				updated++
			}
		}
		for _, gone := range stored {
			if _, err := del.Exec(gone.id); err != nil {
				return err
			}
			removed++
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	r.added += added
	r.updated += updated
	r.removed += removed
	r.a.updateScan(r.s, func() { r.s.Added, r.s.Updated, r.s.Removed = r.added, r.updated, r.removed })
	r.dirs, r.newFolders, r.pendingN = r.dirs[:0], r.newFolders[:0], 0
	return nil
}

// sweep removes folders that no longer exist (with everything under them) and
// records from outside the scanned location, for example after the volume
// was rescanned from a different folder or drive letter.
func (r *scanRun) sweep() error {
	var gone []string
	for p, seen := range r.folders {
		if !seen && !r.underFailed(p) {
			gone = append(gone, p)
		}
	}
	sort.Strings(gone)
	tx, err := r.a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id := r.s.VolumeID
	last := ""
	var removed int64
	for _, p := range gone {
		if last != "" && strings.HasPrefix(p, last) {
			continue
		}
		prefix := childPrefix(p)
		last = prefix
		res, err := tx.Exec(`DELETE FROM files WHERE volume_id=? AND path>=? AND path<?`, id, prefix, rangeUpper(prefix))
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		removed += n
		if _, err := tx.Exec(`DELETE FROM folders WHERE volume_id=? AND (path=? OR (path>=? AND path<?))`, id, p, prefix, rangeUpper(prefix)); err != nil {
			return err
		}
	}
	rootPrefix := childPrefix(r.root)
	res, err := tx.Exec(`DELETE FROM files WHERE volume_id=? AND NOT (path>=? AND path<?)`, id, rootPrefix, rangeUpper(rootPrefix))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	removed += n
	if err := tx.Commit(); err != nil {
		return err
	}
	r.removed += removed
	return nil
}

func (r *scanRun) underFailed(p string) bool {
	for _, f := range r.failed {
		if strings.HasPrefix(p, childPrefix(f)) {
			return true
		}
	}
	return false
}
