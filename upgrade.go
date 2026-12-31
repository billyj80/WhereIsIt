package main

import (
	_ "embed"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sqlite "gosqlite.org"
	"gosqlite.org/vfs/vault"
)

//go:embed web/upgrade.html
var upgradePage []byte

const upgradeSteps = 6

// upgradeStatus is what the startup page shows while the catalogue is opened
// and, when needed, upgraded. Percent is overall progress across all steps;
// StepPercent is -1 while the current step cannot be measured.
type upgradeStatus struct {
	Ready       bool   `json:"ready"`
	Failed      bool   `json:"failed"`
	Error       string `json:"error,omitempty"`
	Upgrading   bool   `json:"upgrading"`
	Step        int    `json:"step"`
	Steps       int    `json:"steps"`
	Title       string `json:"title"`
	Stage       string `json:"stage"`
	StepPercent int    `json:"stepPercent"`
	Percent     int    `json:"percent"`
	Backup      string `json:"backup,omitempty"`
	Log         string `json:"log,omitempty"`
}

func recentLog(lines int) string {
	all := strings.Split(strings.TrimRight(appLogBuffer.String(), "\n"), "\n")
	return strings.Join(all[max(len(all)-lines, 0):], "\n")
}

type upgradeTracker struct {
	mu sync.Mutex
	s  upgradeStatus
}

var startup = &upgradeTracker{s: upgradeStatus{Steps: upgradeSteps, Step: 1, Title: "Opening catalogue", Stage: "Starting", StepPercent: -1}}

func (t *upgradeTracker) update(fn func(*upgradeStatus)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	fn(&t.s)
	within := max(t.s.StepPercent, 0)
	t.s.Percent = min(((t.s.Step-1)*100+within)/t.s.Steps, 100)
}

func (t *upgradeTracker) begin(step int, title string) {
	t.update(func(s *upgradeStatus) { s.Step, s.Title, s.Stage, s.StepPercent = step, title, title, -1 })
	log.Printf("Startup step %d/%d: %s", step, upgradeSteps, title)
}

func (t *upgradeTracker) report(stage string, percent int) {
	t.update(func(s *upgradeStatus) { s.Stage, s.StepPercent = stage, percent })
}

func (t *upgradeTracker) snapshot() upgradeStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.s
}

// startupGate serves the progress page until the catalogue is ready, then
// hands every request to the application.
type startupGate struct{ app atomic.Value }

func (g *startupGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/upgrade" {
		w.Header().Set("Cache-Control", "no-store")
		s := startup.snapshot()
		s.Log = recentLog(15)
		jsonOut(w, s)
		return
	}
	if h, ok := g.app.Load().(http.Handler); ok {
		h.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(upgradePage)
		return
	}
	http.Error(w, "WhereIsIt is upgrading the catalogue. Please wait.", http.StatusServiceUnavailable)
}

