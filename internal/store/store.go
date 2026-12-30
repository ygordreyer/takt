package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
	"takt.now/takt/internal/model"
)

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS machines (
	name TEXT PRIMARY KEY,
	data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS jobs (
	id TEXT PRIMARY KEY,
	state TEXT NOT NULL,
	priority INTEGER NOT NULL,
	group_id TEXT NOT NULL DEFAULT '',
	supersede_key TEXT NOT NULL DEFAULT '', -- unused since --supersede went; kept so an older takt can still write jobs
	dedupe_key TEXT NOT NULL DEFAULT '',
	machine TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	ended_at INTEGER NOT NULL DEFAULT 0,
	data TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_jobs_state ON jobs(state);
CREATE INDEX IF NOT EXISTS idx_jobs_group ON jobs(group_id);
CREATE INDEX IF NOT EXISTS idx_jobs_dedupe ON jobs(dedupe_key);
CREATE TABLE IF NOT EXISTS job_history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	project TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	machine TEXT NOT NULL,
	duration_sec REAL NOT NULL,
	peak_mem_mb INTEGER NOT NULL DEFAULT 0,
	avg_cpu_cores REAL NOT NULL DEFAULT 0,
	peak_cpu_cores REAL NOT NULL DEFAULT 0,
	outcome TEXT NOT NULL,
	recorded_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_history_kind_machine ON job_history(kind, machine);
DROP TABLE IF EXISTS pass_cache;
CREATE TABLE IF NOT EXISTS events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	machine TEXT NOT NULL,
	kind TEXT NOT NULL,
	text TEXT NOT NULL,
	retryable INTEGER NOT NULL DEFAULT 0,
	at INTEGER NOT NULL,
	dismissed INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS images (
	repo TEXT NOT NULL,
	tag TEXT NOT NULL,
	machine TEXT NOT NULL,
	pushed INTEGER NOT NULL DEFAULT 0,
	used_at INTEGER NOT NULL,
	PRIMARY KEY (repo, tag, machine)
);
CREATE TABLE IF NOT EXISTS fleet_settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS seat_grants (
	job TEXT NOT NULL,
	attempt INTEGER NOT NULL,
	machine TEXT NOT NULL,
	seats TEXT NOT NULL,
	granted_at INTEGER NOT NULL,
	acked INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (job, attempt)
);
CREATE TABLE IF NOT EXISTS machine_order (
	name TEXT PRIMARY KEY,
	pos INTEGER NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	for _, stmt := range []string{
		`ALTER TABLE seat_grants ADD COLUMN under TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE job_history ADD COLUMN project TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE job_history ADD COLUMN avg_cpu_cores REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE job_history ADD COLUMN peak_cpu_cores REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE job_history ADD COLUMN sidecar_peak_mb INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE job_history ADD COLUMN family TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE job_history ADD COLUMN peak_gpu_mem_mb INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE machines DROP COLUMN ssh_host`, // from when machines were reached over SSH
	} {
		_, _ = s.db.Exec(stmt)
	}
	return nil
}

// UpsertMachine preserves submission, admission and Interactive settings on conflict.
// Probes and link changes can be holding a snapshot from before the
// administrator changed it. Only a rename transfers an existing policy.
func (s *Store) UpsertMachine(m model.Machine) error {
	return s.writeMachine(m, false, false)
}

// UpdateMachine never resurrects a retired worker from a stale callback.
func (s *Store) UpdateMachine(m model.Machine) error {
	return s.writeMachine(m, false, true)
}

// SetAdmission changes only the admission fields, never stale probe data.
func (s *Store) SetAdmission(m model.Machine) error {
	patch, err := json.Marshal(map[string]any{"paused_since": m.PausedSince, "draining_since": m.DrainingSince, "remove_when_drained": m.RemoveWhenDrained})
	if err != nil {
		return err
	}
	_, err = s.db.Exec("UPDATE machines SET data=json_patch(data,?) WHERE name=?", string(patch), m.Name)
	return err
}

func (s *Store) writeMachine(m model.Machine, rename, existing bool) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(
		`INSERT INTO machines(name, data) SELECT ?1,?2 WHERE NOT ?4 OR EXISTS (SELECT 1 FROM machines WHERE name=?1)
		 ON CONFLICT(name) DO UPDATE SET data=CASE
		   WHEN ?3 THEN excluded.data
		   ELSE json_patch(excluded.data,json_object(
             'submit_off', machines.data -> 'submit_off',
             'accept_labels', machines.data -> 'accept_labels',
             'accept_labels_set', machines.data -> 'accept_labels_set',
             'seat_locks', machines.data -> 'seat_locks',
             'command_power', machines.data -> 'command_power',
             '_wake', machines.data -> '_wake',
             '_sleep', machines.data -> '_sleep',
             'paused_since', machines.data -> 'paused_since',
             'interactive', machines.data -> CASE WHEN json_type(machines.data,'$.interactive') IS NULL THEN 'desktop' ELSE 'interactive' END,
             'interactive_keep_cores', machines.data -> 'interactive_keep_cores',
             'interactive_keep_mem_mb', machines.data -> 'interactive_keep_mem_mb',
             'interactive_applied', machines.data -> 'interactive_applied',
             'draining_since', machines.data -> 'draining_since',
             'remove_when_drained', machines.data -> 'remove_when_drained'))
		 END`,
		m.Name, string(raw), rename, existing,
	)
	return err
}

// RenameMachine moves a machine's record to a new name: its settings
// (merged under the machine already called to, which wins on what it
// probed), and every job, history row, image and event that names it.
// It is how the coordinator's own machine, once "local", keeps its
// history when its worker joins under its real name.
func (s *Store) RenameMachine(from, to string) error {
	old, ok, err := s.GetMachine(from)
	if err != nil || !ok {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`UPDATE jobs SET machine = ?2, data = json_set(data, '$.machine', ?2) WHERE machine = ?1`,
		`UPDATE job_history SET machine = ?2 WHERE machine = ?1`,
		`UPDATE seat_grants SET machine = ?2 WHERE machine = ?1`,
		// Merge image rows both names hold. "AND true" keeps SQLite from
		// reading ON CONFLICT as a join's ON.
		`INSERT INTO images(repo, tag, machine, pushed, used_at) SELECT repo, tag, ?2, pushed, used_at FROM images WHERE machine = ?1 AND true
			ON CONFLICT(repo, tag, machine) DO UPDATE SET used_at = MAX(used_at, excluded.used_at), pushed = MAX(pushed, excluded.pushed)`,
		`DELETE FROM images WHERE machine = ?1`,
		`UPDATE events SET machine = ?2 WHERE machine = ?1`,
		`DELETE FROM machines WHERE name = ?1`,
	} {
		if _, err := tx.Exec(stmt, from, to); err != nil {
			return fmt.Errorf("rename machine %s to %s: %w", from, to, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	cur, ok, err := s.GetMachine(to)
	if err != nil {
		return err
	}
	if !ok {
		old.Name = to
		return s.UpsertMachine(old)
	}
	// The settings people made are the old record's; what the machine
	// is like comes from its new probe.
	cur.AutoSleep, cur.Interactive, cur.PausedSince = old.AutoSleep, old.Interactive, old.PausedSince
	cur.AutoSleepAfterSec, cur.InteractiveKeepCores, cur.InteractiveKeepMemMB = old.AutoSleepAfterSec, old.InteractiveKeepCores, old.InteractiveKeepMemMB
	cur.DrainingSince, cur.RemoveWhenDrained = old.DrainingSince, old.RemoveWhenDrained
	cur.WindowsVMs, cur.MacOSVMs, cur.LinuxVM = old.WindowsVMs, old.MacOSVMs, old.LinuxVM
	cur.MacNative = old.MacNative
	cur.SubmitOff = old.SubmitOff
	cur.SeatLocks = old.SeatLocks
	if old.AcceptLabelsSet { // else its worker's own list, if it has one, stands
		cur.AcceptLabels, cur.AcceptLabelsSet = old.AcceptLabels, true
	}
	return s.writeMachine(cur, true, false)
}

// SetSubmitOff changes just the permission, without writing back stale
// telemetry or recreating a machine that has since left.
func (s *Store) SetSubmitOff(name string, off bool) error {
	query := `UPDATE machines SET data=json_remove(data,'$.submit_off') WHERE name=?`
	if off {
		query = `UPDATE machines SET data=json_set(data,'$.submit_off',json('true')) WHERE name=?`
	}
	result, err := s.db.Exec(query, name)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return fmt.Errorf("no machine named %q", name)
	}
	return err
}

// DeleteMachine forgets a machine.
func (s *Store) DeleteMachine(name string) error {
	if _, err := s.db.Exec(`DELETE FROM machines WHERE name = ?`, name); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM machine_order WHERE name = ?`, name)
	return err
}

// MachineOrder is the order someone put the machines in on the dashboard,
// first to last. Machines never placed aren't in it.
func (s *Store) MachineOrder() ([]string, error) {
	rows, err := s.db.Query(`SELECT name FROM machine_order ORDER BY pos`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// SetMachineOrder replaces the machine order with names, first to last.
func (s *Store) SetMachineOrder(names []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM machine_order`); err != nil {
		return err
	}
	for i, n := range names {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO machine_order(name, pos) VALUES(?, ?)`, n, i); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ListMachines() ([]model.Machine, error) {
	safety, err := s.safetyMem()
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT data FROM machines ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Machine
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		m, err := decodeMachine(raw)
		if err != nil {
			return nil, err
		}
		m.SafetyMemMB = safety(m)
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) GetMachine(name string) (model.Machine, bool, error) {
	var raw string
	err := s.db.QueryRow(`SELECT data FROM machines WHERE name = ?`, name).Scan(&raw)
	if err == sql.ErrNoRows {
		return model.Machine{}, false, nil
	}
	if err != nil {
		return model.Machine{}, false, err
	}
	m, err := decodeMachine(raw)
	if err != nil {
		return model.Machine{}, false, err
	}
	safety, err := s.safetyMem()
	if err != nil {
		return model.Machine{}, false, err
	}
	m.SafetyMemMB = safety(m)
	return m, true, nil
}

// decodeMachine reads a stored machine. Interactive mode was called Desktop
// mode, stored as "desktop": a machine saved then keeps its setting.
func decodeMachine(raw string) (model.Machine, error) {
	var m model.Machine
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return m, err
	}
	if m.Interactive == nil {
		var old struct {
			Desktop *bool `json:"desktop"`
		}
		if json.Unmarshal([]byte(raw), &old) == nil {
			m.Interactive = old.Desktop
		}
	}
	return m, nil
}

func (s *Store) SaveJob(j model.Job) error { return saveJob(s.db, j) }

func saveJob(db execer, j model.Job) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	ended := int64(0)
	if !j.EndedAt.IsZero() {
		ended = j.EndedAt.Unix()
	}
	_, err = db.Exec(
		`INSERT INTO jobs(id, state, priority, group_id, dedupe_key, machine, created_at, ended_at, data)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   state=excluded.state, priority=excluded.priority, group_id=excluded.group_id, dedupe_key=excluded.dedupe_key,
		   machine=excluded.machine, ended_at=excluded.ended_at, data=excluded.data`,
		j.ID, string(j.State), int(j.Priority), j.GroupID, j.DedupeKey,
		j.Machine, j.CreatedAt.Unix(), ended, string(raw),
	)
	return err
}

func (s *Store) GetJob(id string) (model.Job, bool, error) {
	var raw string
	err := s.db.QueryRow(`SELECT data FROM jobs WHERE id = ?`, id).Scan(&raw)
	if err == sql.ErrNoRows {
		return model.Job{}, false, nil
	}
	if err != nil {
		return model.Job{}, false, err
	}
	var j model.Job
	if err := json.Unmarshal([]byte(raw), &j); err != nil {
		return model.Job{}, false, err
	}
	return j, true, nil
}

func (s *Store) ListJobsByStates(states ...model.JobState) ([]model.Job, error) {
	if len(states) == 0 {
		return nil, nil
	}
	query := `SELECT data FROM jobs WHERE state IN (`
	args := make([]any, len(states))
	for i, st := range states {
		if i > 0 {
			query += ","
		}
		query += "?"
		args[i] = string(st)
	}
	query += `) ORDER BY priority DESC, created_at ASC`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobs(rows)
}

// ListJobsEndedSince returns jobs in the given states that ended at or after since.
func (s *Store) ListJobsEndedSince(since time.Time, states ...model.JobState) ([]model.Job, error) {
	q := `SELECT data FROM jobs WHERE ended_at >= ? AND state IN (?` + strings.Repeat(",?", len(states)-1) + `)`
	args := []any{since.Unix()}
	for _, st := range states {
		args = append(args, string(st))
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobs(rows)
}

// HistoryRunsKept is how many runs of each project's job on each machine
// the history keeps: plenty to size from, and the table stays small.
const HistoryRunsKept = 100

// Prune deletes what Takt no longer needs: jobs that ended before before,
// dismissed events from then, and all but the latest HistoryRunsKept runs
// of each job's history. It returns the deleted jobs' ids, so their logs
// can go too.
func (s *Store) Prune(before time.Time) ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM jobs WHERE ended_at > 0 AND ended_at < ?`, before.Unix())
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, stmt := range []string{
		`DELETE FROM jobs WHERE ended_at > 0 AND ended_at < ?`,
		`DELETE FROM events WHERE dismissed = 1 AND at < ?`,
	} {
		if _, err := s.db.Exec(stmt, before.Unix()); err != nil {
			return nil, err
		}
	}
	_, err = s.db.Exec(`DELETE FROM job_history WHERE id IN (
		SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY project, kind, machine ORDER BY recorded_at DESC, id DESC) AS n FROM job_history)
		WHERE n > ?)`, HistoryRunsKept)
	return ids, err
}

func (s *Store) ListRecentJobs(limit int) ([]model.Job, error) {
	rows, err := s.db.Query(`SELECT data FROM jobs ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobs(rows)
}

func (s *Store) ListGroupJobs(groupID string) ([]model.Job, error) {
	rows, err := s.db.Query(`SELECT data FROM jobs WHERE group_id = ? ORDER BY created_at ASC`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobs(rows)
}

func scanJobs(rows *sql.Rows) ([]model.Job, error) {
	var out []model.Job
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var j model.Job
		if err := json.Unmarshal([]byte(raw), &j); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Run is one run of a job as its history keeps it: what it used, and how
// it ended (done, failed, oom, infra).
type Run struct {
	Project, Kind, Machine string
	Family                 string // its command and features (model.Job.Family), for sizing a job of the same family with no history of its own
	DurationSec            float64
	PeakMemMB              int
	PeakGPUMemMB           int // the most GPU memory it held, where its machine measures it
	SidecarPeakMB          int // its compose sidecars' peaks, summed
	AvgCores, PeakCores    float64
	Outcome                string
	At                     time.Time
}

// RecordRun adds a run to the history sizing learns from.
func (s *Store) RecordRun(r Run) error {
	_, err := s.db.Exec(
		`INSERT INTO job_history(project, kind, machine, family, duration_sec, peak_mem_mb, peak_gpu_mem_mb, sidecar_peak_mb, avg_cpu_cores, peak_cpu_cores, outcome, recorded_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Project, r.Kind, r.Machine, r.Family, r.DurationSec, r.PeakMemMB, r.PeakGPUMemMB, r.SidecarPeakMB, r.AvgCores, r.PeakCores, r.Outcome, r.At.Unix(),
	)
	return err
}

// TeachesSizing says whether a run's peak memory and cores size later runs
// of its kind: passing runs and memory-cap kills. A failed run may have
// stopped before the real work (a missing database, a typo), so what it
// used says nothing of what a passing run needs; it can only raise the
// size (FailedRaisesSize), never set it.
func TeachesSizing(outcome string) bool {
	return outcome == "done" || outcome == "oom"
}

// FailedRaisesSize says whether a failed run's peak memory may raise the
// size of later runs: one that ran at least 10 seconds. One that failed
// sooner, or for an infrastructure reason, never got to the real work.
func FailedRaisesSize(outcome string, durationSec float64) bool {
	return outcome == "failed" && durationSec >= 10
}

// MaxSaneCores drops core measurements no machine could produce (a run once
// recorded 122,212 cores), so one bad sample can't size a job.
const MaxSaneCores = 512

// CapKillOutvotedAfter is how many passing runs, recorded after a run
// killed at its memory cap and each using less than that cap, take the
// kill out of sizing. A cap kill says one run needed more than its cap,
// which may be a leak in one branch rather than what the job needs. Until
// it is outvoted it sizes the retry and the runs after it a step above
// the cap (sched.CapKillStep), which gives them room to show what they
// use: once that many of them pass below the cap, they are the better
// measure, and the job is sized from its passing runs again. A job that
// really needs more passes above the cap, or is killed again, and stays
// sized up.
const CapKillOutvotedAfter = 3

// capKillOutvoted says whether a run killed at capMB is outvoted by the
// peaks of the passing runs recorded after it: CapKillOutvotedAfter of
// them used less than that cap.
func capKillOutvoted(passedSince []int, capMB int) bool {
	below := 0
	for _, p := range passedSince {
		if p < capMB {
			below++
		}
	}
	return below >= CapKillOutvotedAfter
}

func (s *Store) LoadHistoryStats() (map[string]model.HistoryStats, error) {
	rows, err := s.db.Query(
		`SELECT project, kind, machine, family, duration_sec, peak_mem_mb, peak_gpu_mem_mb, sidecar_peak_mb, avg_cpu_cores, peak_cpu_cores, outcome FROM job_history ORDER BY recorded_at DESC, id DESC LIMIT 2000`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type bucket struct {
		project, kind, machine string
		family                 string
		durs                   []float64
		mems                   []float64
		cores                  []float64
		gpuMems                []float64
		peakMem, sidecarPeak   int
		pass, infra, sized     int
		failedPeak             int
		capKill                int
	}
	buckets := map[string]*bucket{}
	passedSince := map[string][]int{} // each job's passing runs' peaks so far
	for rows.Next() {
		var project, kind, machine, family, outcome string
		var dur, avgC, peakC float64
		var peak, gpuPeak, sidecarPeak int
		if err := rows.Scan(&project, &kind, &machine, &family, &dur, &peak, &gpuPeak, &sidecarPeak, &avgC, &peakC, &outcome); err != nil {
			return nil, err
		}
		k := kind + "\x00" + machine
		b, ok := buckets[k]
		if !ok {
			b = &bucket{project: project, kind: kind, machine: machine}
			buckets[k] = b
		}
		if b.project == "" && project != "" {
			b.project = project
		}
		if b.family == "" && family != "" {
			b.family = family // the latest run's (newest first)
		}
		// Runs come newest first, so passedSince holds the passing runs
		// recorded after this one, on any machine.
		job := project + "\x00" + kind
		if outcome == "oom" && capKillOutvoted(passedSince[job], peak) {
			b.infra++ // still a cap hit, but it no longer sizes the job
			continue
		}
		if outcome == "done" && peak > 0 {
			passedSince[job] = append(passedSince[job], peak)
		}
		if outcome == "done" && gpuPeak > 0 {
			// Only a passing run says what the job takes of a GPU: a failed
			// one may have stopped before it loaded anything.
			b.gpuMems = append(b.gpuMems, float64(gpuPeak))
		}
		if outcome == "done" {
			b.durs = append(b.durs, dur)
			b.pass++
		} else if outcome == "infra" || outcome == "oom" {
			b.infra++
		}
		if FailedRaisesSize(outcome, dur) && peak > b.failedPeak {
			b.failedPeak = peak
		}
		if outcome == "oom" && peak > b.capKill {
			b.capKill = peak
		}
		if TeachesSizing(outcome) {
			b.sized++
			if peak > 0 {
				b.mems = append(b.mems, float64(peak))
			}
			if peak > b.peakMem {
				b.peakMem = peak
			}
			if sidecarPeak > b.sidecarPeak {
				b.sidecarPeak = sidecarPeak
			}
			// A run's average is what it keeps busy; its peak is a moment of
			// a link or a test boot, and reserving that idled whole machines.
			cVal := avgC
			if cVal <= 0 {
				cVal = peakC
			}
			if cVal > 0 && cVal <= MaxSaneCores && outcome != "oom" {
				b.cores = append(b.cores, cVal)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make(map[string]model.HistoryStats, len(buckets))
	for k, b := range buckets {
		sort.Float64s(b.durs)
		sort.Float64s(b.mems)
		sort.Float64s(b.cores)
		sort.Float64s(b.gpuMems)
		out[k] = model.HistoryStats{
			Project:       b.project,
			Kind:          b.kind,
			Machine:       b.machine,
			Family:        b.family,
			Samples:       len(b.durs),
			SizeRuns:      b.sized,
			P50Sec:        percentile(b.durs, 0.50),
			PeakMemMB:     b.peakMem,
			P95MemMB:      int(percentile(b.mems, 0.95)),
			P50MemMB:      int(percentile(b.mems, 0.50)),
			P50GPUMemMB:   int(percentile(b.gpuMems, 0.50)),
			SidecarPeakMB: b.sidecarPeak,
			FailedPeakMB:  b.failedPeak,
			CapKillMB:     b.capKill,
			P95AvgCores:   percentile(b.cores, 0.95),
			PassCount:     b.pass,
			InfraFails:    b.infra,
		}
	}
	return out, nil
}

// ComputeMetrics returns p50/p90 submit-to-result seconds, waste hours by cause, and the dedupe count.
func (s *Store) ComputeMetrics(since time.Time) (p50, p90 float64, waste map[string]float64, dedupeHits int, err error) {
	rows, err := s.db.Query(`SELECT data FROM jobs WHERE created_at >= ?`, since.Unix())
	if err != nil {
		return 0, 0, nil, 0, err
	}
	defer rows.Close()
	waste = map[string]float64{}
	var latencies []float64
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return 0, 0, nil, 0, err
		}
		var j model.Job
		if err := json.Unmarshal([]byte(raw), &j); err != nil {
			return 0, 0, nil, 0, err
		}
		if j.AttachedTo != "" {
			dedupeHits++
		}
		if j.State.Terminal() && !j.EndedAt.IsZero() && !j.CreatedAt.IsZero() {
			latencies = append(latencies, j.EndedAt.Sub(j.CreatedAt).Seconds())
		}
		if j.WasteCause != "" && !j.StartedAt.IsZero() && !j.EndedAt.IsZero() {
			hrs := j.EndedAt.Sub(j.StartedAt).Hours()
			if hrs > 0 {
				waste[j.WasteCause] += hrs
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, 0, nil, 0, err
	}
	sort.Float64s(latencies)
	return percentile(latencies, 0.50), percentile(latencies, 0.90), waste, dedupeHits, nil
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	k := float64(len(sorted)-1) * p
	f := int(math.Floor(k))
	c := int(math.Ceil(k))
	if f == c {
		return sorted[f]
	}
	return sorted[f]*(float64(c)-k) + sorted[c]*(k-float64(f))
}

func HistoryKey(kind, machine string) string {
	return fmt.Sprintf("%s\x00%s", kind, machine)
}
