package main

import (
	"database/sql"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs/vault"
)

//go:embed web/index.html
var webFiles embed.FS

var appLogBuffer = &safeLogBuffer{}

type safeLogBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *safeLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > 1024*1024 {
		b.data = append([]byte(nil), b.data[len(b.data)-1024*1024:]...)
	}
	return len(p), nil
}
func (b *safeLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(append([]byte(nil), b.data...))
}

type App struct {
	dbPath     string
	db         *sql.DB
	mu         sync.Mutex
	scans      map[int64]*ScanState
	countMu    sync.RWMutex
	countCache map[string]countCacheEntry
}

type countCacheEntry struct {
	total   int
	expires time.Time
}

type ScanState struct {
	VolumeID int64     `json:"volumeId"`
	Path     string    `json:"path"`
	Visited  int64     `json:"visited"`
	Added    int64     `json:"added"`
	Updated  int64     `json:"updated"`
	Removed  int64     `json:"removed"`
	Errors   int64     `json:"errors"`
	Done     bool      `json:"done"`
	Message  string    `json:"message"`
	Started  time.Time `json:"started"`
	Stopping bool      `json:"stopping"` // the user asked to stop this scan
	Workers  int       `json:"workers"`  // folders read at once
}

type Volume struct {
	ID         int64  `json:"id"`
	Label      string `json:"label"`
	Path       string `json:"path"`
	TotalSize  int64  `json:"totalSize"`
	FileCount  int64  `json:"fileCount"`
	ScannedAt  string `json:"scannedAt"`
	OrderIndex int    `json:"orderIndex"`
	GroupID    int64  `json:"groupId"`
	Icon       string `json:"icon"`
	// Recorded at the last complete scan; nil if it was not recorded.
	FreeBytes     *int64 `json:"freeBytes"`
	CapacityBytes *int64 `json:"capacityBytes"`
	// Status is online, offline or unverified, decided by volume identity
	// rather than by whatever drive currently uses the stored letter.
	Status      string `json:"status"`
	CurrentPath string `json:"currentPath"`
	Identity    string `json:"identity"`
}

type FileRow struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Volume   string `json:"volume"`
	VolumeID int64  `json:"volumeId"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func main() {
	defaultDB := "./data/catalog.db"
	defaultPort := "8080"
	if runtime.GOOS == "windows" {
		defaultDB = "./data/catalog.db"
		defaultPort = "8081"
	}
	port := flag.String("port", envOr("PORT", defaultPort), "HTTP listen port")
	dbPath := flag.String("db", envOr("DB_PATH", defaultDB), "SQLite database path")
	autoOpenDefault := false
	autoOpen := flag.Bool("auto-open", envOr("AUTO_OPEN", strconv.FormatBool(autoOpenDefault)) == "true", "open the default browser")
	flag.BoolVar(&lowMemoryDefault, "low-memory", envOr("LOW_MEMORY", "false") == "true", "use less memory, at some cost in speed")
	flag.Parse()

	log.SetOutput(io.MultiWriter(appLogBuffer, os.Stdout))
	if err := os.MkdirAll(filepath.Dir(*dbPath), 0755); err != nil {
		fatal(err)
	}
	auth, err := newAuth(*dbPath)
	if err != nil {
		fatal(err)
	}
	// The server starts before the catalogue is opened so the window can show
	// upgrade progress; the gate serves only that page until it is ready.
	gate := &startupGate{}
	go func() {
		defer func() {
			if p := recover(); p != nil {
				failStartup(fmt.Errorf("unexpected error while opening the catalogue: %v", p))
			}
		}()
		compressedDB, err := prepareCatalogue(*dbPath)
		if err != nil {
			failStartup(err)
			return
		}
		if err := loadMemoryMode(compressedDB.DB); err != nil {
			log.Printf("Could not apply low-memory mode: %v", err)
		}
		app := &App{db: compressedDB.DB, dbPath: *dbPath, scans: make(map[int64]*ScanState)}
		gate.app.Store(app.routes())
	}()
	addr := ":" + *port
	if auth.noPassword {
		addr = "127.0.0.1:" + *port
	}
	server := &http.Server{Addr: addr, Handler: logging(auth.protect(gate)), ReadHeaderTimeout: 10 * time.Second}
	log.Printf("WhereIsIt listening on http://localhost:%s (database: %s)", *port, *dbPath)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		fatal(fmt.Errorf("port %s is not available (is WhereIsIt already running?): %w", *port, err))
	}
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			log.Printf("Server error: %v", err)
		}
	}()
	if runtime.GOOS == "windows" {
		if err := runDesktopWindow("http://127.0.0.1:" + *port); err != nil {
			log.Printf("Desktop window error: %v", err)
			openBrowser("http://127.0.0.1:" + *port)
			select {}
		}
	} else if *autoOpen {
		time.Sleep(700 * time.Millisecond)
		openBrowser("http://127.0.0.1:" + *port)
		select {}
	} else {
		select {}
	}
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.handleIndex)
	mux.HandleFunc("/api/volumes", a.handleVolumes)
	mux.HandleFunc("/api/groups", a.handleGroups)
	mux.HandleFunc("/api/groups/reorder", a.handleReorderGroups)
	mux.HandleFunc("/api/volumes/reorder", a.handleReorderVolumes)
	mux.HandleFunc("/api/volumes/", a.handleVolumeActions)
	mux.HandleFunc("/api/files", a.handleFiles)
	mux.HandleFunc("/api/folders", a.handleFolders)
	mux.HandleFunc("/api/exclusions", a.handleExclusions)
	mux.HandleFunc("/api/memory-mode", a.handleMemoryMode)
	mux.HandleFunc("/api/browse-host", a.handleBrowse)
	mux.HandleFunc("/api/volume-name", a.handleVolumeName)
	mux.HandleFunc("/api/scan", a.handleScan)
	mux.HandleFunc("/api/scan/stop", a.handleStopScan)
	mux.HandleFunc("/api/events", a.handleEvents)
	mux.HandleFunc("/api/logs", a.handleLogs)
	mux.HandleFunc("/api/cleanup", a.handleCleanup)
	mux.HandleFunc("/api/path-mode", a.handlePathMode)
	mux.HandleFunc("/api/database/export", a.handleDatabaseExport)
	mux.HandleFunc("/api/database/import", a.handleDatabaseImport)
	mux.HandleFunc("/api/database/progress", handleDatabaseProgress)
	mux.HandleFunc("/api/database/info", a.handleDatabaseInfo)
	return mux
}

func initDB(db *sql.DB) error {
	// A database restored by unpacking a backup by hand has no search index.
	var hasSearch int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name='files_fts'`).Scan(&hasSearch); err != nil {
		return err
	}
	var hasFiles int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='files'`).Scan(&hasFiles); err != nil {
		return err
	}
	once, err := pathsStoredOnce(db)
	if err != nil {
		return err
	}
	fileSchema := filesTable + `
