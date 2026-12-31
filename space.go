package main

import "database/sql"

// recordSpace saves how full the drive was at the end of a complete scan. If
// the drive cannot say, any older figure is removed so it is not shown
// against the new scan date.
func recordSpace(db *sql.DB, id int64, root string) error {
	free, capacity, ok := diskSpace(root)
	if !ok {
		_, err := db.Exec(`DELETE FROM volume_space WHERE volume_id=?`, id)
		return err
	}
	_, err := db.Exec(`INSERT OR REPLACE INTO volume_space(volume_id,free,capacity) VALUES(?,?,?)`, id, free, capacity)
	return err
}
