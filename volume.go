package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// volumeIdentity names the filesystem a catalogue belongs to. Key is unique in
// the volumes table and never contains a drive letter for local Windows disks:
//
//	guid:<\\?\Volume{...}\>|<serial>|<folder>  fixed and removable disks
//	media:<serial>|<folder>                     CDs, DVDs and Blu-ray discs
//	path:<absolute path>                        network shares, Linux, Docker
//	legacy:<id>                                 catalogued before v1.3, not yet verified
type volumeIdentity struct {
	Key, GUID, Serial, Rel, Name string
}

type volumeRecord struct {
	ID                                  int64
	Label, Path, Key, GUID, Serial, Rel string
}

func pathVolumeKey(p string) string { return "path:" + p }
func isLegacyKey(k string) bool     { return strings.HasPrefix(k, "legacy:") }
func isPathKey(k string) bool       { return strings.HasPrefix(k, "path:") }

func volumesTableSQL(name string) string {
	return `CREATE TABLE IF NOT EXISTS ` + name + ` (
 id INTEGER PRIMARY KEY,
 label TEXT NOT NULL,
 path TEXT NOT NULL,
 volume_key TEXT NOT NULL UNIQUE,
 volume_guid TEXT NOT NULL DEFAULT '',
 volume_serial TEXT NOT NULL DEFAULT '',
 root_rel TEXT NOT NULL DEFAULT '',
 total_size INTEGER NOT NULL DEFAULT 0,
 file_count INTEGER NOT NULL DEFAULT 0,
 scanned_at TEXT NOT NULL DEFAULT '',
 order_index INTEGER NOT NULL DEFAULT 0,
 group_id INTEGER NOT NULL DEFAULT 0,
 icon TEXT NOT NULL DEFAULT 'hard-drive'
);
`
}

// legacyKeyExpr assigns identities to volumes catalogued by earlier versions.
// On Windows the stored drive letter proves nothing, so each entry stays
// unverified until its drive is checked. Elsewhere the path is the identity.
func legacyKeyExpr(table string) string {
	if identityByVolume {
		return `'legacy:'||` + table + `.id`
	}
	return `'path:'||` + table + `.path`
}

func tableHasColumn(q interface {
	QueryRow(string, ...any) *sql.Row
}, schema, table, column string) (bool, error) {
	var n int
	err := q.QueryRow(`SELECT count(*) FROM pragma_table_info(?,?) WHERE name=?`, table, schema, column).Scan(&n)
	return n > 0, err
}

