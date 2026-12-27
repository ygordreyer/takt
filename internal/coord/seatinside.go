package coord

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/sched"
	"takt.now/takt/internal/worker"
)

// A job that holds a seat may start another that needs it too, and wait for
// it. The inner one runs under the outer one's seat, on the same machine:
// its grant names the attempt it borrows from (SeatGrant.Under) and isn't
// counted beside it. Several inner ones take turns, and the seat is free
// once nothing is left of any of them. An inner job whose wait could never
// end, since a job it runs in waits for it, is refused.

func grantKey(g model.SeatGrant) string { return worker.AttemptKey(g.JobID, g.Attempt) }

// seatBook is the seats of one moment.
type seatBook struct {
	free   map[string]int             // held by nobody
	grants map[string]model.SeatGrant // by grantKey
	runs   map[string]bool            // the grants whose attempt still runs
}

func (c *Coordinator) seatBook() (seatBook, error) {
	b := seatBook{grants: map[string]model.SeatGrant{}, runs: map[string]bool{}}
	var err error
	if b.free, err = c.seatTotals(); err != nil {
		return b, err
	}
	grants, err := c.store.SeatGrants()
	if err != nil {
		return b, err
	}
	for _, g := range grants {
		b.grants[grantKey(g)] = g
		b.runs[grantKey(g)] = c.holdsRun(g)
	}
	for _, g := range b.grants {
		b.addOwn(b.free, g, -1)
	}
	return b, nil
}

// addOwn adds to free, sign times, the seats g holds itself: not those it
// has from an attempt that still holds them.
func (b seatBook) addOwn(free map[string]int, g model.SeatGrant, sign int) {
	for name, n := range g.Seats {
		if _, borrowed := b.grants[g.Under[name]]; !borrowed {
			free[name] += sign * n
		}
	}
}