CREATE INDEX IF NOT EXISTS idx_files_volume_path ON files(volume_id,path);
CREATE INDEX IF NOT EXISTS idx_files_volume_extension ON files(volume_id,extension);
` + ftsSchema
	if once {
		fileSchema = onceSearchSQL + `DELETE FROM dirs WHERE volume_id NOT IN (SELECT id FROM volumes);`
	}
	_, err = db.Exec(volumesTableSQL("volumes") + `
CREATE INDEX IF NOT EXISTS idx_volumes_path ON volumes(path);
CREATE TABLE IF NOT EXISTS folders (
 id INTEGER PRIMARY KEY,
 volume_id INTEGER NOT NULL REFERENCES volumes(id) ON DELETE CASCADE,
 name TEXT NOT NULL,
 path TEXT NOT NULL,
 parent_path TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_folders_volume_parent ON folders(volume_id,parent_path,name);
CREATE TABLE IF NOT EXISTS scan_exclusions (
 id INTEGER PRIMARY KEY, pattern TEXT NOT NULL UNIQUE,
 enabled INTEGER NOT NULL DEFAULT 1
);
INSERT OR IGNORE INTO scan_exclusions(pattern,enabled) VALUES
 ('System Volume Information',1),('$RECYCLE.BIN',1),('bin',1),('proc',1),('sys',1),('dev',1),('.trash',1),('desktop.ini',1);
CREATE TABLE IF NOT EXISTS volume_space (
 volume_id INTEGER PRIMARY KEY REFERENCES volumes(id) ON DELETE CASCADE,
 free INTEGER NOT NULL, capacity INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS app_settings (
 key TEXT PRIMARY KEY, value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS volume_exclusions (
 volume_id INTEGER NOT NULL REFERENCES volumes(id) ON DELETE CASCADE,
 rel_path TEXT NOT NULL,
 UNIQUE(volume_id,rel_path)
);
` + fileSchema)
	if err != nil {
		return err
	}
	if hasFiles == 0 {
		if _, err := db.Exec(`PRAGMA user_version=` + strconv.Itoa(schemaVersion)); err != nil {
			return err
		}
	}
	if hasSearch == 0 {
		if _, err := db.Exec(`INSERT INTO files_fts(files_fts) VALUES('rebuild')`); err != nil {
			return err
		}
	}
	// Add manual Library ordering to catalogues created by earlier versions.
	cols, err := db.Query(`PRAGMA table_info(volumes)`)
	if err != nil {
		return err
	}
	hasOrder := false
	for cols.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt any
		if err := cols.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			cols.Close()
			return err
		}
		if name == "order_index" {
			hasOrder = true
		}
	}
	cols.Close()
	if !hasOrder {
		if _, err := db.Exec(`ALTER TABLE volumes ADD COLUMN order_index INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
		if _, err := db.Exec(`UPDATE volumes SET order_index=id`); err != nil {
			return err
		}
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS library_groups (id INTEGER PRIMARY KEY, name TEXT NOT NULL, order_index INTEGER NOT NULL DEFAULT 0, icon TEXT NOT NULL DEFAULT 'folder')`); err != nil {
		return err
	}
	groupCol, err := db.Query(`PRAGMA table_info(volumes)`)
	if err != nil {
		return err
	}
	hasGroup := false
	for groupCol.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt any
		if err := groupCol.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			groupCol.Close()
			return err
		}
		if name == "group_id" {
			hasGroup = true
		}
	}
	groupCol.Close()
	if !hasGroup {
		if _, err := db.Exec(`ALTER TABLE volumes ADD COLUMN group_id INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	// Add persistent icon choices to existing catalogues.
	for _, table := range []string{"volumes", "library_groups"} {
		rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
		if err != nil {
			return err
		}
		hasIcon := false
		for rows.Next() {
			var cid, notnull, pk int
			var name, typ string
			var dflt any
			if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
				rows.Close()
				return err
			}
			if name == "icon" {
				hasIcon = true
			}
		}
		rows.Close()
		if !hasIcon {
			def := "folder"
			if table == "volumes" {
				def = "hard-drive"
			}
			if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN icon TEXT NOT NULL DEFAULT '` + def + `'`); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) handleDatabaseExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	report, done := trackJob(r)
	defer done()
	out, err := os.CreateTemp(filepath.Dir(a.dbPath), "whereisit-export-*.gz")
	if err != nil {
		http.Error(w, "Could not prepare database export: "+err.Error(), 500)
		return
	}
	defer os.Remove(out.Name())
	defer out.Close()
	if err := writeBackup(a.db, filepath.Dir(a.dbPath), out, report); err != nil {
		http.Error(w, "Could not prepare database export: "+err.Error(), 500)
		return
	}
	size, err := out.Seek(0, io.SeekCurrent)
	if err == nil {
		_, err = out.Seek(0, io.SeekStart)
	}
	if err != nil {
		http.Error(w, "Could not read database export: "+err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.Header().Set("Content-Disposition", `attachment; filename="whereisit-backup.db.gz"`)
	io.Copy(w, out)
}

func (a *App) handleDatabaseImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<30)
	if err := r.ParseMultipartForm(2 << 20); err != nil {
		http.Error(w, "Choose a valid database backup (maximum 2 GB).", 400)
		return
	}
	file, header, err := r.FormFile("database")
	if err != nil {
		http.Error(w, "Database backup file is missing.", 400)
		return
	}
	defer file.Close()
	report, done := trackJob(r)
	defer done()
	tmp, err := os.CreateTemp(filepath.Dir(a.dbPath), "whereisit-import-*.db")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err = unpackBackup(tmp, &progressReader{r: file, total: header.Size, stage: "Unpacking", report: report}, maxUnpackedBackup); err != nil {
		tmp.Close()
		http.Error(w, err.Error(), 400)
		return
	}
	tmp.Close()
	if info, err := os.Stat(tmpPath); err != nil || info.Size() < 100 {
		http.Error(w, "The selected file is not a valid WhereIsIt database backup.", 400)
		return
	}
	if !layoutLock.TryLock() {
		http.Error(w, "Wait for the running scan or conversion to finish, then import.", 409)
		return
	}
	defer layoutLock.Unlock()
	if err := importDatabaseFile(a.db, tmpPath, report); err != nil {
		http.Error(w, "Import failed: "+err.Error(), 400)
		return
	}
	a.clearCountCache()
	jsonOut(w, map[string]any{"ok": true, "message": "Database imported successfully."})
}

// ATTACH inherits the main connection's VFS (Vault), which cannot read a plain
// SQLite backup, so the backup is attached read-only through the OS default VFS.
func plainSQLiteURI(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	slashed := filepath.ToSlash(abs)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	osVFS := "unix"
	if runtime.GOOS == "windows" {
		osVFS = "win32"
	}
	u := url.URL{Scheme: "file", Path: slashed, RawQuery: "vfs=" + osVFS + "&mode=ro"}
	return u.String(), nil
}

func importDatabaseFile(db *sql.DB, path string, report reportFunc) error {
	var attached int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_database_list WHERE name='imported'`).Scan(&attached); err != nil {
		return err
	}
	if attached != 0 {
		_, _ = db.Exec(`DETACH DATABASE imported`)
	}
	attachURI, err := plainSQLiteURI(path)
	if err != nil {
		return err
	}
	once, err := pathsStoredOnce(db)
	if err != nil {
		return err
	}
	quiet := func(string, int) {}
	if err := convertPaths(db, false, quiet); err != nil {
		return err
	}
	if once {
		// Deferred first, so it runs after the detach below.
		defer func() {
			if err := convertPaths(db, true, quiet); err != nil {
				log.Printf("Could not restore the compact path layout: %v", err)
			}
		}()
	}
	if _, err := db.Exec(`ATTACH DATABASE ? AS imported`, attachURI); err != nil {
		return err
	}
	defer db.Exec(`DETACH DATABASE imported`)
	for _, table := range []string{"volumes", "folders", "files", "scan_exclusions", "library_groups"} {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM imported.sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("backup is missing required table %s", table)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"volume_space", "volume_exclusions", "files", "folders", "volumes", "scan_exclusions", "library_groups"} {
		if _, err := tx.Exec(`DELETE FROM ` + table); err != nil {
			return err
		}
	}
	// Backups from before v1.3 have no volume identity; their volumes are
	// imported unverified and identified when their drives are connected.
	importedHasKey, err := tableHasColumn(tx, "imported", "volumes", "volume_key")
	if err != nil {
		return err
	}
	volumeInsert := `INSERT INTO volumes(id,label,path,volume_key,total_size,file_count,scanned_at,order_index,group_id,icon) SELECT id,label,path,` + legacyKeyExpr("imported.volumes") + `,total_size,file_count,scanned_at,order_index,group_id,icon FROM imported.volumes`
	if importedHasKey {
		volumeInsert = `INSERT INTO volumes(id,label,path,volume_key,volume_guid,volume_serial,root_rel,total_size,file_count,scanned_at,order_index,group_id,icon) SELECT id,label,path,volume_key,volume_guid,volume_serial,root_rel,total_size,file_count,scanned_at,order_index,group_id,icon FROM imported.volumes`
	}
	source := "imported.files"
	var compactSource int
	if err := tx.QueryRow(`SELECT count(*) FROM imported.sqlite_master WHERE name='files_full'`).Scan(&compactSource); err != nil {
		return err
	}
	if compactSource > 0 {
		source = "imported.files_full"
	}
	statements := []string{
		`INSERT INTO library_groups(id,name,order_index,icon) SELECT id,name,order_index,icon FROM imported.library_groups`,
		volumeInsert,
		`INSERT INTO folders(id,volume_id,name,path,parent_path) SELECT id,volume_id,name,path,parent_path FROM imported.folders`,
		`INSERT INTO files(id,volume_id,name,path,size,modified,extension) SELECT id,volume_id,name,path,size,` + modifiedAsUnix + `,extension FROM ` + source,
		`INSERT INTO scan_exclusions(id,pattern,enabled) SELECT id,pattern,enabled FROM imported.scan_exclusions`,
		`INSERT INTO files_fts(files_fts) VALUES('rebuild')`,
	}
	// One label per statement above, in the same order.
	stages := []string{"Importing groups", "Importing volumes", "Importing folders", "Importing files", "Importing scan rules", "Rebuilding search index"}
	// Older backups have no per-volume exclusions.
	var hasExcluded int
	if err := tx.QueryRow(`SELECT count(*) FROM imported.sqlite_master WHERE type='table' AND name='volume_exclusions'`).Scan(&hasExcluded); err != nil {
		return err
	}
	if hasExcluded == 1 {
		statements = append(statements, `INSERT INTO volume_exclusions(volume_id,rel_path) SELECT volume_id,rel_path FROM imported.volume_exclusions`)
		stages = append(stages, "Importing excluded folders")
	}
	var hasSpace int
	if err := tx.QueryRow(`SELECT count(*) FROM imported.sqlite_master WHERE type='table' AND name='volume_space'`).Scan(&hasSpace); err != nil {
		return err
	}
	if hasSpace == 1 {
		statements = append(statements, `INSERT INTO volume_space(volume_id,free,capacity) SELECT volume_id,free,capacity FROM imported.volume_space`)
		stages = append(stages, "Importing drive space")
	}
	for i, q := range statements {
		report(stages[i], -1)
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	report("Saving", -1)
	if err := tx.Commit(); err != nil {
		return err
	}
	report("Identifying connected drives", -1)
	bindLegacyVolumes(db, report)
	return nil
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	b, err := webFiles.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(b)
}

func (a *App) handleLogs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(appLogBuffer.String()))
}

type DatabaseFile struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type DatabaseInfo struct {
	Path  string         `json:"path"`
	Size  int64          `json:"size"`
	Files []DatabaseFile `json:"files"`
}

// handleDatabaseInfo reports the on-disk size of the catalogue, including the
// write-ahead log and any other sidecar files the storage layer keeps beside it.
func (a *App) handleDatabaseInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	info, err := databaseInfo(a.dbPath)
	if err != nil {
		log.Printf("Database size error: %v", err)
		http.Error(w, "could not read database size", http.StatusInternalServerError)
		return
	}
	jsonOut(w, info)
}