// upgradeVolumeIdentity rebuilds the volumes table without the UNIQUE(path)
// restriction and with a unique volume identity. Every row, id, group, icon and
// ordering is copied unchanged, so folders and files keep their volume.
func upgradeVolumeIdentity(db *sql.DB, report reportFunc) (bool, error) {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return false, err
	}
	hasKey, err := tableHasColumn(db, "main", "volumes", "volume_key")
	if err != nil {
		return false, err
	}
	if version >= schemaVersion && hasKey {
		return false, nil
	}
	if hasKey {
		_, err := db.Exec(`PRAGMA user_version=` + strconv.Itoa(schemaVersion))
		return false, err
	}
	log.Print("Upgrading volume identity (one time only)...")
	ctx := context.Background()
	// Foreign keys are switched off for the table swap: with them on, dropping
	// the old volumes table would cascade and delete every file record. The
	// pragma is per connection and cannot change inside a transaction.
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return false, err
	}
	defer conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`)

	var before int64
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM volumes`).Scan(&before); err != nil {
		return false, err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	report("Creating the new volume table", 10)
	if _, err := tx.Exec(`DROP TABLE IF EXISTS volumes_v3;` + volumesTableSQL("volumes_v3")); err != nil {
		return false, err
	}
	report("Copying volume records", 30)
	if _, err := tx.Exec(`INSERT INTO volumes_v3(id,label,path,volume_key,total_size,file_count,scanned_at,order_index,group_id,icon)
 SELECT id,label,path,` + legacyKeyExpr("volumes") + `,total_size,file_count,scanned_at,order_index,group_id,icon FROM volumes`); err != nil {
		return false, err
	}
	var after int64
	if err := tx.QueryRow(`SELECT count(*) FROM volumes_v3`).Scan(&after); err != nil {
		return false, err
	}
	if after != before {
		return false, fmt.Errorf("volume copy verification failed: %d of %d records copied", after, before)
	}
	report("Replacing the drive-path restriction", 60)
	if _, err := tx.Exec(`DROP TABLE volumes;
ALTER TABLE volumes_v3 RENAME TO volumes;
CREATE INDEX IF NOT EXISTS idx_volumes_path ON volumes(path);
PRAGMA user_version=` + strconv.Itoa(schemaVersion)); err != nil {
		return false, err
	}
	report("Verifying catalogue links", 80)
	var orphans int64
	if err := tx.QueryRow(`SELECT count(*) FROM pragma_foreign_key_check`).Scan(&orphans); err != nil {
		return false, err
	}
	if orphans > 0 {
		// Pre-existing orphans are left as they were; the upgrade never deletes records.
		log.Printf("Volume upgrade: %d record(s) already referenced missing volumes before the upgrade", orphans)
	}
	report("Saving", 95)
	if err := tx.Commit(); err != nil {
		return false, err
	}
	log.Printf("Volume identity upgrade complete: %d volume(s) preserved", after)
	return true, nil
}

func loadVolumeRecord(db *sql.DB, id int64) (volumeRecord, error) {
	v := volumeRecord{ID: id}
	err := db.QueryRow(`SELECT label,path,volume_key,volume_guid,volume_serial,root_rel FROM volumes WHERE id=?`, id).
		Scan(&v.Label, &v.Path, &v.Key, &v.GUID, &v.Serial, &v.Rel)
	return v, err
}

func volumeIDForKey(db *sql.DB, key string) (int64, string, bool) {
	var id int64
	var label string
	if db.QueryRow(`SELECT id,label FROM volumes WHERE volume_key=?`, key).Scan(&id, &label) != nil {
		return 0, "", false
	}
	return id, label, true
}

func bindVolume(db *sql.DB, id int64, ident volumeIdentity, path string) error {
	_, err := db.Exec(`UPDATE volumes SET volume_key=?,volume_guid=?,volume_serial=?,root_rel=?,path=? WHERE id=?`,
		ident.Key, ident.GUID, ident.Serial, ident.Rel, path, id)
	return err
}

type catalogueMatch int

const (
	matchUnknown catalogueMatch = iota // nothing to compare: the volume has no files
	matchYes
	matchNo
)

// matchCatalogue checks whether the drive at candidate holds this volume by
// sampling catalogued files across the volume and comparing name and size.
// Drives change over time, so half of the sample is enough to accept it.
func matchCatalogue(db *sql.DB, v volumeRecord, candidate string) catalogueMatch {
	var lo, hi sql.NullInt64
	if db.QueryRow(`SELECT MIN(id),MAX(id) FROM files WHERE volume_id=?`, v.ID).Scan(&lo, &hi) != nil || !lo.Valid {
		return matchUnknown
	}
	const samples = 24
	root := strings.TrimRight(v.Path, `\/`)
	cand := strings.TrimRight(candidate, `\/`)
	seen := map[int64]bool{}
	checked, found := 0, 0
	for i := 0; i < samples; i++ {
		start := lo.Int64 + (hi.Int64-lo.Int64)*int64(i)/samples
		var id, size int64
		var p string
		if db.QueryRow(`SELECT id,path,size FROM `+filesSource(db)+` WHERE volume_id=? AND id>=? ORDER BY id LIMIT 1`, v.ID, start).Scan(&id, &p, &size) != nil || seen[id] {
			continue
		}
		seen[id] = true
		if len(p) < len(root) || !strings.EqualFold(p[:len(root)], root) {
			continue
		}
		checked++
		if info, err := os.Stat(cand + p[len(root):]); err == nil && info.Size() == size {
			found++
		}
	}
	switch {
	case checked == 0:
		return matchUnknown
	case found*2 >= checked:
		return matchYes
	}
	return matchNo
}

