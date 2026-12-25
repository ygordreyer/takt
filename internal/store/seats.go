package store

import (
	"encoding/json"
	"errors"
	"time"

	"takt.now/takt/internal/model"
)

// Seat grants (coord/seats.go). A grant is on disk before its job starts,
// and is deleted only with proof that nothing of the attempt is left.

// SeatGrants lists the seats held, oldest first.
func (s *Store) SeatGrants() ([]model.SeatGrant, error) {
	rows, err := s.db.Query(`SELECT job, attempt, machine, seats, under, granted_at, acked FROM seat_grants ORDER BY granted_at, job, attempt`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.SeatGrant
	for rows.Next() {
		var g model.SeatGrant
		var seats, under string
		var at int64
		if err := rows.Scan(&g.JobID, &g.Attempt, &g.Machine, &seats, &under, &at, &g.Acked); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(seats), &g.Seats); err != nil {
			return nil, err
		}
		if under != "" {
			if err := json.Unmarshal([]byte(under), &g.Under); err != nil {
				return nil, err
			}
		}
		g.GrantedAt = time.Unix(at, 0)
		out = append(out, g)
	}
	return out, rows.Err()
}

// StartWithSeats saves j as started together with the seats its attempt
// holds, some of them under the seats of another attempt: both or neither.
func (s *Store) StartWithSeats(j model.Job, under map[string]string) error {
	seats, err := json.Marshal(j.Seats)
	if err != nil {
		return err
	}
	from := []byte{}
	if len(under) > 0 {
		if from, err = json.Marshal(under); err != nil {
			return err
		}
	}
	return s.durably(func(x execer) error {
		if _, err := x.Exec(`BEGIN IMMEDIATE`); err != nil {
			return err
		}
		_, err := x.Exec(`INSERT INTO seat_grants(job, attempt, machine, seats, under, granted_at) VALUES(?,?,?,?,?,?)`,
			j.ID, j.Attempt(), j.Machine, string(seats), string(from), time.Now().Unix())
		if err == nil {
			err = saveJob(x, j)
		}
		if err == nil {
			_, err = x.Exec(`COMMIT`)
		}
		if err != nil {
			_, rerr := x.Exec(`ROLLBACK`)
			return errors.Join(err, rerr)
		}
		return nil
	})
}

// SeatAcked notes that the worker answered the attempt's start.
func (s *Store) SeatAcked(jobID string, attempt int) error {
	return s.durably(func(x execer) error {
		_, err := x.Exec(`UPDATE seat_grants SET acked=1 WHERE job=? AND attempt=?`, jobID, attempt)
		return err
	})
}

// FreeSeats gives back what one attempt held.
func (s *Store) FreeSeats(jobID string, attempt int) error {
	_, err := s.db.Exec(`DELETE FROM seat_grants WHERE job=? AND attempt=?`, jobID, attempt)
	return err
}