func databaseInfo(dbPath string) (DatabaseInfo, error) {
	info := DatabaseInfo{Path: dbPath, Files: []DatabaseFile{}}
	if abs, err := filepath.Abs(dbPath); err == nil {
		info.Path = abs
	}
	dir, base := filepath.Dir(dbPath), filepath.Base(dbPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return info, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), base) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		info.Size += fi.Size()
		info.Files = append(info.Files, DatabaseFile{Name: e.Name(), Size: fi.Size()})
	}
	sort.Slice(info.Files, func(i, j int) bool { return info.Files[i].Name < info.Files[j].Name })
	return info, nil
}

func jsonOut(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func validLibraryIcon(icon, fallback string) string {
	switch icon {
	case "disc-3", "disc", "floppy-disk", "sd-card", "hard-drive", "database", "usb",
		"database-backup", "archive", "cloud-upload", "save", "layers",
		"monitor", "laptop", "network", "server", "cloud", "router", "monitor-smartphone",
		"cpu", "container", "globe", "shield-check", "tv", "clapperboard", "radio",
		"headphones", "camera", "image", "mic", "app-window", "book-open", "file-text",
		"gamepad-2", "film", "music", "images", "user-round", "users", "briefcase-business",
		"graduation-cap", "folder-lock", "heart", "wrench", "package", "folder":
		return icon
	}
	return fallback
}

func (a *App) handleGroups(w http.ResponseWriter, r *http.Request) {
	type Group struct {
		ID         int64  `json:"id"`
		Name       string `json:"name"`
		OrderIndex int    `json:"orderIndex"`
		Icon       string `json:"icon"`
	}
	switch r.Method {
	case http.MethodGet:
		rows, err := a.db.Query(`SELECT id,name,order_index,icon FROM library_groups ORDER BY order_index,id`)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer rows.Close()
		out := []Group{}
		for rows.Next() {
			var g Group
			if rows.Scan(&g.ID, &g.Name, &g.OrderIndex, &g.Icon) == nil {
				out = append(out, g)
			}
		}
		jsonOut(w, out)
	case http.MethodPost:
		var req struct {
			Name string `json:"name"`
			Icon string `json:"icon"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" || len([]rune(name)) > 60 {
			http.Error(w, "group name must be between 1 and 60 characters", 400)
			return
		}
		res, err := a.db.Exec(`INSERT INTO library_groups(name,order_index,icon) VALUES(?,(SELECT COALESCE(MAX(order_index),-1)+1 FROM library_groups),?)`, name, validLibraryIcon(req.Icon, "folder"))
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		id, _ := res.LastInsertId()
		jsonOut(w, Group{ID: id, Name: name, Icon: validLibraryIcon(req.Icon, "folder")})
	case http.MethodPatch:
		var req struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
			Icon string `json:"icon"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.ID <= 0 {
			http.Error(w, "invalid request", 400)
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" || len([]rune(name)) > 60 {
			http.Error(w, "group name must be between 1 and 60 characters", 400)
			return
		}
		icon := strings.TrimSpace(req.Icon)
		var res sql.Result
		var err error
		if icon != "" {
			res, err = a.db.Exec(`UPDATE library_groups SET name=?,icon=? WHERE id=?`, name, validLibraryIcon(icon, "folder"), req.ID)
		} else {
			res, err = a.db.Exec(`UPDATE library_groups SET name=? WHERE id=?`, name, req.ID)
		}
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			http.Error(w, "group not found", 404)
			return
		}
		jsonOut(w, map[string]any{"ok": true})
	case http.MethodDelete:
		id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		if id <= 0 {
			http.Error(w, "group id is required", 400)
			return
		}
		tx, err := a.db.Begin()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if _, err = tx.Exec(`UPDATE volumes SET group_id=0 WHERE group_id=?`, id); err == nil {
			_, err = tx.Exec(`DELETE FROM library_groups WHERE id=?`, id)
		}
		if err != nil {
			tx.Rollback()
			http.Error(w, err.Error(), 500)
			return
		}
		if err = tx.Commit(); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonOut(w, map[string]bool{"ok": true})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (a *App) handleVolumes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rows, err := a.db.Query(`SELECT id,label,path,total_size,file_count,scanned_at,order_index,group_id,icon,volume_key,volume_guid,volume_serial,root_rel,s.free,s.capacity FROM volumes LEFT JOIN volume_space s ON s.volume_id=volumes.id ORDER BY order_index,id`)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		out := []Volume{}
		records := []volumeRecord{}
		for rows.Next() {
			var v Volume
			var rec volumeRecord
			if rows.Scan(&v.ID, &v.Label, &v.Path, &v.TotalSize, &v.FileCount, &v.ScannedAt, &v.OrderIndex, &v.GroupID, &v.Icon, &rec.Key, &rec.GUID, &rec.Serial, &rec.Rel, &v.FreeBytes, &v.CapacityBytes) == nil {
				rec.ID, rec.Label, rec.Path = v.ID, v.Label, v.Path
				out = append(out, v)
				records = append(records, rec)
			}
		}
		rows.Close()
		if r.URL.Query().Get("refresh") == "1" {
			forgetVolumeStatus()
		}
		var wg sync.WaitGroup
		for i := range out {
			out[i].Identity = strings.SplitN(records[i].Key, ":", 2)[0]
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				out[i].Status, out[i].CurrentPath = cachedVolumeStatus(records[i])
			}(i)
		}
		wg.Wait()
		jsonOut(w, out)
	case http.MethodPost:
		var req struct {
			Path  string `json:"path"`
			Label string `json:"label"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || strings.TrimSpace(req.Path) == "" {
			http.Error(w, "path is required", 400)
			return
		}
		p, err := filepath.Abs(filepath.Clean(req.Path))
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if _, ok := existingDirPath(p); !ok {
			http.Error(w, "directory is not accessible", 400)
			return
		}
		id, err := resolveScanVolume(a.db, p, req.Label)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		var label string
		_ = a.db.QueryRow(`SELECT label FROM volumes WHERE id=?`, id).Scan(&label)
		jsonOut(w, map[string]any{"id": id, "path": p, "label": label})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (a *App) handleReorderGroups(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.IDs) == 0 {
		http.Error(w, "group order is required", http.StatusBadRequest)
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer tx.Rollback() // no effect after Commit
	for i, id := range req.IDs {
		if _, err := tx.Exec(`UPDATE library_groups SET order_index=? WHERE id=?`, i, id); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	jsonOut(w, map[string]bool{"ok": true})
}

func (a *App) handleReorderVolumes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.IDs) == 0 {
		http.Error(w, "volume order is required", http.StatusBadRequest)
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	stmt, err := tx.Prepare(`UPDATE volumes SET order_index=? WHERE id=?`)
	if err != nil {
		tx.Rollback()
		http.Error(w, err.Error(), 500)
		return
	}
	defer stmt.Close()
	seen := map[int64]bool{}
	for i, id := range req.IDs {
		if id <= 0 || seen[id] {
			tx.Rollback()
			http.Error(w, "invalid or duplicate volume id", 400)
			return
		}
		seen[id] = true
		if _, err := stmt.Exec(i, id); err != nil {
			tx.Rollback()
			http.Error(w, err.Error(), 500)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	jsonOut(w, map[string]bool{"ok": true})
}

func (a *App) handleVolumeActions(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/volumes/"), "/"), "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		http.Error(w, "invalid volume id", 400)
		return
	}
	switch parts[1] {
	case "icon":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		var req struct {
			Icon string `json:"icon"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		icon := validLibraryIcon(req.Icon, "hard-drive")
		if _, err := a.db.Exec(`UPDATE volumes SET icon=? WHERE id=?`, icon, id); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonOut(w, map[string]bool{"ok": true})
	case "group":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		var req struct {
			GroupID int64 `json:"groupId"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if req.GroupID < 0 {
			http.Error(w, "invalid group id", 400)
			return
		}
		if req.GroupID > 0 {
			var exists int
			if err := a.db.QueryRow(`SELECT COUNT(*) FROM library_groups WHERE id=?`, req.GroupID).Scan(&exists); err != nil || exists == 0 {
				http.Error(w, "group not found", 404)
				return
			}
		}
		if _, err := a.db.Exec(`UPDATE volumes SET group_id=? WHERE id=?`, req.GroupID, id); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonOut(w, map[string]bool{"ok": true})
	case "rename":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		var req struct {
			Label string `json:"label"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body", 400)
			return
		}
		label := strings.TrimSpace(req.Label)
		if label == "" {
			http.Error(w, "volume name cannot be empty", 400)
			return
		}
		if len([]rune(label)) > 120 {
			http.Error(w, "volume name must be 120 characters or fewer", 400)
			return
		}
		res, err := a.db.Exec(`UPDATE volumes SET label=? WHERE id=?`, label, id)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		changed, _ := res.RowsAffected()
		if changed == 0 {
			http.Error(w, "volume not found", 404)
			return
		}
		jsonOut(w, map[string]any{"ok": true, "id": id, "label": label})
	case "delete":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		_, err = a.db.Exec(`DELETE FROM volume_exclusions WHERE volume_id=?`, id)
		if err == nil {
			_, err = a.db.Exec(`DELETE FROM volume_space WHERE volume_id=?`, id)
		}
		if err == nil {
			_, err = a.db.Exec(`DELETE FROM volumes WHERE id=?`, id)
		}
		if err == nil {
			a.clearCountCache()
		}
		reclaim(a.db)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonOut(w, map[string]bool{"ok": true})
	case "rescan":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", 405)
			return
		}
		var req struct {
			Force bool   `json:"force"`
			Path  string `json:"path"`
			// Omitted keeps the saved list; an empty list clears it.
			Exclude *[]string `json:"exclude"`
			Workers int       `json:"workers"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var p string
		var verr *volumeError
		if strings.TrimSpace(req.Path) != "" {
			p, verr = rescanAt(a.db, id, strings.TrimSpace(req.Path), req.Force)
		} else {
			p, verr = rescanLocation(a.db, id, req.Force)
		}
		if verr != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(verr.Status)
			_ = json.NewEncoder(w).Encode(verr)
			return
		}
		if _, err := a.db.Exec(`UPDATE volumes SET path=? WHERE id=?`, p, id); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if req.Exclude != nil {
			if err := saveExclusions(a.db, id, *req.Exclude, true); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		}
		a.startScan(id, p, req.Workers)
		jsonOut(w, map[string]any{"ok": true, "path": p})
	case "exclusions":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", 405)
			return
		}
		list, err := loadExclusions(a.db, id)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonOut(w, list)
	default:
		http.NotFound(w, r)
	}
}

func (a *App) handleScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		Path    string   `json:"path"`
		Label   string   `json:"label"`
		Exclude []string `json:"exclude"` // folders under path, relative to it
		Workers int      `json:"workers"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || strings.TrimSpace(req.Path) == "" {
		http.Error(w, "path is required", 400)
		return
	}
	p, err := filepath.Abs(filepath.Clean(req.Path))
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	info, err := os.Stat(p)
	if err != nil || !info.IsDir() {
		http.Error(w, "directory is not accessible", 400)
		return
	}
	id, err := resolveScanVolume(a.db, p, req.Label)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// Add to what is saved: the drive may already be catalogued, and this
	// picker does not show its earlier choices.
	if err := saveExclusions(a.db, id, req.Exclude, false); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var label string
	_ = a.db.QueryRow(`SELECT label FROM volumes WHERE id=?`, id).Scan(&label)
	a.startScan(id, p, req.Workers)
	jsonOut(w, map[string]any{"id": id, "label": label, "path": p})
}

func (a *App) handleStopScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", 405)
		return
	}
	var req struct {
		VolumeID int64 `json:"volumeId"`
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil || req.VolumeID <= 0 {
		http.Error(w, "volume id is required", 400)
		return
	}
	a.mu.Lock()
	s := a.scans[req.VolumeID]
	running := s != nil && !s.Done
	if running {
		s.Stopping = true
	}
	a.mu.Unlock()
	if !running {
		http.Error(w, "no scan is running for this volume", 404)
		return
	}
	jsonOut(w, map[string]bool{"ok": true})
}
func (a *App) startScan(id int64, path string, workers int) {
	a.mu.Lock()
	if s := a.scans[id]; s != nil && !s.Done {
		a.mu.Unlock()
		return
	}
	s := &ScanState{VolumeID: id, Path: path, Started: time.Now(), Message: "Starting scan", Workers: workers}
	a.scans[id] = s
	a.mu.Unlock()
	go a.scanDirectory(s)
}

func (a *App) clearCountCache() {
	a.countMu.Lock()
	a.countCache = make(map[string]countCacheEntry)
	a.countMu.Unlock()
}

func (a *App) updateScan(s *ScanState, fn func()) { a.mu.Lock(); fn(); a.mu.Unlock() }

func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		a.mu.Lock()
		list := make([]*ScanState, 0, len(a.scans))
		for _, s := range a.scans {
			cp := *s
			list = append(list, &cp)
		}
		a.mu.Unlock()
		b, _ := json.Marshal(list)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *App) handleExclusions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		rows, err := a.db.Query(`SELECT id,pattern,enabled FROM scan_exclusions ORDER BY pattern COLLATE NOCASE`)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer rows.Close()
		type Rule struct {
			ID      int64  `json:"id"`
			Pattern string `json:"pattern"`
			Enabled bool   `json:"enabled"`
		}
		out := []Rule{}
		for rows.Next() {
			var x Rule
			var n int
			if rows.Scan(&x.ID, &x.Pattern, &n) == nil {
				x.Enabled = n != 0
				out = append(out, x)
			}
		}
		jsonOut(w, out)
	case http.MethodPost:
		var q struct {
			Pattern string `json:"pattern"`
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		p := strings.TrimSpace(strings.Trim(q.Pattern, `/\\`))
		if p == "" || strings.ContainsAny(p, `/\\`) {
			http.Error(w, "Enter a folder name, not a path", 400)
			return
		}
		_, err := a.db.Exec(`INSERT OR IGNORE INTO scan_exclusions(pattern,enabled) VALUES(?,1)`, p)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonOut(w, map[string]bool{"ok": true})
	case http.MethodPatch:
		var q struct {
			ID      int64 `json:"id"`
			Enabled bool  `json:"enabled"`
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		_, err := a.db.Exec(`UPDATE scan_exclusions SET enabled=? WHERE id=?`, q.Enabled, q.ID)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonOut(w, map[string]bool{"ok": true})
	case http.MethodDelete:
		id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		if err != nil {
			http.Error(w, "invalid id", 400)
			return
		}
		_, err = a.db.Exec(`DELETE FROM scan_exclusions WHERE id=?`, id)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		jsonOut(w, map[string]bool{"ok": true})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func (a *App) handleFolders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}
	volume := r.URL.Query().Get("volume")
	parent := r.URL.Query().Get("parent")
	// hasFiles lets the tree tell a folder that only holds files from an empty
	// one. The path range is answered by idx_files_volume_path.
	query := `SELECT id,volume_id,name,path,parent_path,
 EXISTS(SELECT 1 FROM files f WHERE f.volume_id=folders.volume_id
  AND f.path>=rtrim(folders.path,'/\')||(CASE WHEN instr(folders.path,char(92))>0 THEN char(92) ELSE '/' END)
  AND f.path<rtrim(folders.path,'/\')||(CASE WHEN instr(folders.path,char(92))>0 THEN ']' ELSE '0' END)),
 EXISTS(SELECT 1 FROM folders c WHERE c.volume_id=folders.volume_id AND c.parent_path=folders.path)
 FROM folders WHERE 1=1`
	args := []any{}
	if filesSource(a.db) == "files_full" {
		query = strings.NewReplacer("FROM files f WHERE f.volume_id", "FROM dirs d JOIN files f ON f.dir_id=d.id WHERE d.volume_id", "f.path", "d.prefix").Replace(query)
	}
	if volume != "" {
		query += ` AND volume_id=?`
		args = append(args, volume)
	}
	if parent == "" {
		query += ` AND parent_path=''`
	} else {
		query += ` AND parent_path=?`
		args = append(args, parent)
	}
	query += ` ORDER BY name COLLATE NOCASE`
	rows, err := a.db.Query(query, args...)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer rows.Close()
	type Folder struct {
		ID         int64  `json:"id"`
		VolumeID   int64  `json:"volumeId"`
		Name       string `json:"name"`
		Path       string `json:"path"`
		ParentPath string `json:"parentPath"`
		HasFiles   bool   `json:"hasFiles"`
		HasFolders bool   `json:"hasFolders"`
	}
	out := []Folder{}
	for rows.Next() {
		var f Folder
		if err := rows.Scan(&f.ID, &f.VolumeID, &f.Name, &f.Path, &f.ParentPath, &f.HasFiles, &f.HasFolders); err == nil {
			out = append(out, f)
		}
	}
	jsonOut(w, out)
}