func openCatalogue(path string) (*sqlite.DB, error) {
	db, err := openCompressedDatabase(path)
	if err != nil {
		return nil, err
	}
	db.DB.SetMaxOpenConns(1)
	// A larger page cache and in-memory temp storage speed up sorting and
	// repeated searches. analysis_limit bounds the cost of PRAGMA optimize.
	if _, err := db.DB.Exec(`PRAGMA synchronous=NORMAL;
PRAGMA cache_size=-65536;
PRAGMA temp_store=MEMORY;
PRAGMA analysis_limit=400;
PRAGMA optimize=0x10002`); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// prepareCatalogue opens the catalogue and runs every pending upgrade, backing
// up the existing file first. Upgrades run in transactions: a failure leaves
// the catalogue as it was.
func prepareCatalogue(dbPath string) (*sqlite.DB, error) {
	startup.begin(1, "Opening catalogue")
	db, err := openCatalogue(dbPath)
	if err != nil {
		return nil, err
	}
	var version int
	if err := db.DB.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		db.Close()
		return nil, err
	}
	var hasVolumes int
	if err := db.DB.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='volumes'`).Scan(&hasVolumes); err != nil {
		db.Close()
		return nil, err
	}
	needsUpgrade := hasVolumes == 1 && version < schemaVersion
	if needsUpgrade {
		startup.update(func(s *upgradeStatus) { s.Upgrading = true })
		log.Printf("Catalogue schema %d found; upgrading to %d", version, schemaVersion)

		startup.begin(2, "Backing up catalogue")
		if err := db.Close(); err != nil {
			return nil, err
		}
		backup, err := backupCatalogueFiles(dbPath, version, startup.report)
		if err != nil {
			return nil, fmt.Errorf("could not back up the catalogue before upgrading, so nothing was changed: %w", err)
		}
		startup.update(func(s *upgradeStatus) { s.Backup = backup })
		if db, err = openCatalogue(dbPath); err != nil {
			return nil, err
		}
	}
	if err := initDB(db.DB); err != nil {
		db.Close()
		return nil, err
	}

	startup.begin(3, "Compacting file records")
	compacted, err := compactSchema(db.DB, startup.report)
	if err != nil {
		db.Close()
		return nil, err
	}
	if err := upgradeSearchTrigger(db.DB); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureSortIndexes(db.DB, startup.report); err != nil {
		db.Close()
		return nil, err
	}

	startup.begin(4, "Upgrading volume identity")
	if _, err := upgradeVolumeIdentity(db.DB, startup.report); err != nil {
		db.Close()
		return nil, fmt.Errorf("volume identity upgrade failed; the catalogue is unchanged: %w", err)
	}

	startup.begin(5, "Identifying connected drives")
	bindLegacyVolumes(db.DB, startup.report)

	if compacted {
		// The upgrade leaves the old table's pages free inside the container.
		// Rebuilding it from live data returns that space to the disk and
		// recompresses every page at the current level.
		startup.begin(6, "Repacking catalogue")
		if err := db.Close(); err != nil {
			return nil, err
		}
		if err := vault.CompactLogical(sqlite.Config{Path: dbPath}, vault.Options{Level: catalogueCompression}); err != nil {
			log.Printf("Could not repack the catalogue; it remains usable: %v", err)
		}
		if db, err = openCatalogue(dbPath); err != nil {
			return nil, err
		}
	}
	startup.update(func(s *upgradeStatus) { s.Step, s.Stage, s.StepPercent, s.Ready = upgradeSteps, "Ready", 100, true })
	if needsUpgrade {
		log.Print("Catalogue upgrade complete")
	}
	return db, nil
}

// backupCatalogueFiles copies the closed catalogue container (and any
// write-ahead log) beside the original before it is upgraded.
func backupCatalogueFiles(dbPath string, version int, report reportFunc) (string, error) {
	stamp := time.Now().Format("20060102-150405")
	dst := fmt.Sprintf("%s.pre-upgrade-v%d-%s.bak", dbPath, version, stamp)
	var total int64
	var sources []string
	for _, suffix := range []string{"", "-wal"} {
		if info, err := os.Stat(dbPath + suffix); err == nil && info.Size() > 0 {
			total += info.Size()
			sources = append(sources, suffix)
		}
	}
	if len(sources) == 0 {
		return "", nil
	}
	pr := &progressReader{total: total, stage: "Copying catalogue", report: report}
	for _, suffix := range sources {
		if err := copyFileWithProgress(dbPath+suffix, dst+suffix, pr); err != nil {
			for _, s := range sources {
				_ = os.Remove(dst + s)
			}
			return "", err
		}
	}
	log.Printf("Catalogue backed up to %s", dst)
	return dst, nil
}

func copyFileWithProgress(src, dst string, pr *progressReader) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	pr.r = in
	if _, err := io.Copy(out, pr); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func failStartup(err error) {
	log.Printf("Catalogue could not be opened: %v", err)
	msg := err.Error()
	if b := startup.snapshot().Backup; b != "" && !strings.Contains(msg, b) {
		msg += "\n\nA backup made before the upgrade is at " + b
	}
	startup.update(func(s *upgradeStatus) { s.Failed, s.Error = true, msg })
}
