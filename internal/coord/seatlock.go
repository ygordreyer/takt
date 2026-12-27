package coord

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"slices"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// A machine's seat locks (takt machine set M --seat-lock) let a job there
// share a turn with programs outside Takt. The worker takes and removes the
// folder (worker/seatlock.go). Here is who gets which: placement keeps off a
// machine whose lock is taken, by its last probe, and a job that came just
// too late goes back to the queue, having started nothing.

// SetSeatLocks changes name's seat locks. Jobs running there keep what they
// started with.
func (c *Coordinator) SetSeatLocks(name string, changes []string, from string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok, err := c.store.GetMachine(name)
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("no machine named %q", name)
	case m.EphemeralJob != "":
		return fmt.Errorf("%s is a Windows job's own VM, which holds no seat", name)
	}
	locks := m.SeatLocks
	for _, change := range changes {
		seat, folder, err := model.ParseSeatLock(change)
		if err != nil {
			return err
		}
		locks = model.WithSeatLock(locks, seat, folder)
	}
	if err := c.store.SetSeatLocks(name, locks); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "takt: %s has the seat locks %q, from %s\n", name, locks, from)
	return nil
}

// addSeatLocks tells the attempt req is for which lock folders m has for
// its seats, and which of them a job around it holds already.
func (c *Coordinator) addSeatLocks(req *worker.ExecRequest, j model.Job, m model.Machine) error {
	if len(j.Seats) == 0 {
		return nil
	}
	cur, ok, err := c.store.GetMachine(m.Name)
	if err != nil {
		return err
	}
	if !ok || len(cur.SeatLocks) == 0 {
		return nil
	}
	book, err := c.seatBook()
	if err != nil {
		return err
	}
	for _, seat := range slices.Sorted(maps.Keys(j.Seats)) {
		folder := cur.SeatLock(seat)
		if folder == "" {
			continue
		}
		l := worker.SeatLock{Seat: seat, Folder: folder}
		for g := book.grants[worker.AttemptKey(j.ID, j.Attempt())]; ; {
			outer, borrowed := book.grants[g.Under[seat]]
			if !borrowed {
				break
			}
			l.Under, g = grantKey(outer), outer // the outermost has the lock
		}
		req.SeatLocks = append(req.SeatLocks, l)
	}
	if req.SubmittedFrom = j.Submitter; req.SubmittedFrom == "" {
		req.SubmittedFrom = c.selfName()
	}
	return nil
}

// seatLockTaken sends a job back to the queue that found its seat's lock
// taken on m. m gets no other job for that seat until a probe finds it free.
func (c *Coordinator) seatLockTaken(j model.Job, m model.Machine, l worker.SeatLockedOut, logFile io.Writer) {
	host := c.hostOf(m)
	why := fmt.Sprintf("the %s seat lock on %s is taken (%s), so the job didn't start there", l.Seat, host.Name, l.Held)
	if l.Trouble != "" {
		why = fmt.Sprintf("the %s seat lock on %s can't be taken (%s), so the job didn't start there", l.Seat, host.Name, l.Trouble)
	}
	c.turnedDown(j, m, why, logFile, func(cur *model.Job) {
		if l.Trouble != "" { // a probe only looks, and may see nothing wrong
			cur.TriedMachines, cur.TriedAt = append(cur.TriedMachines, host.Name), time.Now()
		}
		if stored, ok, _ := c.store.GetMachine(host.Name); ok {
			stored.SeatLocked = maps.Clone(stored.SeatLocked)
			if stored.SeatLocked == nil {
				stored.SeatLocked = map[string]model.SeatLockState{}
			}
			stored.SeatLocked[l.Seat] = l.SeatLockState
			_ = c.store.UpsertMachine(stored)
		}
	})
}

// SetSeatLocks changes the lock folders of seats on a machine, each as
// seat=folder, and seat= for none.
func (c *Client) SetSeatLocks(ctx context.Context, name string, changes []string) error {
	return c.doJSON(ctx, "POST", "/machines/"+url.PathEscape(name)+"/settings", map[string][]string{"seat_locks": changes}, nil)
}
