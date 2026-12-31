package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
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

	// Folders read at once. The default is low because a spinning disk can
	// get slower when asked for many at the same time.
	defaultWorkers = 2
	maxWorkers     = 32
)

func clampWorkers(n int) int {
	if n <= 0 {
		return defaultWorkers
	}
	return min(n, maxWorkers)
}

var pathSep = string(os.PathSeparator)

var errScanStopped = errors.New("scan stopped by the user")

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
	exclusions  map[string]bool // folder names skipped everywhere
	skipPaths   map[string]bool // folders ticked for this volume
	hadFiles    bool
	folders     map[string]bool // existing folder path -> seen in this scan
	failed      []string        // folders that could not be listed
	unvisited   map[string]bool // new folders that have not been listed yet
	dirs        []scannedDir
	newFolders  []pendingFolder
	pendingN    int
	total       int64
	added       int64
	updated     int64
	removed     int64
	folderCount int64
	readWait    time.Duration // time with nothing to do but wait for the disk
	saveTime    time.Duration // time writing to the catalogue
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
	layoutLock.RLock()
	defer layoutLock.RUnlock()
	run := &scanRun{a: a, s: s, root: s.Path, folders: map[string]bool{}, unvisited: map[string]bool{}}
	fail := func(err error) { a.updateScan(s, func() { s.Done = true; s.Message = err.Error() }) }
	if err := run.prepare(); err != nil {
		fail(err)
		return
	}
	began := time.Now()
	rootErr := run.walk(s.Path)
	stopped := errors.Is(rootErr, errScanStopped)
	if stopped {
		rootErr = nil
	}
	var dbErr error
	if rootErr == nil {
		dbErr = run.flush()
	}
	if stopped && dbErr == nil {
		// Keep everything checked so far. Nothing is swept, because the rest of
		// the drive has not been looked at.
		dbErr = run.dropUnvisited()
	}
	if !stopped && rootErr == nil && dbErr == nil {
		// Records are only removed after the whole drive was read, so a drive
		// that disconnects mid-scan never loses its catalogue.
		dbErr = run.sweep()
	}
	var fileCount, totalSize int64
	_ = a.db.QueryRow(`SELECT COUNT(*),COALESCE(SUM(size),0) FROM files WHERE volume_id=?`, s.VolumeID).Scan(&fileCount, &totalSize)
	switch {
	case rootErr != nil || dbErr != nil:
	case stopped:
		// scanned_at is left alone: it records the last complete scan.
		_, _ = a.db.Exec(`UPDATE volumes SET total_size=?,file_count=? WHERE id=?`, totalSize, fileCount, s.VolumeID)
	default:
		_, _ = a.db.Exec(`UPDATE volumes SET total_size=?,file_count=?,scanned_at=? WHERE id=?`, totalSize, fileCount, time.Now().Format(time.RFC3339), s.VolumeID)
		if err := recordSpace(a.db, s.VolumeID, s.Path); err != nil {
			log.Printf("Could not save drive space for %q: %v", s.Path, err)
		}
	}
	a.clearCountCache()
	took := time.Since(began).Round(100 * time.Millisecond)
	workers := clampWorkers(s.Workers)
	log.Printf("scan of %q: workers=%d folders=%d files=%d total=%s waiting-for-disk=%s saving=%s",
		s.Path, workers, run.folderCount, fileCount, took,
		run.readWait.Round(100*time.Millisecond), run.saveTime.Round(100*time.Millisecond))
	log.Printf("peak memory since start: %s (low-memory mode: %t)", peakMemory(), lowMemory.Load())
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
		case stopped:
			s.Message = fmt.Sprintf("Scan stopped by you: %d files in the catalogue for this volume. Rescan it to finish.", fileCount)
		case !changed:
			s.Message = "Scan complete: no changes"
		default:
			s.Message = fmt.Sprintf("Scan complete: %d added, %d changed, %d removed", run.added, run.updated, run.removed)
		}
		if rootErr == nil && dbErr == nil && !stopped {
			s.Message += fmt.Sprintf(" (%s, %d at once)", took, workers)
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
	rels, err := loadExclusions(db, id)
	if err != nil {
		return err
	}
	r.skipPaths = map[string]bool{}
	for _, rel := range rels {
		r.skipPaths[pathKey(filepath.Join(r.root, filepath.FromSlash(rel)))] = true
	}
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
		r.unvisited[path] = true
	}
	r.folders[path] = true
}

