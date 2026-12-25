package forward

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"
)

// Status is what the coordinator says of a job's ports.
type Status struct {
	State   string `json:"state"`
	Over    bool   `json:"over,omitempty"`    // the job ended
	Running bool   `json:"running,omitempty"` // it runs, so its ports can be asked for
	Machine string `json:"machine,omitempty"`
	Here    bool   `json:"here,omitempty"` // it runs on the machine that asks
	Ports   []Port `json:"ports,omitempty"`
	Wanted  []int  `json:"wanted,omitempty"` // the declared ones
}

// Port is a port a job listens on.
type Port struct {
	Port int `json:"port"`
	// For is the declared port (takt run --forward) Takt gave the job this
	// one for: another number when that one was taken on its machine.
	For int `json:"for,omitempty"`
}

// Resolve is the port of the job that serves declared port want: the one
// Takt gave it, else want itself where the job took that one anyway.
func (st Status) Resolve(want int) (int, bool) {
	literal := false
	for _, p := range st.Ports {
		if p.For == want {
			return p.Port, true
		}
		literal = literal || p.Port == want
	}
	return want, literal
}

// RefusedError is an answer that trying again won't change.
type RefusedError struct{ Why string }

func (e *RefusedError) Error() string { return e.Why }

// Source is a job, as its submitter reaches it.
type Source interface {
	Status(ctx context.Context) (Status, error)
	// Dial opens a carrier for connection name to the job's port; resume
	// says the connection exists already.
	Dial(ctx context.Context, port int, name string, resume bool) (io.ReadWriteCloser, error)
}

// Want is a port to forward: Local on this machine reaches Remote of the job.
type Want struct{ Local, Remote int }

// ParseWant reads "3000" or "8080:3000" (this machine's port, then the job's).
func ParseWant(s string) (Want, error) {
	local, remote, both := s, s, false
	for i := range s {
		if s[i] == ':' {
			local, remote, both = s[:i], s[i+1:], true
			break
		}
	}
	l, err1 := strconv.Atoi(local)
	r, err2 := strconv.Atoi(remote)
	if err1 != nil || err2 != nil || l < 1 || l > 65535 || r < 1 || r > 65535 {
		if both {
			return Want{}, fmt.Errorf("%q: give LOCAL:PORT, two ports from 1 to 65535", s)
		}
		return Want{}, fmt.Errorf("%q: give a port from 1 to 65535, or LOCAL:PORT", s)
	}
	return Want{Local: l, Remote: r}, nil
}

// How often Run asks for a job's ports: while it waits for one (less and
// less often, up to pollOpen, as asking costs the job's machine a look at
// its processes), and after.
var (
	pollWaiting = 500 * time.Millisecond
	pollOpen    = 5 * time.Second
)

// Run forwards the wanted ports of a job until the job ends or ctx does.
// Without wants it forwards the declared ports, or every port the job
// listens on when it declared none. It opens a port
// here once the job listens on its own, and tells say where. The error is
// what ended it early. A caller that hears of the job's end by itself
// closes ended (nil otherwise).
func Run(ctx context.Context, src Source, wants []Want, ended <-chan struct{}, say func(string)) error {
	ctx, cancel := context.WithCancel(ctx)
	r := &runner{ctx: ctx, src: src, say: say, open: map[int]*opened{}}
	defer func() {
		r.closeListeners()
		// What the job wrote last is on its way to the programs here.
		done := make(chan struct{})
		go func() { r.conns.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(drain):
		case <-ctx.Done():
		}
		cancel()
		r.conns.Wait()
	}()
	for every := pollWaiting; ; {
		st, err := src.Status(ctx)
		var refused *RefusedError
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.As(err, &refused):
			return err
		case err == nil && st.Over:
			return nil
		case err == nil && st.Running:
			r.update(st, wants)
		}
		if len(wants) > 0 && len(r.open) >= len(wants) {
			every = pollOpen
		} else {
			every = min(every*6/5, pollOpen)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ended:
			return nil
		case <-time.After(every):
		}
	}
}

// drain is how long connections get to finish once the job ended.
var drain = 3 * time.Second

type runner struct {
	ctx   context.Context
	src   Source
	say   func(string)
	open  map[int]*opened // by the job's port, as declared
	conns sync.WaitGroup
}

type opened struct {
	ln net.Listener // nil where the job's own port is here already
	mu sync.Mutex
	to int // the job's port now: another attempt may have got another
}

