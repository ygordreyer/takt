package coord

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"takt.now/takt/internal/model"
	"takt.now/takt/internal/worker"
)

// Seats are counted across the fleet (takt fleet set --seats). A job that
// asks for some (takt run --seat) starts only while enough are free, and
// the grant is saved with its start (startLocked). When the attempt is over,
// for whatever reason, the grant stays until its machine's worker proves
// that nothing of it is left (settleSeats): a lost link, a cancelled job or
// a coordinator that restarted proves nothing. Someone who knows better can
// free it by hand (takt fleet free-seat). A job inside another one shares
// that one's seat (seatinside.go).

const seatsKey = "seats"

// seatSettleEvery is how often the seats of attempts that are over are
// looked at, and seatAskAgain how long a machine that had no proof is left
// alone.
const (
	seatSettleEvery = time.Second
	seatAskAgain    = 5 * time.Second
	seatAskTimeout  = 45 * time.Second // the worker may have to stop what is left first
)

func (c *Coordinator) seatTotals() (map[string]int, error) {
	v, err := c.store.FleetSetting(seatsKey)
	if err != nil {
		return nil, err
	}
	return model.ParseSeats(v)
}

// checkSeats refuses, at submit, a job that asks for seats the fleet
// doesn't have.
func (c *Coordinator) checkSeats(j model.Job) error {
	if len(j.Seats) == 0 {
		return nil
	}
	if _, err := model.ParseSeats(model.SeatWords(j.Seats)); err != nil {
		return err
	}
	total, err := c.seatTotals()
	if err != nil {
		return err
	}
	for name, n := range j.Seats {
		if total[name] == 0 {
			return fmt.Errorf("the fleet has no %s seat; takt fleet set --seats %s=1 adds one (takt fleet lists them)", name, name)
		}
		if n > total[name] {
			return fmt.Errorf("this job asks for %d %s seats, and the fleet has %d", n, name, total[name])
		}
	}
	return nil
}

// seatWait says which seat j waits for, or "".
func seatWait(j model.Job, free map[string]int) string {
	for name, n := range j.Seats {
		if free[name] < n {
			return fmt.Sprintf("waits for a %s seat: it needs %d, and %d are free (takt fleet)", name, n, max(free[name], 0))
		}
	}
	return ""
}

// waitForSeatsLocked splits off the queued jobs that no free seat is left
// for; they take no part in this tick's placement. Those that get one from
// a job they run in are placed where that one is.
func (c *Coordinator) waitForSeatsLocked(queued []model.Job, machines []model.Machine, history map[string]model.HistoryStats) (rest []model.Job, waiting map[string]string) {
	c.borrows = map[string]borrower{}
	if !slices.ContainsFunc(queued, func(j model.Job) bool { return len(j.Seats) > 0 }) {
		return queued, nil
	}
	book, err := c.seatBook()
	whys := map[string]string{}
	for {
		rest, waiting = nil, map[string]string{}
		var short []model.Job
		for _, j := range queued {
			if len(j.Seats) == 0 {
				rest = append(rest, j)
				continue
			}
			if err != nil {
				waiting[j.ID] = "waits for a seat: they can't be counted: " + err.Error()
				continue
			}
			w, never := book.borrowerOf(j, machines, history, time.Now())
			whys[j.ID] = never
			if w.machine != "" {
				c.borrows[j.ID] = w
			}
			if why := book.lack(j, w.under); why != "" {
				waiting[j.ID] = why
				short = append(short, j)
				continue
			}
			if w.machine != "" {
				j = w.pin(j)
			}
			rest = append(rest, j)
		}
		refused := c.refuseInsideLocked(book, book.deadlocked(short, c.borrows), whys)
		if refused == "" {
			return rest, waiting
		}
		queued = slices.DeleteFunc(slices.Clone(queued), func(j model.Job) bool { return j.ID == refused })
	}
}

// startLocked saves that j started, with the seats it takes; a reason it
// can't have them now, or "".
func (c *Coordinator) startLocked(j model.Job) string {
	if len(j.Seats) == 0 {
		_ = c.store.SaveJob(j)
		return ""
	}
	book, err := c.seatBook() // others may have started this tick
	if err == nil {
		w := c.borrows[j.ID]
		for _, key := range w.under {
			if !book.runs[key] {
				return "waits for a seat: the job it runs in just ended"
			}
		}
		if why := book.lack(j, w.under); why != "" {
			return why
		}
		err = c.store.StartWithSeats(j, w.under)
	}
	if err != nil {
		return "waits for a seat: it can't be recorded: " + err.Error()
	}
	return ""
}

// settleSeats frees the seats of attempts that are over and gone.
func (c *Coordinator) settleSeats() {
	book, err := c.seatBook()
	if err != nil {
		return
	}
	for key, g := range book.grants {
		if book.runs[key] || len(book.borrowers(g)) > 0 {
			continue
		}
		c.mu.Lock()
		next := c.seatAsk[key]
		due := !time.Now().Before(next.at)
		if due {
			next.at = time.Now().Add(seatAskTimeout + seatAskAgain)
			c.seatAsk[key] = next
		}
		c.mu.Unlock()
		if due {
			go c.settleSeat(g, key)
		}
	}
}

type seatQuestion struct {
	at  time.Time // when to ask next
	why string    // the last answer that was no proof
}