// listing is what a worker read from one folder. Workers only read the disk:
// all scan bookkeeping and database writes stay on the calling goroutine.
type listing struct {
	dir        string
	err        error
	files      []scannedFile
	subdirs    []string // full paths
	unreadable int64
	size       int64
}

func (r *scanRun) list(dir string) listing {
	l := listing{dir: dir}
	if r.stopping() {
		l.err = errScanStopped
		return l
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		l.err = err
		return l
	}
	for _, e := range entries {
		// A half-read folder is thrown away: comparing it with the catalogue
		// would delete the files that had not been reached yet.
		if r.stopping() {
			l.err = errScanStopped
			return l
		}
		p := filepath.Join(dir, e.Name())
		if e.IsDir() {
			// Both maps are only read once the scan has started.
			if !r.exclusions[strings.ToLower(e.Name())] && !r.skipPaths[pathKey(p)] {
				l.subdirs = append(l.subdirs, p)
			}
			continue
		}
		// Rules with a dot in them, such as desktop.ini, also skip files. A
		// plain name like "bin" or "sys" only skips folders.
		if name := strings.ToLower(e.Name()); strings.Contains(name, ".") && r.exclusions[name] {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			l.unreadable++
			l.files = append(l.files, scannedFile{path: p, unreadable: true})
			continue
		}
		l.files = append(l.files, scannedFile{path: p, name: e.Name(), size: info.Size(), mod: info.ModTime().Unix()})
		l.size += info.Size()
	}
	return l
}

// walk reads root and everything below it with several folders in flight. It
// returns an error only when the scan root itself cannot be read, which means
// the drive is not really there.
func (r *scanRun) walk(root string) error {
	workers := clampWorkers(r.s.Workers)
	jobs := make(chan string)
	// Room for every worker's result, so none is left blocked if the scan
	// ends early.
	results := make(chan listing, workers)
	defer close(jobs)
	for i := 0; i < workers; i++ {
		go func() {
			for dir := range jobs {
				results <- r.list(dir)
			}
		}()
	}
	queue := []string{root} // taken from the end, so the walk stays depth first
	busy := 0
	for len(queue) > 0 || busy > 0 {
		if r.stopping() {
			return errScanStopped
		}
		var send chan string
		var next string
		if len(queue) > 0 && busy < workers {
			send, next = jobs, queue[len(queue)-1]
		}
		waiting := time.Now()
		select {
		case send <- next:
			queue = queue[:len(queue)-1]
			busy++
		case l := <-results:
			r.readWait += time.Since(waiting)
			busy--
			subdirs, err := r.record(l)
			if err != nil {
				return err
			}
			for i := len(subdirs) - 1; i >= 0; i-- {
				queue = append(queue, subdirs[i])
			}
		}
	}
	return nil
}

// record adds one folder's listing to the scan and returns the subfolders
// still to be read.
func (r *scanRun) record(l listing) ([]string, error) {
	if errors.Is(l.err, errScanStopped) {
		return nil, errScanStopped
	}
	if l.err != nil {
		if l.dir == r.root {
			return nil, l.err
		}
		r.a.updateScan(r.s, func() { r.s.Errors++ })
		r.failed = append(r.failed, l.dir)
		r.dirs = append(r.dirs, scannedDir{path: l.dir})
		delete(r.unvisited, l.dir)
		return nil, r.maybeFlush()
	}
	parent := l.dir
	if r.isDriveRoot && filepath.Clean(l.dir) == filepath.Clean(r.root) {
		parent = ""
	}
	for _, p := range l.subdirs {
		r.markFolder(filepath.Base(p), p, parent)
	}
	r.total += l.size
	r.folderCount++
	n := int64(len(l.files))
	r.a.updateScan(r.s, func() {
		r.s.Visited += n
		r.s.Errors += l.unreadable
		r.s.Message = "Checking " + l.dir
	})
	r.dirs = append(r.dirs, scannedDir{path: l.dir, files: l.files, ok: true})
	delete(r.unvisited, l.dir)
	r.pendingN += len(l.files)
	return l.subdirs, r.maybeFlush()
}