func (a *App) handleFiles(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	kind := r.URL.Query().Get("type")
	vol := r.URL.Query().Get("volume")
	folder := r.URL.Query().Get("folder")
	sortBy := r.URL.Query().Get("sort")
	order := strings.ToUpper(r.URL.Query().Get("order"))
	if order != "DESC" {
		order = "ASC"
	}
	orderExpr := map[string]string{"name": "f.name", "size": "f.size", "modified": "f.modified", "path": "f.path", "volume": "v.label"}[sortBy]
	if orderExpr == "" {
		orderExpr = "f.name"
	}
	limit := 100
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	where := []string{"1=1"}
	args := []any{}
	if q != "" {
		if match := ftsQuery(q); match != "" {
			where = append(where, "f.id IN (SELECT rowid FROM files_fts WHERE files_fts MATCH ?)")
			args = append(args, match)
		} else {
			where = append(where, "0")
		}
	}
	if vol != "" {
		where = append(where, "f.volume_id=?")
		args = append(args, vol)
	}
	if folder != "" && q == "" && filesSource(a.db) == "files_full" {
		sep := "/"
		if strings.Contains(folder, `\`) {
			sep = `\`
		}
		where = append(where, "f.dir_id IN (SELECT id FROM dirs WHERE prefix=?)")
		args = append(args, strings.TrimRight(folder, `/\`)+sep)
	} else if folder != "" && q == "" {
		// Use an indexed path range instead of applying REPLACE/SUBSTR to every
		// row. The final separator test keeps the listing to immediate children.
		trimmed := strings.TrimRight(folder, `/\`)
		sep := "/"
		if strings.Contains(folder, `\`) {
			sep = `\`
		}
		prefix := trimmed + sep
		upper := prefix[:len(prefix)-1] + string(prefix[len(prefix)-1]+1)
		where = append(where, "f.path>=? AND f.path<? AND instr(substr(f.path,length(?)+1),'/')=0 AND instr(substr(f.path,length(?)+1),char(92))=0")
		args = append(args, prefix, upper, prefix, prefix)
	}
	if kind != "" && kind != "all" {
		exts := typeExtensions(kind)
		if len(exts) > 0 {
			marks := make([]string, len(exts))
			for i, e := range exts {
				marks[i] = "?"
				args = append(args, e)
			}
			where = append(where, "f.extension IN ("+strings.Join(marks, ",")+")")
		}
	}
	clause := strings.Join(where, " AND ")
	source := filesSource(a.db)
	count := func() (total int, err error) {
		countKey := clause + "|" + fmt.Sprint(args)
		now := time.Now()
		a.countMu.RLock()
		cached, ok := a.countCache[countKey]
		a.countMu.RUnlock()
		if ok && now.Before(cached.expires) {
			total = cached.total
		} else {
			// Counting stops one past the cap, so broad searches don't walk every match.
			if err := a.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM (SELECT 1 FROM `+source+` f JOIN volumes v ON v.id=f.volume_id WHERE `+clause+` LIMIT `+strconv.Itoa(countCap+1)+`)`, args...).Scan(&total); err != nil {
				return 0, err
			}
			a.countMu.Lock()
			if a.countCache == nil {
				a.countCache = make(map[string]countCacheEntry)
			}
			a.countCache[countKey] = countCacheEntry{total: total, expires: now.Add(30 * time.Second)}
			a.countMu.Unlock()
		}
		return total, nil
	}
	total, err := count()
	// Nothing matched as typed: try again, allowing for typos.
	fuzzy := false
	if err == nil && total == 0 && q != "" && ftsQuery(q) != "" {
		var match string
		if match, err = fuzzyQuery(r.Context(), a.db, q); err == nil && match != "" {
			args[0] = match // the search term is always the first argument
			total, err = count()
			fuzzy = total > 0
		}
	}
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// Folder listings and searches are small or driven by their own index; the
	// unary + keeps the planner from walking a whole volume in sort order instead.
	sortTerm := orderExpr
	if folder != "" || q != "" {
		sortTerm = "+" + orderExpr
	}
	// Keyset paging: "after" holds the sort value and id of the last row shown,
	// so the next page starts there instead of counting past every earlier row.
	pageClause, pageArgs, skip := clause, args, offset
	if after := r.URL.Query().Get("after"); after != "" {
		value, afterID, ok := decodeCursor(after, sortBy)
		if !ok {
			http.Error(w, "invalid page cursor", 400)
			return
		}
		cmp, eq := ">", ">="
		if order == "DESC" {
			cmp, eq = "<", "<="
		}
		pageClause += " AND " + orderExpr + eq + "? AND (" + orderExpr + cmp + "? OR f.id" + cmp + "?)"
		pageArgs = append(append([]any{}, args...), value, value, afterID)
		skip = 0
	}
	query := `SELECT f.id,f.name,v.label,f.volume_id,f.path,f.size,f.modified,strftime('%Y-%m-%dT%H:%M:%SZ',f.modified,'unixepoch') FROM ` + source + ` f JOIN volumes v ON v.id=f.volume_id WHERE ` + pageClause + ` ORDER BY ` + sortTerm + ` ` + order + `,f.id ` + order + ` LIMIT ? OFFSET ?`
	pageArgs = append(pageArgs, limit, skip)
	rows, err := a.db.QueryContext(r.Context(), query, pageArgs...)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer rows.Close()
	out := []FileRow{}
	var lastModified int64
	for rows.Next() {
		var f FileRow
		var mod int64
		if rows.Scan(&f.ID, &f.Name, &f.Volume, &f.VolumeID, &f.Path, &f.Size, &mod, &f.Modified) == nil {
			out = append(out, f)
			lastModified = mod
		}
	}
	next := ""
	if len(out) == limit {
		last := out[len(out)-1]
		value := map[string]any{"size": last.Size, "modified": lastModified, "path": last.Path, "volume": last.Volume}[sortBy]
		if value == nil {
			value = last.Name
		}
		b, _ := json.Marshal([]any{value, last.ID})
		next = string(b)
	}
	capped := total > countCap
	if capped {
		total = countCap
	}
	jsonOut(w, map[string]any{"files": out, "total": total, "capped": capped, "limit": limit, "offset": offset, "next": next, "fuzzy": fuzzy})
}