// holdsRun says whether g's attempt is the one its job still runs.
func (c *Coordinator) holdsRun(g model.SeatGrant) bool {
	j, ok, err := c.store.GetJob(g.JobID)
	return err != nil || ok && j.State == model.StateRunning && j.Attempt() == g.Attempt
}

func (c *Coordinator) settleSeat(g model.SeatGrant, key string) {
	gone, why := c.attemptGone(g)
	if gone && !c.holdsRun(g) {
		if err := c.store.FreeSeats(g.JobID, g.Attempt); err != nil {
			gone, why = false, err.Error()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if gone {
		delete(c.seatAsk, key)
		c.triggerTick()
		return
	}
	if c.seatAsk[key].why != why {
		fmt.Fprintf(os.Stderr, "takt: job %s is over on %s and keeps %s: %s\n", g.JobID, g.Machine, model.SeatWords(g.Seats), why)
	}
	c.seatAsk[key] = seatQuestion{at: time.Now().Add(seatAskAgain), why: why}
}

// attemptGone asks g's machine for proof that nothing of the attempt is
// left; without it, why not.
func (c *Coordinator) attemptGone(g model.SeatGrant) (bool, string) {
	var res worker.GoneResult
	var err error
	if c.goneFn != nil {
		res, err = c.goneFn(g)
	} else {
		if c.hub == nil || !c.hub.Connected(g.Machine) {
			return false, g.Machine + " isn't connected, so nobody can say what still runs there"
		}
		ctx, cancel := context.WithTimeout(context.Background(), seatAskTimeout)
		defer cancel()
		err = c.hub.Call(ctx, g.Machine, []string{"gone", g.JobID, strconv.Itoa(g.Attempt)}, nil, nil, &res)
	}
	switch {
	case err != nil:
		return false, g.Machine + " can't say what still runs there: " + err.Error()
	case !res.Gone:
		return false, g.Machine + " still has " + res.Left
	case !res.Known && g.Acked:
		return false, g.Machine + " has no record of it any more"
	}
	return true, ""
}

// SeatHolders lists the grants, with why those of attempts that are over
// aren't free yet.
func (c *Coordinator) SeatHolders() ([]model.SeatGrant, error) {
	grants, err := c.store.SeatGrants()
	if err != nil {
		return nil, err
	}
	book, err := c.seatBook()
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, g := range grants {
		for _, key := range g.Under {
			grants[i].UnderJob = book.grants[key].JobID
		}
		if inner := book.borrowers(g); len(inner) > 0 && !c.holdsRun(g) {
			grants[i].Waiting = "job " + joinAnd(inner) + " runs under it"
		} else if !c.holdsRun(g) {
			grants[i].Waiting = c.seatAsk[worker.AttemptKey(g.JobID, g.Attempt)].why
			if grants[i].Waiting == "" {
				grants[i].Waiting = "asking " + g.Machine + " whether anything of it is left"
			}
		}
	}
	return grants, err
}

// FreeSeat gives back the seats of a job that is over, on someone's word
// that nothing of it is left.
func (c *Coordinator) FreeSeat(jobID, from string) error {
	book, err := c.seatBook()
	if err != nil {
		return err
	}
	held := false
	for _, g := range book.grants {
		if g.JobID != jobID {
			continue
		}
		held = true
		if c.holdsRun(g) {
			return fmt.Errorf("job %s still runs on %s; cancel it first", jobID, g.Machine)
		}
		if inner := book.borrowers(g); len(inner) > 0 {
			return fmt.Errorf("job %s runs under the seat of job %s; free or cancel that one first", joinAnd(inner), jobID)
		}
		if err := c.store.FreeSeats(g.JobID, g.Attempt); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "takt: %s of job %s freed by hand, from %s\n", model.SeatWords(g.Seats), jobID, from)
	}
	if !held {
		return errors.New("job " + jobID + " holds no seat; takt fleet lists those that do")
	}
	c.triggerTick()
	return nil
}

// hideSeats keeps from the machine a request came from whose seats are
// taken by jobs it may not know.
func (c *Coordinator) hideSeats(grants []model.SeatGrant, from string) {
	for i, g := range grants {
		if j, ok, _ := c.store.GetJob(g.JobID); from != "" && (!ok || !c.mayKnow(from, j)) {
			grants[i] = model.SeatGrant{Seats: g.Seats, JobID: "another job"}
		}
	}
}

func (c *Coordinator) addSeatRoutes(mux *http.ServeMux, wrap, admin func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET /fleet/seats", wrap(func(w http.ResponseWriter, r *http.Request) {
		grants, err := c.SeatHolders()
		c.hideSeats(grants, clientMachine(r))
		writeJSON(w, grants, err)
	}))
	mux.HandleFunc("POST /fleet/seats/{job}/free", wrap(admin(func(w http.ResponseWriter, r *http.Request) {
		from := strings.TrimSpace("the CLI " + clientMachine(r))
		writeJSON(w, map[string]string{"job": r.PathValue("job")}, c.FreeSeat(r.PathValue("job"), from))
	})))
}

// SeatHolders asks the coordinator which attempts hold seats.
func (c *Client) SeatHolders(ctx context.Context) ([]model.SeatGrant, error) {
	var out []model.SeatGrant
	err := c.doJSON(ctx, "GET", "/fleet/seats", nil, &out)
	return out, err
}

// FreeSeat gives back the seats of a job that is over.
func (c *Client) FreeSeat(ctx context.Context, jobID string) error {
	return c.doJSON(ctx, "POST", "/fleet/seats/"+url.PathEscape(jobID)+"/free", nil, nil)
}