func (r *scanRun) stopping() bool {
	r.a.mu.Lock()
	defer r.a.mu.Unlock()
	return r.s.Stopping
}

// dropUnvisited removes new folders that a stopped scan saw but never opened,
// so the tree does not show them as empty.
func (r *scanRun) dropUnvisited() error {
	tx, err := r.a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for p := range r.unvisited {
		if _, err := tx.Exec(`DELETE FROM folders WHERE volume_id=? AND path=?`, r.s.VolumeID, p); err != nil {
			return err
		}
	}
	return tx.Commit()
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
func storedChildren(tx *sql.Tx, volumeID int64, dir string, once bool) (map[string]storedFile, error) {
	prefix := childPrefix(dir)
	if once {
		rows, err := tx.Query(`SELECT f.id,d.prefix||f.name,f.size,f.modified FROM dirs d JOIN files f ON f.dir_id=d.id WHERE d.volume_id=? AND d.prefix=?`, volumeID, prefix)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]storedFile{}
		for rows.Next() {
			var f storedFile
			var p string
			if err := rows.Scan(&f.id, &p, &f.size, &f.mod); err != nil {
				return nil, err
			}
			out[p] = f
		}
		return out, rows.Err()
	}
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
	start := time.Now()
	defer func() { r.saveTime += time.Since(start) }()
	id := r.s.VolumeID
	once, err := pathsStoredOnce(r.a.db)
	if err != nil {
		return err
	}
	insert := `INSERT INTO files(volume_id,name,path,size,modified,extension) VALUES(?,?,?,?,?,?)`
	if once {
		insert = `INSERT INTO files(volume_id,name,dir_id,size,modified,extension) VALUES(?1,?2,(SELECT id FROM dirs WHERE volume_id=?1 AND prefix=?3),?4,?5,?6)`
	}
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
	ins, err := tx.Prepare(insert)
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
			if stored, err = storedChildren(tx, id, d.path, once); err != nil {
				return err
			}
		}
		for _, f := range d.files {
			old, exists := stored[f.path]
			delete(stored, f.path)
			switch {
			case f.unreadable:
			case !exists:
				location := f.path
				if once {
					location = f.path[:len(f.path)-len(f.name)]
					if _, err := tx.Exec(`INSERT OR IGNORE INTO dirs(volume_id,prefix) VALUES(?,?)`, id, location); err != nil {
						return err
					}
				}
				if _, err := ins.Exec(id, f.name, location, f.size, f.mod, strings.ToLower(filepath.Ext(f.name))); err != nil {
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
	once, err := pathsStoredOnce(r.a.db)
	if err != nil {
		return err
	}
	under := `path>=? AND path<?`
	if once {
		under = `dir_id IN (SELECT id FROM dirs WHERE prefix>=? AND prefix<?)`
	}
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
		res, err := tx.Exec(`DELETE FROM files WHERE volume_id=? AND `+under, id, prefix, rangeUpper(prefix))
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
	res, err := tx.Exec(`DELETE FROM files WHERE volume_id=? AND NOT (`+under+`)`, id, rootPrefix, rangeUpper(rootPrefix))
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	removed += n
	if once {
		if _, err := tx.Exec(`DELETE FROM dirs WHERE volume_id=? AND NOT EXISTS(SELECT 1 FROM files WHERE dir_id=dirs.id)`, id); err != nil {
			return err
		}
	}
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