// decodeCursor reads a page cursor produced by handleFiles: the last row's
// sort value (a number for size and date, text otherwise) and its id.
func decodeCursor(s, sortBy string) (any, int64, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var parts []any
	if dec.Decode(&parts) != nil || len(parts) != 2 {
		return nil, 0, false
	}
	idNum, ok := parts[1].(json.Number)
	if !ok {
		return nil, 0, false
	}
	id, err := idNum.Int64()
	if err != nil {
		return nil, 0, false
	}
	if sortBy == "size" || sortBy == "modified" {
		n, ok := parts[0].(json.Number)
		if !ok {
			return nil, 0, false
		}
		v, err := n.Int64()
		return v, id, err == nil
	}
	text, ok := parts[0].(string)
	return text, id, ok
}

// countCap is the largest exact result count reported; beyond it the page
// shows "10,000+" and paging continues while full pages keep arriving.
const countCap = 10000

// ftsQuery splits the search into the same tokens the unicode61 tokenizer
// produces (letters, numbers, private-use characters) and prefix-matches each
// one. The index has no token positions, so a multi-token phrase such as
// "report.pdf" would be rejected; it becomes report* AND pdf* instead.
func ftsQuery(q string) string {
	tokens := strings.FieldsFunc(q, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.Is(unicode.Co, r)
	})
	for i, t := range tokens {
		tokens[i] = `"` + t + `"*`
	}
	return strings.Join(tokens, " AND ")
}
func typeExtensions(k string) []string {
	m := map[string][]string{
		"videos":    {".mp4", ".mkv", ".mov", ".avi", ".wmv", ".webm", ".m4v", ".mpeg"},
		"audio":     {".mp3", ".flac", ".wav", ".aac", ".ogg", ".m4a", ".wma"},
		"images":    {".jpg", ".jpeg", ".png", ".gif", ".webp", ".bmp", ".tif", ".tiff", ".svg"},
		"archives":  {".zip", ".7z", ".rar", ".tar", ".gz", ".bz2", ".xz"},
		"documents": {".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx", ".txt", ".md", ".rtf", ".odt", ".csv"},
	}
	return m[k]
}