// borrowers are the jobs that run under one of g's seats.
func (b seatBook) borrowers(g model.SeatGrant) []string {
	var ids []string
	for _, inner := range b.grants {
		for _, from := range inner.Under {
			if from == grantKey(g) && !slices.Contains(ids, inner.JobID) {
				ids = append(ids, inner.JobID)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// lenders are the attempts j could borrow its seats from, by seat: of the
// jobs it runs in, the innermost that holds some.
func (b seatBook) lenders(j model.Job) map[string]string {
	under := map[string]string{}
	for name := range j.Seats {
		var around []string
		for key, g := range b.grants {
			if b.runs[key] && g.Seats[name] > 0 && slices.Contains(j.InsideJobs, g.JobID) {
				around = append(around, key)
			}
		}
		slices.Sort(around)
		for _, key := range around {
			if !slices.ContainsFunc(around, func(k string) bool { return b.grants[k].Under[name] == key }) {
				under[name] = key
				break
			}
		}
	}
	return under
}

// lack says which seat j waits for, when it borrows from under, or "".
func (b seatBook) lack(j model.Job, under map[string]string) string {
	free := maps.Clone(b.free)
	for _, name := range slices.Sorted(maps.Keys(under)) {
		g, ok := b.grants[under[name]]
		if !ok {
			continue // over; its seat is counted as free
		}
		free[name] = g.Seats[name]
		for _, inner := range b.grants {
			if inner.Under[name] == under[name] {
				free[name] -= inner.Seats[name]
			}
		}
		if free[name] < j.Seats[name] {
			return fmt.Sprintf("waits for its turn with the %s seat of job %s, which it runs in", name, g.JobID)
		}
	}
	return seatWait(j, free)
}

// waitsInside says whether job id waits for queued job j, which runs in it.
// A detached one nobody waits for, as far as anyone can tell.
func waitsInside(j model.Job, id string) bool {
	return !j.Detached && slices.Contains(j.InsideJobs, id)
}

// borrower is a queued job that borrows seats once it starts: from which
// attempts, by seat, and on which machine.
type borrower struct {
	under   map[string]string
	machine string
}

// borrowerOf settles how j gets its seats: under those of the jobs it runs
// in, or, when it can't run there, as any other job. why is what keeps it
// from there.
func (b seatBook) borrowerOf(j model.Job, machines []model.Machine, history map[string]model.HistoryStats, now time.Time) (w borrower, why string) {
	under := b.lenders(j)
	for _, name := range slices.Sorted(maps.Keys(under)) {
		g := b.grants[under[name]]
		switch {
		case j.Seats[name] > g.Seats[name]:
			return borrower{}, fmt.Sprintf("holds %d of the %d %s seats this one needs", g.Seats[name], j.Seats[name], name)
		case w.machine != "" && w.machine != g.Machine:
			return borrower{}, fmt.Sprintf("holds the %s seat on %s, and another seat this one needs is held on %s", name, g.Machine, w.machine)
		}
		w.machine = g.Machine
	}
	if w.machine == "" {
		return borrower{}, ""
	}
	w.under = under
	i := slices.IndexFunc(machines, func(m model.Machine) bool { return m.Name == w.machine })
	if i < 0 {
		return borrower{}, "holds the seat on " + w.machine + ", which is gone"
	}
	m, pinned := machines[i], w.pin(j)
	m.Online = true // a link that dropped comes back
	if r := sched.Refuse(m, sched.Usage{}, pinned, sched.EffectiveNeeds(pinned, history), now); r != (sched.Refusal{}) && !r.Busy {
		return borrower{}, fmt.Sprintf("holds the seat on %s, where this one can't run: %s", w.machine, r)
	}
	return w, ""
}

// pin has j placed only where its seat is.
func (w borrower) pin(j model.Job) model.Job {
	j.UnderSeat, j.Borrowed = true, w.under
	j.Needs.Features = append(slices.Clone(j.Needs.Features), "on:"+w.machine)
	return j
}

// deadlocked lists those of waiting whose seats never become free: whatever
// could give one back waits itself, directly or not, for another of them.
func (b seatBook) deadlocked(waiting []model.Job, borrows map[string]borrower) []model.Job {
	proceeds := map[string]bool{}
	for changed := true; changed; {
		changed = false
		later := seatBook{free: maps.Clone(b.free), grants: maps.Clone(b.grants)}
		for key, g := range b.grants {
			if !slices.ContainsFunc(waiting, func(w model.Job) bool { return !proceeds[w.ID] && waitsInside(w, g.JobID) }) {
				b.addOwn(later.free, g, 1)
				delete(later.grants, key)
			}
		}
		for _, w := range waiting {
			if !proceeds[w.ID] && later.lack(w, borrows[w.ID].under) == "" {
				proceeds[w.ID], changed = true, true
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(waiting), func(w model.Job) bool { return proceeds[w.ID] })
}

// outer is the job j runs in that holds a seat and waits for it, or "".
func (b seatBook) outer(j model.Job) string {
	for _, id := range j.InsideJobs {
		for key, g := range b.grants {
			if g.JobID == id && b.runs[key] && waitsInside(j, id) {
				return id
			}
		}
	}
	return ""
}

// refuseInsideLocked ends one of stuck that a seat's holder waits for, the
// newest, and returns its id: the others may go on then.
func (c *Coordinator) refuseInsideLocked(b seatBook, stuck []model.Job, whys map[string]string) string {
	var j model.Job
	for _, s := range stuck {
		if b.outer(s) != "" && (j.ID == "" || !s.CreatedAt.Before(j.CreatedAt)) {
			j = s
		}
	}
	if j.ID == "" {
		return ""
	}
	why := whys[j.ID]
	if why == "" {
		why = "holds a seat and waits for this one; this one needs " + model.SeatWords(j.Seats) + ", and whoever holds that waits as well"
	}
	j.Withdrawn = true
	c.failUnplaceableLocked(j, fmt.Sprintf("job %s, which this one runs in, %s. Neither would ever end, so this one never started and never will", b.outer(j), why), model.ExitWillNotRun)
	return j.ID
}

// noteStuckInsideLocked notes which of the jobs that wait for room under
// another one's seat no job on that machine makes room for: each job there
// waits for one inside it.
func (c *Coordinator) noteStuckInsideLocked(waiting, running []model.Job) {
	c.stuckInside = map[string]bool{}
	for _, j := range waiting {
		w, ok := c.borrows[j.ID]
		if !ok || w.machine == "" || j.Detached {
			continue
		}
		c.stuckInside[j.ID] = !slices.ContainsFunc(running, func(r model.Job) bool {
			return r.Machine == w.machine && !slices.ContainsFunc(waiting, func(i model.Job) bool { return waitsInside(i, r.ID) })
		})
	}
}
