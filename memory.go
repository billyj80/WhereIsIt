package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"sync/atomic"
)

// Low-memory mode trades some speed for a smaller footprint. The switch in
// Settings is saved in the catalogue. Until it has been used, -low-memory or
// LOW_MEMORY=true decides.
var (
	lowMemoryDefault bool
	lowMemory        atomic.Bool
)

// applyMemoryMode sets the page cache (8 or 64 MB) and where temporary sorting
// happens. The catalogue uses a single connection, so this covers all queries.
func applyMemoryMode(db *sql.DB, low bool) error {
	q := `PRAGMA cache_size=-65536; PRAGMA temp_store=MEMORY`
	if low {
		q = `PRAGMA cache_size=-8192; PRAGMA temp_store=FILE; PRAGMA shrink_memory`
	}
	if _, err := db.Exec(q); err != nil {
		return err
	}
	lowMemory.Store(low)
	return nil
}

func loadMemoryMode(db *sql.DB) error {
	low := lowMemoryDefault
	var saved string
	err := db.QueryRow(`SELECT value FROM app_settings WHERE key='low_memory'`).Scan(&saved)
	switch {
	case err == nil:
		low = saved == "true"
	case err != sql.ErrNoRows:
		return err
	}
	return applyMemoryMode(db, low)
}

func (a *App) handleMemoryMode(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		var q struct {
			LowMemory *bool `json:"lowMemory"`
		}
		if json.NewDecoder(r.Body).Decode(&q) != nil || q.LowMemory == nil {
			http.Error(w, "invalid request", 400)
			return
		}
		value := "false"
		if *q.LowMemory {
			value = "true"
		}
		_, err := a.db.Exec(`INSERT OR REPLACE INTO app_settings(key,value) VALUES('low_memory',?)`, value)
		if err == nil {
			err = applyMemoryMode(a.db, *q.LowMemory)
		}
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	default:
		http.Error(w, "method not allowed", 405)
		return
	}
	jsonOut(w, map[string]bool{"lowMemory": lowMemory.Load()})
}