func (a *App) handleBrowse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		if runtime.GOOS == "windows" {
			jsonOut(w, windowsRoots())
			return
		}
		p = "/"
	}
	p = filepath.Clean(p)
	entries, err := os.ReadDir(p)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	type Entry struct {
		Name  string `json:"name"`
		Path  string `json:"path"`
		IsDir bool   `json:"isDir"`
	}
	out := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, Entry{Name: e.Name(), Path: filepath.Join(p, e.Name()), IsDir: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	parent := filepath.Dir(p)
	if parent == p {
		parent = ""
	}
	jsonOut(w, map[string]any{"path": p, "parent": parent, "entries": out})
}

// handleVolumeName returns the filesystem volume name of the drive that holds
// path, which may be any folder inside the drive.
func (a *App) handleVolumeName(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", 405)
		return
	}
	p := strings.TrimSpace(r.URL.Query().Get("path"))
	if p == "" {
		http.Error(w, "choose a drive or folder first", 400)
		return
	}
	if runtime.GOOS != "windows" {
		http.Error(w, "volume names are only available on Windows drives", 400)
		return
	}
	type result struct {
		name, mount string
		ok          bool
	}
	res, done := withTimeout(5*time.Second, func() result {
		n, m, ok := volumeLabelAt(filepath.Clean(p))
		return result{n, m, ok}
	})
	if !done {
		http.Error(w, "the drive did not respond", 504)
		return
	}
	if !res.ok {
		http.Error(w, "could not read the volume name of this drive", 400)
		return
	}
	jsonOut(w, map[string]string{"name": res.name, "root": res.mount})
}

