package store

import "database/sql"

// FleetSetting reads a setting that holds for the whole fleet; "" when
// nobody set it.
func (s *Store) FleetSetting(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM fleet_settings WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetFleetSetting records a fleet setting; "" clears it.
func (s *Store) SetFleetSetting(key, value string) error {
	if value == "" {
		_, err := s.db.Exec(`DELETE FROM fleet_settings WHERE key = ?`, key)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO fleet_settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}
