package forward

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// keepDetached is how long a worker keeps a connection whose submitter it
// lost, for it to come back; the submitter gives up after as long. Tests
// shorten it.
var keepDetached = 10 * time.Minute

// Most connections an endpoint keeps, for one job and for all.
const (
	maxPerJob = 256
	maxInAll  = 1024
)

// Endpoint is the worker's end: the sessions it holds, by the job and the
// name their submitter gave them.
type Endpoint struct {
	mu   sync.Mutex
	held map[[2]string]*heldSession
}

type heldSession struct {
	ready chan struct{} // closed once s or err is set: its port was dialed
	s     *Session
	err   error
	uses  int
	timer *time.Timer // since its carrier went
}

// Serve carries session name of job over r and w. A new one dials first,
// and one that is there already goes on; with resume it must be there. What
// went wrong is told to the submitter over w.
func (e *Endpoint) Serve(ctx context.Context, job, name string, resume bool, dial func(context.Context) (net.Conn, error), r io.Reader, w io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	key := [2]string{job, name}
	h, err := e.hold(ctx, key, resume, dial)
	if err != nil {
		return WriteReset(w, err.Error())
	}
	defer e.release(key, h)
	err = h.s.Attach(ctx, r, w, cancel)
	var reset *ResetError
	if errors.As(err, &reset) || errors.Is(err, ErrDropped) {
		return nil // the submitter knows, or comes back
	}
	return err
}

func (e *Endpoint) hold(ctx context.Context, key [2]string, resume bool, dial func(context.Context) (net.Conn, error)) (*heldSession, error) {
	e.mu.Lock()
	h := e.held[key]
	if h != nil {
		h.uses++
		if h.timer != nil {
			h.timer.Stop()
			h.timer = nil
		}
		e.mu.Unlock()
		// The submitter may have lost its first request while that still
		// dials: the job's port is dialed once for each connection.
		select {
		case <-h.ready:
		case <-ctx.Done():
		}
		if h.s == nil {
			e.release(key, h)
			return nil, cmp.Or(h.err, ctx.Err(), errors.New("the job's port was never reached"))
		}
		return h, nil
	}
	ofJob := 0
	for k := range e.held {
		if k[0] == key[0] {
			ofJob++
		}
	}
	switch {
	case resume:
		e.mu.Unlock()
		return nil, errors.New("the worker no longer has this connection")
	case ofJob >= maxPerJob || len(e.held) >= maxInAll:
		e.mu.Unlock()
		return nil, errors.New("this job has too many forwarded connections open")
	}
	h = &heldSession{ready: make(chan struct{}), uses: 1}
	if e.held == nil {
		e.held = map[[2]string]*heldSession{}
	}
	e.held[key] = h
	e.mu.Unlock()
	// Not under ctx: a request that is lost while it dials leaves the
	// connection to the next one.
	dialCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dialTimeout)
	defer cancel()
	conn, err := dial(dialCtx)
	if err != nil {
		h.err = err
		close(h.ready)
		e.release(key, h)
		return nil, err
	}
	h.s = NewSession(conn)
	close(h.ready)
	return h, nil
}

// dialTimeout bounds reaching the job's port, on the worker's own machine.
const dialTimeout = 10 * time.Second

func (e *Endpoint) release(key [2]string, h *heldSession) {
	e.mu.Lock()
	defer e.mu.Unlock()
	h.uses--
	over := h.s == nil
	if !over {
		select {
		case <-h.s.Over():
			over = true
		default:
		}
	}
	if over {
		if e.held[key] == h {
			delete(e.held, key)
		}
		return
	}
	if h.uses > 0 {
		return
	}
	h.timer = time.AfterFunc(keepDetached, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if h.uses > 0 {
			return
		}
		h.s.Reset("its submitter didn't come back")
		if e.held[key] == h {
			delete(e.held, key)
		}
	})
}

// Held is how many connections the endpoint has.
func (e *Endpoint) Held() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.held)
}