func windowsRoots() any {
	roots := []map[string]string{}
	for c := 'A'; c <= 'Z'; c++ {
		p := string(c) + ":\\"
		if _, err := os.Stat(p); err == nil {
			roots = append(roots, map[string]string{"name": p, "path": p})
		}
	}
	return map[string]any{"path": "", "parent": "", "entries": roots, "roots": true}
}

func logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/logs" && r.URL.Path != "/api/logs" && r.URL.Path != "/api/database/progress" && r.URL.Path != "/api/upgrade" {
			log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start))
		}
	})
}
func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

// catalogueCompression is zstd at its densest level. The catalogue is written
// in batches during scans, so the extra CPU per page is a small cost.
const catalogueCompression = vault.CompressionBest

// openCompressedDatabase opens the catalogue in a live compressed SQLite
// container. A legacy plain SQLite file is checkpointed and packed once before
// it is replaced; the original is retained as a .pre-compression backup.
func openCompressedDatabase(path string) (*sqlite.DB, error) {
	if err := migrateLegacyDatabase(path); err != nil {
		return nil, err
	}
	db, err := vault.Open(sqlite.Config{Path: path, Pragmas: sqlite.RecommendedPragmas()}, vault.Options{Level: catalogueCompression})
	if err != nil {
		return nil, fmt.Errorf("open compressed catalogue: %w", err)
	}
	return db, nil
}