func (r *runner) update(st Status, wants []Want) {
	if len(wants) == 0 {
		for _, n := range st.Wanted {
			wants = append(wants, Want{Local: n, Remote: n})
		}
	}
	if len(wants) == 0 {
		for _, p := range st.Ports {
			n := p.Port
			if p.For != 0 {
				n = p.For
			}
			wants = append(wants, Want{Local: n, Remote: n})
		}
	}
	for _, w := range wants {
		to, ok := st.Resolve(w.Remote)
		if !ok {
			continue
		}
		if o := r.open[w.Remote]; o != nil {
			o.mu.Lock()
			o.to = to
			o.mu.Unlock()
			continue
		}
		if st.Here && to == w.Local {
			r.open[w.Remote] = &opened{to: to}
			r.say(fmt.Sprintf("the job runs on this machine: its port %d is at 127.0.0.1:%d already", w.Remote, to))
			continue
		}
		ln, port, err := listenFrom(w.Local)
		if err != nil {
			r.say(fmt.Sprintf("couldn't open a port here for the job's port %d: %v", w.Remote, err))
			continue
		}
		o := &opened{ln: ln, to: to}
		r.open[w.Remote] = o
		line := fmt.Sprintf("127.0.0.1:%d reaches port %d of the job on %s", port, w.Remote, st.Machine)
		if port != w.Local {
			line += fmt.Sprintf(" (%d is taken here)", w.Local)
		}
		r.say(line)
		go r.accept(o)
	}
}

func (r *runner) closeListeners() {
	for _, o := range r.open {
		if o.ln != nil {
			_ = o.ln.Close()
		}
	}
}

func (r *runner) accept(o *opened) {
	for {
		conn, err := o.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond) // out of files, say
			continue
		}
		o.mu.Lock()
		to := o.to
		o.mu.Unlock()
		r.conns.Add(1)
		go func() {
			defer r.conns.Done()
			_ = Carry(r.ctx, conn, func(ctx context.Context, name string, resume bool) (io.ReadWriteCloser, error) {
				return r.src.Dial(ctx, to, name, resume)
			})
		}()
	}
}

// Carry forwards one TCP connection, opening carriers with dial for as long
// as it takes.
func Carry(ctx context.Context, conn net.Conn, dial func(ctx context.Context, name string, resume bool) (io.ReadWriteCloser, error)) error {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		_ = conn.Close()
		return err
	}
	name := hex.EncodeToString(id[:])
	s := NewSession(conn)
	backoff, down := firstBackoff, time.Time{}
	for {
		started, reached := time.Now(), s.Reached()
		rw, err := dial(ctx, name, reached > 0)
		if err == nil {
			err = s.Attach(ctx, rw, rw, func() { _ = rw.Close() })
			_ = rw.Close()
			if !errors.Is(err, ErrDropped) {
				return err
			}
			if s.Reached() > reached {
				backoff, down = firstBackoff, time.Time{}
			}
		}
		var refused *RefusedError
		if errors.As(err, &refused) || ctx.Err() != nil {
			s.Reset("the forward ended")
			return err
		}
		if down.IsZero() {
			down = started
		}
		giveUp := keepDetached
		select {
		case <-s.Over(): // the program here is gone: the worker only has to hear it
			giveUp = min(giveUp, time.Minute)
			if s.Reached() == 0 {
				return err
			}
		default:
		}
		if time.Since(down) > giveUp {
			s.Reset("the coordinator stayed away")
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 2*time.Second)
	}
}

// Free says whether a program can have port on this machine's loopback
// addresses. It never listens on another address: that would raise a
// firewall's question on some systems.
func Free(port int) bool {
	if Served(port) {
		return false
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = ln.Close()
	if ln, err = net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port))); err == nil {
		_ = ln.Close()
		return true
	}
	return !errors.Is(err, addrInUse)
}

var firstBackoff = 100 * time.Millisecond

// listenFrom listens on 127.0.0.1 at port, or at the next one nothing on
// this machine serves.
func listenFrom(port int) (net.Listener, int, error) {
	var last error
	for p := port; p < port+200 && p <= 65535; p++ {
		if Served(p) {
			last = fmt.Errorf("port %d is taken", p)
			continue
		}
		ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err == nil {
			return ln, p, nil
		}
		last = err
	}
	return nil, 0, last
}

// Served says whether something answers at port on this machine's loopback
// addresses. Listening isn't proof enough that nothing does: a program on
// every address (0.0.0.0) leaves 127.0.0.1 free to take on some systems,
// and this would then hide it.
func Served(port int) bool {
	for _, host := range []string{"127.0.0.1", "::1"} {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 300*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return true
		}
	}
	return false
}
