// Package forward carries TCP connections from the machine that submitted a
// job to a port the job opened on its worker, over the connections Takt has
// already: the submitter's to the coordinator, and the worker's to the
// coordinator. No machine opens a port for it but the submitter, on its own
// loopback address.
//
// Each TCP connection is a Session at both ends: a byte stream with
// positions and acknowledgements. What carries it (a Session's Attach) may
// break and be replaced while both TCP connections stay open: each end keeps
// what the other hasn't confirmed, and sends it again from where the other
// says it is. So a coordinator that restarts, or a network that drops,
// costs a pause and no bytes.
package forward

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

// Frames are a type byte, a big-endian uint32 length and that many bytes.
const (
	frameHello byte = 1 + iota // uint64: how much of the peer's stream this end has; the first frame each way
	frameData
	frameAck // uint64: how much of the peer's stream this end handed to its TCP connection
	frameFin // the sender's TCP connection ended its output; counts as one position
	framePing
	frameReset // why the connection is over, for a person
)

const (
	// window is the most one end sends ahead of the peer's TCP connection
	// taking it, and so the most each end keeps for one connection each way.
	window   = 4 << 20
	maxChunk = 32 << 10
)

// Timing; tests shorten it.
var (
	pingEvery = 5 * time.Second
	// silence is how long a carrier may bring nothing, pings included,
	// before it counts as broken.
	silence = 16 * time.Second
)

// ErrDropped is a carrier that broke before the connection was over:
// attach another.
var ErrDropped = errors.New("the forward's carrier was lost")

// ResetError is a connection that ended before both sides finished it.
type ResetError struct{ Why string }

func (e *ResetError) Error() string { return e.Why }

// Session is one end of a forwarded TCP connection.
type Session struct {
	conn net.Conn
	over chan struct{} // closed once nothing is left to do

	mu    sync.Mutex
	space *sync.Cond // room in out, or an end
	some  *sync.Cond // something in in, or an end

	// What conn gave us, for the peer: out starts at position outAt.
	out    []byte
	outAt  uint64
	outEnd bool // conn ended its output; the FIN's position is after out's last byte
	// What the peer gave us, for conn.
	in        []byte
	got       uint64 // the peer's stream, received
	gotFin    bool
	delivered uint64 // the peer's stream, written to conn (its FIN too)

	finAcked bool
	err      error // why it is over early
	ended    bool
	carrier  *carrier
	reached  int // how many carriers brought the peer's hello
}

// carrier is one Attach.
type carrier struct {
	wake      chan struct{} // something may be there to send
	replaced  chan struct{} // another took over
	peerHello bool
	next      uint64 // the position to send from
	acked     uint64 // the last acknowledgement sent
	heard     time.Time
}

// NewSession is a session over conn, which it owns from now on.
func NewSession(conn net.Conn) *Session {
	s := &Session{conn: conn, over: make(chan struct{})}
	s.space, s.some = sync.NewCond(&s.mu), sync.NewCond(&s.mu)
	go s.readConn()
	go s.writeConn()
	return s
}

// Over is closed once the session has ended, one way or the other.
func (s *Session) Over() <-chan struct{} { return s.over }

// Reached is how many carriers reached the peer. After the first it holds
// its part of the connection, which only it can go on with.
func (s *Session) Reached() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reached
}

// Reset ends the session early and closes its TCP connection so that the
// program at its other end sees a broken connection, not a finished one.
func (s *Session) Reset(why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failLocked(&ResetError{Why: why})
}

func (s *Session) failLocked(err error) {
	if s.ended {
		return
	}
	s.err = err
	if c, ok := s.conn.(*net.TCPConn); ok {
		_ = c.SetLinger(0)
	}
	s.endLocked()
}

func (s *Session) endLocked() {
	if s.ended {
		return
	}
	s.ended = true
	_ = s.conn.Close()
	close(s.over)
	s.space.Broadcast()
	s.some.Broadcast()
	s.wakeLocked()
}

func (s *Session) wakeLocked() {
	if s.carrier != nil {
		select {
		case s.carrier.wake <- struct{}{}:
		default:
		}
	}
}

