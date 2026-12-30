package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"takt.now/takt/internal/model"
)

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

// SaveJobDurably is SaveJob that returns only once the write is on disk. The
// store's own mode may lose the last writes to a power cut, which a launch
// record must survive.
func (s *Store) SaveJobDurably(j model.Job) error {
	return s.durably(func(x execer) error { return saveJob(x, j) })
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

type connExecer struct{ c *sql.Conn }

func (x connExecer) Exec(query string, args ...any) (sql.Result, error) {
	return x.c.ExecContext(context.Background(), query, args...)
}

// durably runs write with every commit synced to disk.
func (s *Store) durably(write func(execer) error) error {
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	x := connExecer{conn}
	// fullfsync is macOS's flush through the drive's own cache.
	if _, err := x.Exec(`PRAGMA synchronous=FULL; PRAGMA fullfsync=ON`); err != nil {
		return err
	}
	defer func() { _, _ = x.Exec(`PRAGMA synchronous=NORMAL; PRAGMA fullfsync=OFF`) }()
	return write(x)
}

// SetAcceptLabels changes just which jobs a machine takes, on disk before
// it returns.
func (s *Store) SetAcceptLabels(name string, labels []string) error {
	patch := map[string]any{"accept_labels": nil, "accept_labels_set": true}
	if len(labels) > 0 {
		patch["accept_labels"] = labels
	}
	return s.patchMachine(name, patch)
}

// SetSeatLocks changes just a machine's seat locks, on disk before it
// returns.
func (s *Store) SetSeatLocks(name string, locks []string) error {
	patch := map[string]any{"seat_locks": nil}
	if len(locks) > 0 {
		patch["seat_locks"] = locks
	}
	return s.patchMachine(name, patch)
}

func (s *Store) SetInteractive(name string, on bool) error {
	return s.patchMachine(name, map[string]any{"interactive": on})
}

func (s *Store) SetInteractiveKeep(name string, cores, memMB *int) error {
	patch := map[string]any{}
	if cores != nil {
		patch["interactive_keep_cores"] = *cores
	}
	if memMB != nil {
		patch["interactive_keep_mem_mb"] = *memMB
	}
	return s.patchMachine(name, patch)
}

func (s *Store) SetInteractiveApplied(name string, on bool) error {
	return s.patchMachine(name, map[string]any{"interactive_applied": on})
}

func (s *Store) patchMachine(name string, patch map[string]any) error {
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	return s.durably(func(e execer) error {
		res, err := e.Exec("UPDATE machines SET data=json_patch(data,?) WHERE name=?", string(raw), name)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, fmt.Errorf("no machine named %q", name))
		}
		return nil
	})
}

// The fleet settings that say how much memory jobs leave free on each
// machine (coord.MemorySettings).
const (
	MemoryPolicyKey = "memory_policy"
	MemoryHeld      = "held"
	SafetyMemKey    = "safety_mem_mb"
)

// safetyMem gives each machine its Machine.SafetyMemMB by the settings as
// they are now: none unless the held policy is on, and never more than
// half its memory.
func (s *Store) safetyMem() (func(model.Machine) int, error) {
	policy, err := s.FleetSetting(MemoryPolicyKey)
	if err != nil {
		return nil, err
	}
	set, err := s.FleetSetting(SafetyMemKey)
	if err != nil {
		return nil, err
	}
	mb, _ := strconv.Atoi(set)
	return func(m model.Machine) int {
		switch {
		case policy != MemoryHeld:
			return 0
		case mb > 0:
			return min(mb, m.MemTotalMB/2)
		}
		return model.DefaultSafetyMemMB(m.MemTotalMB)
	}, nil
}