func migrateLegacyDatabase(path string) error {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	magic := make([]byte, 16)
	n, readErr := f.Read(magic)
	closeErr := f.Close()
	if readErr != nil && readErr != io.EOF {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	if n >= 16 && string(magic) == "SQLite format 3\x00" {
		log.Printf("Migrating existing SQLite catalogue to live compressed storage...")
		legacy, err := sql.Open("sqlite", path)
		if err != nil {
			return err
		}
		legacy.SetMaxOpenConns(1)
		if _, err = legacy.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err == nil {
			_, err = legacy.Exec(`PRAGMA journal_mode=DELETE`)
		}
		closeDBErr := legacy.Close()
		if err != nil {
			return fmt.Errorf("checkpoint legacy catalogue: %w", err)
		}
		if closeDBErr != nil {
			return closeDBErr
		}

		tmp := path + ".compressing.tmp"
		_ = os.Remove(tmp)
		if err := vault.Pack(tmp, path, catalogueCompression); err != nil {
			return fmt.Errorf("compress legacy catalogue: %w", err)
		}
		backup := path + ".pre-compression.bak"
		if _, err := os.Stat(backup); err == nil {
			backup = path + ".pre-compression-" + time.Now().Format("20060102-150405") + ".bak"
		}
		if err := os.Rename(path, backup); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("preserve original catalogue: %w", err)
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Rename(backup, path)
			_ = os.Remove(tmp)
			return fmt.Errorf("install compressed catalogue (original restored): %w", err)
		}
		_ = os.Remove(path + "-wal")
		_ = os.Remove(path + "-shm")
		log.Printf("Catalogue compressed successfully; original retained at %s", backup)
		return nil
	}
	if n == 0 {
		return fmt.Errorf("catalogue file %q exists but is empty; refusing to replace it", path)
	}
	// Non-SQLite files may be existing vault containers. vault.Open validates
	// them and will fail closed if the format is unknown.
	return nil
}