func (s *Session) readConn() {
	buf := make([]byte, maxChunk)
	for {
		n, err := s.conn.Read(buf)
		s.mu.Lock()
		for !s.ended && n > 0 && len(s.out)+n > window {
			s.space.Wait()
		}
		if s.ended {
			s.mu.Unlock()
			return
		}
		s.out = append(s.out, buf[:n]...)
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.outEnd = true
			} else {
				s.failLocked(&ResetError{Why: "the connection broke"})
			}
		}
		s.wakeLocked()
		s.mu.Unlock()
		if err != nil {
			return
		}
	}
}

func (s *Session) writeConn() {
	for {
		s.mu.Lock()
		for !s.ended && len(s.in) == 0 && !s.gotFin {
			s.some.Wait()
		}
		if s.ended {
			s.mu.Unlock()
			return
		}
		chunk := s.in
		s.in = nil
		fin := s.gotFin && len(chunk) == 0
		s.mu.Unlock()
		if fin {
			if c, ok := s.conn.(interface{ CloseWrite() error }); ok {
				_ = c.CloseWrite()
			}
			s.mu.Lock()
			s.delivered++
			s.wakeLocked()
			s.mu.Unlock()
			return
		}
		for len(chunk) > 0 {
			n, err := s.conn.Write(chunk[:min(len(chunk), maxChunk)])
			chunk = chunk[n:]
			s.mu.Lock()
			s.delivered += uint64(n)
			if err != nil {
				s.failLocked(&ResetError{Why: "the connection broke"})
			}
			s.wakeLocked()
			s.mu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

// Attach carries the session over r and w until it is over (nil, or a
// *ResetError), or until the carrier breaks (ErrDropped) or another Attach
// takes its place (ErrDropped too). abort must make a pending Read of r and
// Write of w return. Attach writes nothing to w after it returned; it may
// leave a Read of r pending until abort has worked.
func (s *Session) Attach(ctx context.Context, r io.Reader, w io.Writer, abort func()) error {
	c := &carrier{wake: make(chan struct{}, 1), replaced: make(chan struct{}), heard: time.Now()}
	s.mu.Lock()
	if s.carrier != nil {
		close(s.carrier.replaced)
	}
	s.carrier = c
	got := s.got
	s.mu.Unlock()

	attachCtx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		s.mu.Lock()
		if s.carrier == c {
			s.carrier = nil
		}
		s.mu.Unlock()
	}()
	go s.watch(attachCtx, c, silence, abort)
	broken := make(chan struct{})
	go func() {
		defer close(broken)
		s.receive(c, r)
	}()

	if _, err := w.Write(uintFrame(frameHello, got)); err != nil {
		return ErrDropped
	}
	lastSent := time.Now()
	ping := time.NewTicker(pingEvery / 2)
	defer ping.Stop()
	for {
		frame, done, err := s.nextFrame(c)
		if frame != nil {
			if _, werr := w.Write(frame); werr != nil {
				return ErrDropped
			}
			lastSent = time.Now()
		}
		if done {
			return err
		}
		if frame != nil {
			continue
		}
		select {
		case <-c.wake:
		case <-ping.C:
			if time.Since(lastSent) >= pingEvery/2 {
				if _, werr := w.Write(frameOf(framePing, nil)); werr != nil {
					return ErrDropped
				}
				lastSent = time.Now()
			}
		case <-c.replaced:
			return ErrDropped
		case <-broken:
			// What it read may have ended the session.
			if _, done, err := s.nextFrame(c); done {
				return err
			}
			return ErrDropped
		case <-ctx.Done():
			return ErrDropped
		}
	}
}

// watch aborts a carrier that went silent, was replaced, or whose Attach ended.
func (s *Session) watch(ctx context.Context, c *carrier, limit time.Duration, abort func()) {
	defer abort()
	t := time.NewTicker(limit / 4)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.replaced:
			return
		case <-t.C:
			s.mu.Lock()
			quiet := time.Since(c.heard)
			s.mu.Unlock()
			if quiet > limit {
				return
			}
		}
	}
}