// bindLegacyVolumes verifies catalogues from earlier versions whose drive is
// connected at its old location, and records that drive's identity.
func bindLegacyVolumes(db *sql.DB, report reportFunc) {
	if !identityByVolume {
		return
	}
	rows, err := db.Query(`SELECT id FROM volumes WHERE volume_key LIKE 'legacy:%' ORDER BY id`)
	if err != nil {
		log.Printf("Could not list volumes to identify: %v", err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	bound := 0
	for i, id := range ids {
		v, err := loadVolumeRecord(db, id)
		if err != nil {
			continue
		}
		report("Checking "+v.Label, i*100/max(len(ids), 1))
		type check struct {
			ident volumeIdentity
			ok    bool
		}
		res, done := withTimeout(4*time.Second, func() check {
			if _, ok := existingDirPath(v.Path); !ok {
				return check{}
			}
			ident := identifyVolume(v.Path)
			return check{ident, isPathKey(ident.Key) || matchCatalogue(db, v, v.Path) == matchYes}
		})
		if !done {
			log.Printf("Drive for %q did not respond; it will be identified when rescanned", v.Label)
			continue
		}
		if !res.ok {
			continue
		}
		if _, _, taken := volumeIDForKey(db, res.ident.Key); taken {
			continue
		}
		if err := bindVolume(db, v.ID, res.ident, v.Path); err == nil {
			bound++
		}
	}
	if len(ids) > 0 {
		log.Printf("Identified %d of %d volume(s) from earlier versions; the rest are verified when next connected", bound, len(ids))
	}
}

func existingDirPath(p string) (string, bool) {
	if driveMissing(p) {
		return p, false
	}
	info, err := os.Stat(p)
	return p, err == nil && info.IsDir()
}

// withTimeout runs fn but stops waiting after d. Drive checks can block for a
// long time on sleeping disks, empty card readers and dead network mappings;
// the app must never wait on them to show the catalogue.
func withTimeout[T any](d time.Duration, fn func() T) (T, bool) {
	ch := make(chan T, 1)
	go func() { ch <- fn() }()
	select {
	case v := <-ch:
		return v, true
	case <-time.After(d):
		var zero T
		return zero, false
	}
}

type statusEntry struct {
	status, path string
	at           time.Time
}

var (
	statusCache    sync.Map // volume key + path -> statusEntry
	statusInflight sync.Map
)

const (
	statusFresh   = 20 * time.Second
	statusTimeout = 1500 * time.Millisecond
)

// cachedVolumeStatus answers within statusTimeout. A slow drive keeps being
// checked in the background and reports "checking" until the result is known.
func cachedVolumeStatus(v volumeRecord) (string, string) {
	k := v.Key + "\x00" + v.Path
	if e, ok := statusCache.Load(k); ok && time.Since(e.(statusEntry).at) < statusFresh {
		return e.(statusEntry).status, e.(statusEntry).path
	}
	if _, busy := statusInflight.LoadOrStore(k, true); !busy {
		e, done := withTimeout(statusTimeout, func() statusEntry {
			defer statusInflight.Delete(k)
			s, p := volumeStatus(v)
			e := statusEntry{s, p, time.Now()}
			statusCache.Store(k, e)
			return e
		})
		if done {
			return e.status, e.path
		}
	}
	if e, ok := statusCache.Load(k); ok {
		return e.(statusEntry).status, e.(statusEntry).path
	}
	return "checking", ""
}

func forgetVolumeStatus() { statusCache.Clear() }

func defaultVolumeLabel(p string, ident volumeIdentity) string {
	if ident.Rel == "" && ident.Name != "" {
		return ident.Name
	}
	label := filepath.Base(strings.TrimRight(p, string(os.PathSeparator)))
	if label == "" || label == "." {
		return p
	}
	return label
}

// resolveScanVolume returns the catalogue entry for the filesystem at p. The
// same drive under a new letter reuses its entry; a different drive under an
// old letter always gets a new one, even when both share a name.
func resolveScanVolume(db *sql.DB, p, label string) (int64, error) {
	ident := identifyVolume(p)
	label = strings.TrimSpace(label)
	if id, _, ok := volumeIDForKey(db, ident.Key); ok {
		if err := bindVolume(db, id, ident, p); err != nil {
			return 0, err
		}
		if label != "" {
			_, err := db.Exec(`UPDATE volumes SET label=? WHERE id=?`, label, id)
			return id, err
		}
		return id, nil
	}
	if identityByVolume && !isPathKey(ident.Key) {
		rows, err := db.Query(`SELECT id FROM volumes WHERE volume_key LIKE 'legacy:%' AND path=? COLLATE NOCASE`, p)
		if err != nil {
			return 0, err
		}
		var candidates []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				candidates = append(candidates, id)
			}
		}
		rows.Close()
		for _, id := range candidates {
			v, err := loadVolumeRecord(db, id)
			if err == nil && matchCatalogue(db, v, p) == matchYes {
				if err := bindVolume(db, id, ident, p); err != nil {
					return 0, err
				}
				if label != "" {
					_, err = db.Exec(`UPDATE volumes SET label=? WHERE id=?`, label, id)
				}
				return id, err
			}
		}
	}
	if label == "" {
		label = defaultVolumeLabel(p, ident)
	}
	res, err := db.Exec(`INSERT INTO volumes(label,path,volume_key,volume_guid,volume_serial,root_rel,order_index)
 VALUES(?,?,?,?,?,?,(SELECT COALESCE(MAX(order_index),-1)+1 FROM volumes))`,
		label, p, ident.Key, ident.GUID, ident.Serial, ident.Rel)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

type volumeError struct {
	Status   int    `json:"-"`
	Message  string `json:"error"`
	CanForce bool   `json:"canForce"`
}

func (e *volumeError) Error() string { return e.Message }

func notConnected(v volumeRecord, occupied string) *volumeError {
	if occupied != "" {
		return &volumeError{Status: http.StatusConflict, Message: fmt.Sprintf(
			"%q is not connected. %s now holds a different drive (%s), so the rescan was blocked to protect this volume's catalogue. Connect the original drive and try again.",
			v.Label, v.Path, occupied)}
	}
	return &volumeError{Status: http.StatusConflict, Message: fmt.Sprintf("%q is not connected. Connect the drive and try again.", v.Label)}
}

// rescanLocation finds where volume id is connected now, checking identity
// rather than the stored drive letter. force accepts an unverifiable legacy
// volume (one with no catalogued files to compare).
func rescanLocation(db *sql.DB, id int64, force bool) (string, *volumeError) {
	v, err := loadVolumeRecord(db, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &volumeError{Status: http.StatusNotFound, Message: "volume not found"}
	}
	if err != nil {
		return "", &volumeError{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	occupant := func() string {
		if _, ok := existingDirPath(v.Path); !ok {
			return ""
		}
		if otherID, label, ok := volumeIDForKey(db, identifyVolume(v.Path).Key); ok && otherID != v.ID {
			return fmt.Sprintf("catalogued as %q", label)
		}
		return "not catalogued"
	}
	if !isLegacyKey(v.Key) {
		cur, ok := locateVolume(volumeRecord{Key: v.Key, GUID: v.GUID, Serial: v.Serial, Rel: v.Rel, Path: v.Path})
		if ok {
			return cur, nil
		}
		// The identity at the last location is the proof that matters: if it
		// is this volume, it is connected even if the lookup above missed it.
		if _, present := existingDirPath(v.Path); present && identifyVolume(v.Path).Key == v.Key {
			return v.Path, nil
		}
		return "", notConnected(v, occupant())
	}
	// Catalogued before volume identity existed: only the old path is known.
	if _, ok := existingDirPath(v.Path); !ok {
		return "", notConnected(v, "")
	}
	ident := identifyVolume(v.Path)
	if otherID, label, ok := volumeIDForKey(db, ident.Key); ok && otherID != v.ID {
		return "", notConnected(v, fmt.Sprintf("catalogued as %q", label))
	}
	if !isPathKey(ident.Key) {
		switch matchCatalogue(db, v, v.Path) {
		case matchNo:
			return "", notConnected(v, "its files do not match this catalogue")
		case matchUnknown:
			if !force {
				return "", &volumeError{Status: http.StatusConflict, CanForce: true, Message: fmt.Sprintf(
					"%q was catalogued by an earlier version and has no files to compare, so WhereIsIt cannot confirm that the drive at %s is the same drive. Rescan it as this volume anyway?",
					v.Label, v.Path)}
			}
		}
	}
	if err := bindVolume(db, v.ID, ident, v.Path); err != nil {
		return "", &volumeError{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	return v.Path, nil
}

// rescanAt checks a location the user chose for rescanning volume id. A drive
// with the same identity is accepted directly. A drive that belongs to another
// catalogued volume is always refused. Anything else (a reformatted or cloned
// drive, a copied folder) needs confirmation, reporting how well its files
// match this catalogue, because the rescan replaces the existing records.
func rescanAt(db *sql.DB, id int64, path string, force bool) (string, *volumeError) {
	v, err := loadVolumeRecord(db, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", &volumeError{Status: http.StatusNotFound, Message: "volume not found"}
	}
	if err != nil {
		return "", &volumeError{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	p, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", &volumeError{Status: http.StatusBadRequest, Message: err.Error()}
	}
	if _, ok := existingDirPath(p); !ok {
		return "", &volumeError{Status: http.StatusBadRequest, Message: fmt.Sprintf("%s is not accessible. Check that the drive is connected and the folder exists.", p)}
	}
	ident := identifyVolume(p)
	if otherID, label, ok := volumeIDForKey(db, ident.Key); ok && otherID != v.ID {
		return "", &volumeError{Status: http.StatusConflict, Message: fmt.Sprintf(
			"%s is already catalogued as %q. Rescan that volume instead, or choose the location of %q.", p, label, v.Label)}
	}
	if ident.Key != v.Key && !force {
		match := matchCatalogue(db, v, p)
		// Earlier-version and path-identified volumes have no drive identity to
		// compare, so matching files are the proof.
		verifiedByFiles := match == matchYes && (isLegacyKey(v.Key) || isPathKey(v.Key))
		if !verifiedByFiles {
			reason := "WhereIsIt cannot confirm that it is the same drive."
			switch match {
			case matchYes:
				reason = "Its files match this catalogue, but its volume identity is different (for example, the drive was reformatted or cloned)."
			case matchNo:
				reason = "Its files do not match this catalogue."
			}
			return "", &volumeError{Status: http.StatusConflict, CanForce: true, Message: fmt.Sprintf(
				"%s does not look like the drive catalogued as %q. %s\n\nRescan it as %q anyway? The existing records for this volume will be replaced.",
				p, v.Label, reason, v.Label)}
		}
	}
	if err := bindVolume(db, v.ID, ident, p); err != nil {
		return "", &volumeError{Status: http.StatusInternalServerError, Message: err.Error()}
	}
	forgetVolumeStatus()
	return p, nil
}

// volumeStatus reports availability by identity: online, offline, or
// unverified (an earlier-version volume whose old path is present but unchecked).
func volumeStatus(v volumeRecord) (string, string) {
	if isLegacyKey(v.Key) {
		if _, ok := existingDirPath(v.Path); ok {
			return "unverified", v.Path
		}
		return "offline", ""
	}
	if cur, ok := locateVolume(v); ok {
		return "online", cur
	}
	return "offline", ""
}