// nextFrame is the next frame to send over c, nil when there is none now.
// done says the session needs c no more once that frame is out.
func (s *Session) nextFrame(c *carrier) (frame []byte, done bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.carrier != c {
		return nil, true, ErrDropped
	}
	if s.err != nil {
		var reset *ResetError
		if errors.As(s.err, &reset) {
			frame = frameOf(frameReset, []byte(reset.Why))
		}
		return frame, true, s.err
	}
	if s.ended {
		return nil, true, nil
	}
	if !c.peerHello {
		return nil, false, nil
	}
	end := s.outAt + uint64(len(s.out))
	switch {
	case s.delivered > c.acked:
		c.acked = s.delivered
		frame = uintFrame(frameAck, s.delivered)
	case c.next < end:
		chunk := s.out[c.next-s.outAt:]
		chunk = chunk[:min(len(chunk), maxChunk)]
		c.next += uint64(len(chunk))
		frame = frameOf(frameData, chunk)
	case s.outEnd && c.next == end:
		c.next++
		frame = frameOf(frameFin, nil)
	}
	if s.finAcked && s.gotFin && s.delivered == s.got && c.acked == s.delivered {
		s.endLocked()
		return frame, true, nil
	}
	return frame, false, nil
}

func (s *Session) receive(c *carrier, r io.Reader) {
	br := bufio.NewReaderSize(r, maxChunk+5)
	var head [5]byte
	for {
		if _, err := io.ReadFull(br, head[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(head[1:])
		if n > maxChunk {
			return // not this protocol
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(br, body); err != nil {
			return
		}
		if !s.take(c, head[0], body) {
			return
		}
	}
}

// take applies one frame of c; false ends the carrier.
func (s *Session) take(c *carrier, kind byte, body []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.carrier != c || s.ended {
		return false
	}
	c.heard = time.Now()
	end := s.outAt + uint64(len(s.out))
	if s.outEnd {
		end++
	}
	if kind != frameHello && kind != frameReset && !c.peerHello {
		return false
	}
	switch kind {
	case frameHello, frameAck:
		if len(body) != 8 {
			return false
		}
		at := binary.BigEndian.Uint64(body)
		if at < s.outAt || at > end || kind == frameAck && at > c.next {
			s.failLocked(&ResetError{Why: "the two ends of the forward disagree on what was sent"})
			return false
		}
		if kind == frameHello {
			if !c.peerHello {
				c.peerHello, c.next = true, at
				s.reached++
			}
			break
		}
		if s.outEnd && at == end {
			s.finAcked = true
			at--
		}
		s.out = s.out[at-s.outAt:]
		s.outAt = at
		if len(s.out) == 0 {
			s.out = nil // the memory goes with it
		}
		s.space.Broadcast()
	case frameData:
		if s.gotFin || s.got-s.delivered+uint64(len(body)) > window+maxChunk {
			s.failLocked(&ResetError{Why: "the other end of the forward sent more than it may"})
			return false
		}
		s.in = append(s.in, body...)
		s.got += uint64(len(body))
		s.some.Broadcast()
	case frameFin:
		if s.gotFin {
			return false
		}
		s.gotFin = true
		s.got++
		s.some.Broadcast()
	case frameReset:
		s.failLocked(&ResetError{Why: string(body)})
		return false
	case framePing:
	default:
		return false
	}
	s.wakeLocked()
	return true
}

func frameOf(kind byte, body []byte) []byte {
	f := make([]byte, 5+len(body))
	f[0] = kind
	binary.BigEndian.PutUint32(f[1:], uint32(len(body)))
	copy(f[5:], body)
	return f
}

func uintFrame(kind byte, v uint64) []byte {
	return frameOf(kind, binary.BigEndian.AppendUint64(nil, v))
}

// WriteReset tells the peer of a carrier that there is no session here, and why.
func WriteReset(w io.Writer, why string) error {
	if len(why) > 1000 {
		why = why[:1000]
	}
	_, err := w.Write(frameOf(frameReset, []byte(why)))
	return err
}
